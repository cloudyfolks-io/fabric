package daemon

import (
	"testing"

	"github.com/stretchr/testify/require"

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
