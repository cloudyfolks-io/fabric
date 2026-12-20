package daemon

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"k8s.io/klog/v2"

	"github.com/cloudyfolks-io/fabric/pkg/util"
)

const (
	// providerUplinkCheckInterval is how often fabric-daemon samples the
	// carrier of the provider network interfaces of its node.
	providerUplinkCheckInterval = time.Second
	// providerUplinkRecoverHold is how long an interface must keep its
	// carrier before the node takes its gateways back. OVN gateway priorities
	// are preemptive, so every recovery moves the gateways again: the hold
	// keeps a flapping link from moving them back and forth.
	providerUplinkRecoverHold = 10 * time.Second
)

// carrierState is the carrier of an interface as the kernel reports it.
type carrierState int

const (
	// carrierUnknown: the interface is not a kernel network device (absent,
	// or owned by DPDK). The node label is left as it is.
	carrierUnknown carrierState = iota
	carrierUp
	carrierDown
)

// readCarrier reads the carrier of a kernel network device from sysfs. A
// bond reports a carrier while one of its links has one, and a VLAN
// interface follows its lower device. An interface that is administratively
// down has no carrier.
func readCarrier(nic string) carrierState {
	dir := filepath.Join("/sys/class/net", nic)
	if _, err := os.Stat(dir); err != nil {
		return carrierUnknown
	}
	data, err := os.ReadFile(filepath.Join(dir, "carrier"))
	if err != nil {
		// The kernel returns EINVAL for an interface that is down.
		return carrierDown
	}
	if strings.TrimSpace(string(data)) == "1" {
		return carrierUp
	}
	return carrierDown
}

type uplinkState struct {
	down    bool
	upSince time.Time
}

// uplinkTracker turns carrier samples of the provider network interfaces
// into the state that the node label reports: down at the first sample
// without carrier, up again only after providerUplinkRecoverHold of carrier.
type uplinkTracker struct {
	mu     sync.Mutex
	hold   time.Duration
	states map[string]*uplinkState
}

func newUplinkTracker(hold time.Duration) *uplinkTracker {
	return &uplinkTracker{hold: hold, states: map[string]*uplinkState{}}
}

// observe records a carrier sample of the interface of provider network pn
// and returns whether the uplink counts as down. labeledDown seeds the state
// of a provider network seen for the first time, so a restarted daemon keeps
// the hold of a link that was down.
func (t *uplinkTracker) observe(pn string, carrier carrierState, labeledDown bool, now time.Time) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	st, ok := t.states[pn]
	if !ok {
		st = &uplinkState{down: labeledDown}
		t.states[pn] = st
	}
	switch carrier {
	case carrierUnknown:
		return st.down
	case carrierDown:
		st.down = true
		st.upSince = time.Time{}
		return true
	}
	if !st.down {
		return false
	}
	if st.upSince.IsZero() {
		st.upSince = now
	}
	if now.Sub(st.upSince) >= t.hold {
		st.down = false
		st.upSince = time.Time{}
	}
	return st.down
}

func (t *uplinkTracker) forget(pn string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.states, pn)
}

const (
	providerNetworkLabelInfix  = ".provider-network.cloudyfolks.io/"
	providerNetworkLabelSuffix = providerNetworkLabelInfix + "interface"
	uplinkDownLabelSuffix      = providerNetworkLabelInfix + "uplink_down"
)

// providerUplinkPatch returns the label changes that report the uplink state
// of every provider network ready on the node. The daemon writes the ready
// and interface labels when it sets the provider network up; a provider
// network that is no longer ready loses its uplink label.
func providerUplinkPatch(nodeLabels map[string]string, tracker *uplinkTracker, carrier func(string) carrierState, now time.Time) util.KVPatch {
	patch := util.KVPatch{}
	ready := map[string]bool{}
	for key, nic := range nodeLabels {
		pn, ok := strings.CutSuffix(key, providerNetworkLabelSuffix)
		if !ok || pn == "" || nic == "" {
			continue
		}
		if nodeLabels[fmt.Sprintf(util.ProviderNetworkReadyTemplate, pn)] != "true" {
			continue
		}
		ready[pn] = true
		downKey := fmt.Sprintf(util.ProviderNetworkUplinkDownTemplate, pn)
		labeled := nodeLabels[downKey] == "true"
		down := tracker.observe(pn, carrier(nic), labeled, now)
		switch {
		case down && !labeled:
			klog.Warningf("interface %s of provider network %s has no carrier, moving its external gateways away from this node", nic, pn)
			patch[downKey] = "true"
		case !down && labeled:
			klog.Infof("interface %s of provider network %s has its carrier back, the node takes external gateways again", nic, pn)
			patch[downKey] = nil
		}
	}
	for key := range nodeLabels {
		pn, ok := strings.CutSuffix(key, uplinkDownLabelSuffix)
		if !ok || ready[pn] {
			continue
		}
		tracker.forget(pn)
		patch[key] = nil
	}
	return patch
}

// loopProviderUplinkCheck keeps the uplink label of every provider network
// of the node in step with the carrier of its interface. OVN checks the
// gateway chassis with BFD over the Geneve tunnels, which run on the
// management network: a gateway node that loses only its provider uplink
// stays the active gateway and its EIPs black-hole. The label lets the
// controller lower the gateway priority of that node.
func (c *Controller) loopProviderUplinkCheck() {
	if c.uplinks == nil {
		c.uplinks = newUplinkTracker(providerUplinkRecoverHold)
	}
	node, err := c.nodesLister.Get(c.config.NodeName)
	if err != nil {
		klog.Errorf("failed to get node %s for the provider uplink check: %v", c.config.NodeName, err)
		return
	}
	patch := providerUplinkPatch(node.Labels, c.uplinks, readCarrier, time.Now())
	if len(patch) == 0 {
		return
	}
	if err = util.PatchLabels(c.config.KubeClient.CoreV1().Nodes(), node.Name, patch); err != nil {
		klog.Errorf("failed to patch the provider uplink labels of node %s: %v", node.Name, err)
	}
}
