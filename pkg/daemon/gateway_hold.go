package daemon

import (
	"strings"
	"time"

	v1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"

	"github.com/cloudyfolks-io/fabric/pkg/ovs"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

const gatewayHoldCheckInterval = 2 * time.Second

// gatewayHoldTracker counts how long the node has been ready to carry
// external gateways.
type gatewayHoldTracker struct {
	hold       time.Duration
	readySince time.Time
}

// patch returns the label change that lifts the gateway hold of the
// controller (the value GatewayHoldNotReady) once the node has been ready for
// the hold time. A hold with another value belongs to whoever set it and is
// left alone.
func (t *gatewayHoldTracker) patch(nodeLabels map[string]string, ready bool, now time.Time) util.KVPatch {
	if nodeLabels[util.GatewayHoldLabel] != util.GatewayHoldNotReady || !ready {
		t.readySince = time.Time{}
		return nil
	}
	if t.readySince.IsZero() {
		t.readySince = now
	}
	if now.Sub(t.readySince) < t.hold {
		return nil
	}
	t.readySince = time.Time{}
	return util.KVPatch{util.GatewayHoldLabel: nil}
}

func nodeIsReady(node *v1.Node) bool {
	for _, c := range node.Status.Conditions {
		if c.Type == v1.NodeReady {
			return c.Status == v1.ConditionTrue
		}
	}
	return false
}

func ovnControllerConnected() bool {
	out, err := ovs.Appctl(ovs.OvnController, "-T", "1", "connection-status")
	return err == nil && strings.TrimSpace(out) == "connected"
}

// loopGatewayHoldCheck lifts the gateway hold of a node that has been Ready,
// with ovn-controller connected to the southbound database, for the hold
// time: long enough for the restarted node to install its flows, bring up
// its BFD and BGP sessions and announce what it takes over.
func (c *Controller) loopGatewayHoldCheck() {
	if c.gatewayHold == nil {
		c.gatewayHold = &gatewayHoldTracker{hold: c.config.GatewayReadyHold}
	}
	node, err := c.nodesLister.Get(c.config.NodeName)
	if err != nil {
		klog.Errorf("failed to get node %s for the gateway hold check: %v", c.config.NodeName, err)
		return
	}
	held := node.Labels[util.GatewayHoldLabel] == util.GatewayHoldNotReady
	ready := held && nodeIsReady(node) && ovnControllerConnected()
	patch := c.gatewayHold.patch(node.Labels, ready, time.Now())
	if len(patch) == 0 {
		return
	}
	klog.Infof("node %s has been ready for %s, lifting its gateway hold", node.Name, c.config.GatewayReadyHold)
	if err = util.PatchLabels(c.config.KubeClient.CoreV1().Nodes(), node.Name, patch); err != nil {
		klog.Errorf("failed to lift the gateway hold of node %s: %v", node.Name, err)
	}
}
