package controller

import (
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

func TestHandoffNATPort(t *testing.T) {
	t.Setenv("FABRIC_HANDOFF_ROUTERS", "vpc-a,vpc-b")
	t.Setenv("FABRIC_HANDOFF_TRANSIT_SWITCH", "edge-transit")
	t.Setenv("FABRIC_HANDOFF_PREVIOUS_SWITCH", "old")
	vpc := &fabricv1.Vpc{ObjectMeta: metav1.ObjectMeta{Name: "vpc-a"}, Spec: fabricv1.VpcSpec{
		EnableExternal: true, ExtraExternalSubnets: []string{"services", "edge-transit"},
	}}
	other := vpc.DeepCopy()
	other.Name = "vpc"
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Vpcs: []*fabricv1.Vpc{vpc, other}})
	require.NoError(t, err)
	c := fc.fakeController
	fc.mockOvnClient.EXPECT().GetLogicalRouterPort("vpc-a-edge-transit", true).Return(&ovnnb.LogicalRouterPort{UUID: "public-leg"}, nil)
	id, err := c.natGatewayPort("vpc-a", "edge-transit")
	require.NoError(t, err)
	require.Equal(t, "public-leg", id)
	fc.mockOvnClient.EXPECT().GetLogicalRouterPort("vpc-a-services", true).Return(nil, nil)
	_, err = c.natGatewayPort("vpc-a", "services")
	require.ErrorContains(t, err, "vpc-a-services")
	fc.mockOvnClient.EXPECT().GetLogicalRouterPort("vpc-a-services", true).Return(&ovnnb.LogicalRouterPort{UUID: "services-leg"}, nil)
	id, err = c.natGatewayPort("vpc-a", "services")
	require.NoError(t, err)
	require.Equal(t, "services-leg", id)
	fc.mockOvnClient.EXPECT().GetLogicalRouterPort("vpc-a-shared", true).Return(&ovnnb.LogicalRouterPort{UUID: "shared-leg", ExternalIDs: map[string]string{util.RouterPortKey: "shared"}}, nil)
	id, err = c.natGatewayPort("vpc-a", "shared")
	require.NoError(t, err)
	require.Equal(t, "shared-leg", id)
	fc.mockOvnClient.EXPECT().GetLogicalRouterPort("vpc-a-unknown-leg", true).Return(&ovnnb.LogicalRouterPort{UUID: "unknown"}, nil)
	_, err = c.natGatewayPort("vpc-a", "unknown-leg")
	require.Error(t, err)
	id, err = c.natGatewayPort("vpc", "pool")
	require.NoError(t, err)
	require.Empty(t, id)
	t.Setenv("FABRIC_HANDOFF_PREVIOUS_SWITCH", "services")
	_, err = c.natGatewayPort("vpc-a", "pool")
	require.ErrorContains(t, err, "exclusively")
}
