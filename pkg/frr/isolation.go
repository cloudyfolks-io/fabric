package frr

import (
	"encoding/json"
	"os"
	"slices"
	"strings"
	"time"

	"k8s.io/klog/v2"

	"github.com/cloudyfolks-io/fabric/pkg/util"
)

const (
	isolationCheckInterval = 2 * time.Second
	// Allow two nominal five-second polls and scheduling slack. Missing
	// handoff state cannot keep a partitioned speaker eligible indefinitely.
	handoffSnapshotAge = 12 * time.Second
	handoffPeersFile   = ".fabric-frr-handoff-peers.json"
	// isolationDetect is how long the node can lack peer connectivity
	// before it gives up its external gateways.
	isolationDetect = 5 * time.Second
	// isolationRecover is how long peer connectivity must be healthy again
	// before the node takes external gateways again.
	isolationRecover = 10 * time.Second
)

// isolationTracker debounces changes to BGPIsolatedLabel.
type isolationTracker struct {
	isolated bool
	since    time.Time
}

// observe records the sessions of the rendered neighbors. known is false
// when there is no fresh snapshot of the BGP summary; the state is kept.
// A node without neighbors (BGP not rendered) is never isolated.
func (t *isolationTracker) observe(neighbors []string, peers map[string]BgpPeer, known bool, now time.Time) bool {
	if len(neighbors) == 0 {
		t.isolated, t.since = false, time.Time{}
		return false
	}
	if !known {
		return t.isolated
	}
	up := false
	for _, n := range neighbors {
		if peers[n].Established {
			up = true
			break
		}
	}
	return t.observeHealth(up, now)
}

func (t *isolationTracker) observeHealth(up bool, now time.Time) bool {
	if up != t.isolated {
		t.since = time.Time{}
		return t.isolated
	}
	if t.since.IsZero() {
		t.since = now
	}
	hold := isolationDetect
	if t.isolated {
		hold = isolationRecover
	}
	if now.Sub(t.since) >= hold {
		t.isolated, t.since = !t.isolated, time.Time{}
	}
	return t.isolated
}

// handoffHealthy counts only distinct, configured receivers with a matching
// BGP and single-hop BFD session. A local collector can survive a rack link
// failure, and unrelated peers can remain up on a different network.
func handoffHealthy(data []byte, local string, receivers, neighbors []string) bool {
	if local == "" || len(receivers) < 3 {
		return false
	}
	var sample struct {
		BGP json.RawMessage
		BFD []struct {
			Peer, Local, VRF, Status string
			Multihop                 bool
		}
	}
	if err := json.Unmarshal(data, &sample); err != nil {
		return false
	}
	peers, err := ParseBgpSummary(sample.BGP)
	if err != nil {
		return false
	}
	up := make(map[string]bool, len(receivers))
	for _, s := range sample.BFD {
		if !slices.Contains(receivers, s.Peer) {
			continue
		}
		_, duplicate := up[s.Peer]
		up[s.Peer] = !duplicate && s.Local == local && !s.Multihop && s.VRF == "default" && s.Status == "up"
	}
	count := 0
	for peer, bfd := range up {
		if bfd && slices.Contains(neighbors, peer) && peers[peer].Established {
			count++
		}
	}
	return count > len(receivers)/2
}

func (c *Controller) observeIsolation(now time.Time) bool {
	gateways := strings.Split(os.Getenv("FABRIC_HANDOFF_GATEWAYS"), ",")
	if i := slices.Index(gateways, c.config.NodeName); c.config.NodeName != "" && i >= 0 {
		speakers := strings.Split(os.Getenv("FABRIC_HANDOFF_SPEAKERS"), ",")
		receivers := strings.Split(os.Getenv("FABRIC_HANDOFF_RECEIVERS"), ",")
		data, fresh := readSnapshotWithin(c.config.FrrDir, handoffPeersFile, handoffSnapshotAge)
		healthy := fresh && len(speakers) == len(gateways) && len(receivers) == len(gateways) &&
			handoffHealthy(data, speakers[i], receivers, c.neighbors)
		return c.isolation.observeHealth(healthy, now)
	}
	var peers map[string]BgpPeer
	known := false
	if len(c.neighbors) != 0 {
		if data, ok := readSnapshot(c.config.FrrDir, bgpSummaryFileName); ok {
			if parsed, err := ParseBgpSummary(data); err == nil {
				peers, known = parsed, true
			}
		}
	}
	return c.isolation.observe(c.neighbors, peers, known, now)
}

// checkIsolation keeps the label BGPIsolatedLabel of the node in step with
// its BGP sessions. OVN checks the gateway chassis with BFD over the Geneve
// tunnels only: a gateway node that lost every BGP session, while its links
// and tunnels stay up, stays the active gateway of its VPCs and nobody
// receives the routes of their elastic IPs. The label lets the controller
// lower the gateway priority of that node.
func (c *Controller) checkIsolation() {
	node, err := c.nodeLister.Get(c.config.NodeName)
	if err != nil {
		klog.Errorf("failed to get node %s for the bgp isolation check: %v", c.config.NodeName, err)
		return
	}
	labeled := node.Labels[util.BGPIsolatedLabel] == "true"
	if c.isolation == nil {
		c.isolation = &isolationTracker{isolated: labeled}
	}
	isolated := c.observeIsolation(time.Now())
	var patch util.KVPatch
	switch {
	case isolated && !labeled:
		klog.Warningf("node %s lost required BGP connectivity, moving its external gateways away", node.Name)
		patch = util.KVPatch{util.BGPIsolatedLabel: "true"}
	case !isolated && labeled:
		klog.Infof("node %s regained required BGP connectivity and can take external gateways again", node.Name)
		patch = util.KVPatch{util.BGPIsolatedLabel: nil}
	default:
		return
	}
	if err := util.PatchLabels(c.config.KubeClient.CoreV1().Nodes(), node.Name, patch); err != nil {
		klog.Errorf("failed to patch the bgp isolation label of node %s: %v", node.Name, err)
	}
}
