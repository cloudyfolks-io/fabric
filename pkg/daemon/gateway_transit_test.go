package daemon

import (
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
)

// A transit switch has no router port, so a node has no route to it.
func TestNodeRoutesSkipTransitSubnet(t *testing.T) {
	c := &Controller{config: &Configuration{ClusterRouter: "ovn-cluster"}}
	subnets := []*fabricv1.Subnet{{Spec: fabricv1.SubnetSpec{
		Vpc: "ovn-cluster", CIDRBlock: "100.112.0.0/16", Protocol: fabricv1.ProtocolIPv4,
		GatewayType: fabricv1.GWDistributedType, Transit: true,
	}}}

	cidrs, _ := c.getDefaultVpcSubnetsCIDR(subnets, fabricv1.ProtocolIPv4)
	require.Empty(t, cidrs)
	require.Empty(t, c.getSubnetsDistributedGateway(subnets, fabricv1.ProtocolIPv4))
}

// reconcileRouters installs on the node NIC what this returns.
func TestNodeNicRoutesSkipTransitSubnet(t *testing.T) {
	c := &Controller{config: &Configuration{ClusterRouter: "ovn-cluster", NodeSwitch: "join"}}
	subnet := func(name, cidr string, transit bool) *fabricv1.Subnet {
		s := &fabricv1.Subnet{Spec: fabricv1.SubnetSpec{Vpc: "ovn-cluster", CIDRBlock: cidr, Transit: transit}}
		s.Name = name
		s.Status.Conditions = []fabricv1.Condition{{Type: fabricv1.Validated, Status: corev1.ConditionTrue}}
		return s
	}

	cidrs, joinCIDR := c.getNodeRouteCIDRs([]*fabricv1.Subnet{
		subnet("join", "100.64.0.0/16", false),
		subnet("transit", "100.112.0.0/16", true),
	}, "10.0.0.1", "")
	require.Equal(t, []string{"100.64.0.0/16"}, cidrs)
	require.Equal(t, []string{"100.64.0.0/16"}, joinCIDR)
}
