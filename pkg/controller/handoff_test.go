package controller

import (
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
)

func handoffVPC() *fabricv1.Vpc {
	return &fabricv1.Vpc{ObjectMeta: metav1.ObjectMeta{Name: "vpc-a"}, Spec: fabricv1.VpcSpec{
		EnableExternal: true, EnableBfd: true, ExtraExternalSubnets: []string{"services", "transit"},
		DynamicRouting: &fabricv1.VpcDynamicRouting{
			Enabled: true, ExternalSubnet: "transit", VrfID: 60002, LocalOnly: true,
			Redistribute: []fabricv1.RedistributeType{fabricv1.RedistributeNAT, fabricv1.RedistributeLB},
		},
	}}
}

func TestHandoffNATPort(t *testing.T) {
	t.Setenv("FABRIC_HANDOFF_PROVIDER", "public")
	t.Setenv("FABRIC_HANDOFF_TRANSIT_SWITCH", "transit")
	t.Setenv("FABRIC_HANDOFF_DC_SWITCH", "carrier")
	vpc := handoffVPC()
	other := &fabricv1.Vpc{ObjectMeta: metav1.ObjectMeta{Name: "vpc"}}
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Vpcs: []*fabricv1.Vpc{vpc, other}})
	require.NoError(t, err)
	c := fc.fakeController
	// The allocation pool has no LRP. The existing CGNAT LRP carries
	// multiple public pools without consuming an address from either.
	for _, pool := range []string{"pool-a", "pool-b", "transit"} {
		if pool != "transit" {
			fc.mockOvnClient.EXPECT().GetLogicalRouterPort("vpc-a-"+pool, true).Return(nil, nil)
		}
		fc.mockOvnClient.EXPECT().GetLogicalRouterPort("vpc-a-transit", false).Return(&ovnnb.LogicalRouterPort{UUID: "public-leg"}, nil)
		id, err := c.natGatewayPort("vpc-a", pool)
		require.NoError(t, err)
		require.Equal(t, "public-leg", id)
	}
	fc.mockOvnClient.EXPECT().GetLogicalRouterPort("vpc-a-services", true).Return(nil, nil)
	_, err = c.natGatewayPort("vpc-a", "services")
	require.ErrorContains(t, err, "vpc-a-services")
	fc.mockOvnClient.EXPECT().GetLogicalRouterPort("vpc-a-services", true).Return(&ovnnb.LogicalRouterPort{UUID: "services-leg"}, nil)
	id, err := c.natGatewayPort("vpc-a", "services")
	require.NoError(t, err)
	require.Equal(t, "services-leg", id)
	id, err = c.natGatewayPort("vpc", "pool")
	require.NoError(t, err)
	require.Empty(t, id)
}
