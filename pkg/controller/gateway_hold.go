package controller

import (
	"k8s.io/klog/v2"

	"github.com/cloudyfolks-io/fabric/pkg/util"
)

// holdNotReadyGateways puts the gateway hold on every external gateway node
// that is not Ready. OVN gives a gateway back to the chassis of highest
// priority as soon as its BFD sessions come up, which is before a restarted
// node has installed its flows and announced the addresses of the gateway:
// the EIPs of the VPC then black-hole until it has. With the hold the node
// returns at the lowest priority and fabric-daemon lifts the hold once the
// node has been ready for its hold time.
func (c *Controller) holdNotReadyGateways() {
	nodes, err := c.nodesLister.List(externalGatewayNodeSelector)
	if err != nil {
		klog.Errorf("failed to list external gw nodes for the gateway hold: %v", err)
		return
	}
	for _, node := range nodes {
		if nodeReady(node) || node.Labels[util.GatewayHoldLabel] != "" {
			continue
		}
		klog.Warningf("external gateway node %s is not ready, holding its gateways off it until it is ready again", node.Name)
		patch := util.KVPatch{util.GatewayHoldLabel: util.GatewayHoldNotReady}
		if err := util.PatchLabels(c.config.KubeClient.CoreV1().Nodes(), node.Name, patch); err != nil {
			klog.Errorf("failed to set the gateway hold of node %s: %v", node.Name, err)
		}
	}
}
