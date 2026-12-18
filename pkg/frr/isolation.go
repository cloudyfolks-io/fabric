package frr

import (
	"time"

	"k8s.io/klog/v2"

	"github.com/cloudyfolks-io/fabric/pkg/util"
)

const (
	isolationCheckInterval = 2 * time.Second
	// isolationDetect is how long the node must have no Established
	// session before it gives up its external gateways. The snapshot of the
	// BGP summary is at most 5 s old.
	isolationDetect = 5 * time.Second
	// isolationRecover is how long a session must be Established again
	// before the node takes external gateways again.
	isolationRecover = 10 * time.Second
)

// isolationTracker turns the BGP sessions of the node into the state that
// the label BGPIsolatedLabel reports: isolated when no session to any
// neighbor has been Established for isolationDetect, back after one has
// been Established for isolationRecover.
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
	var peers map[string]BgpPeer
	known := false
	if len(c.neighbors) != 0 {
		if data, ok := readSnapshot(c.config.FrrDir, bgpSummaryFileName); ok {
			if parsed, err := ParseBgpSummary(data); err == nil {
				peers, known = parsed, true
			}
		}
	}
	isolated := c.isolation.observe(c.neighbors, peers, known, time.Now())
	var patch util.KVPatch
	switch {
	case isolated && !labeled:
		klog.Warningf("node %s has no established BGP session, moving its external gateways away", node.Name)
		patch = util.KVPatch{util.BGPIsolatedLabel: "true"}
	case !isolated && labeled:
		klog.Infof("node %s has an established BGP session again, it takes external gateways again", node.Name)
		patch = util.KVPatch{util.BGPIsolatedLabel: nil}
	default:
		return
	}
	if err := util.PatchLabels(c.config.KubeClient.CoreV1().Nodes(), node.Name, patch); err != nil {
		klog.Errorf("failed to patch the bgp isolation label of node %s: %v", node.Name, err)
	}
}
