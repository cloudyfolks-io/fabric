package controller

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnsb"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

func withReady(node *corev1.Node, status corev1.ConditionStatus) *corev1.Node {
	node.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: status}}
	return node
}

// TestHoldNotReadyGateways is the regression test of the S1-B failback loss:
// a gateway node that came back from a hard stop took the gateway of its VPC
// back as soon as its BFD came up, before it announced the EIPs, and they
// black-holed for 22 s. The controller must put the gateway hold on a gateway
// node that is not Ready, and only there.
func TestHoldNotReadyGateways(t *testing.T) {
	plain := withReady(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker"}}, corev1.ConditionFalse)
	nodes := []*corev1.Node{
		withReady(gatewayNodeWithChassis("gw-ready", nil), corev1.ConditionTrue),
		withReady(gatewayNodeWithChassis("gw-down", nil), corev1.ConditionFalse),
		withReady(gatewayNodeWithChassis("gw-unknown", nil), corev1.ConditionUnknown),
		withReady(gatewayNodeWithChassis("gw-upgrade", map[string]string{util.GatewayHoldLabel: "upgrade"}), corev1.ConditionFalse),
		plain,
	}
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Nodes: nodes})
	require.NoError(t, err)
	fc.fakeController.holdNotReadyGateways()

	want := map[string]string{
		"gw-ready":   "",
		"gw-down":    util.GatewayHoldNotReady,
		"gw-unknown": util.GatewayHoldNotReady,
		"gw-upgrade": "upgrade",
		"worker":     "",
	}
	for name, hold := range want {
		node, err := fc.fakeController.config.KubeClient.CoreV1().Nodes().Get(context.Background(), name, metav1.GetOptions{})
		require.NoError(t, err)
		require.Equal(t, hold, node.Labels[util.GatewayHoldLabel], name)
	}
}

// TestGatewayLeavesAHeldNode checks that the gateway hold, and the label of a
// node without an established BGP session, lower the priority of a node on
// every external subnet, also one without a provider network (the transit
// subnet of a VPC with dynamic routing in BGP mode).
func TestGatewayLeavesAHeldNode(t *testing.T) {
	for name, labels := range map[string]map[string]string{
		"hold":         {util.GatewayHoldLabel: util.GatewayHoldNotReady},
		"bgp isolated": {util.BGPIsolatedLabel: "true"},
	} {
		t.Run(name, func(t *testing.T) { testGatewayLeavesAHeldNode(t, labels) })
	}
}

func testGatewayLeavesAHeldNode(t *testing.T, held map[string]string) {
	names := []string{"gw-a", "gw-b", "gw-c"}
	chassises := make([]string, 0, len(names))
	for _, name := range names {
		chassises = append(chassises, "chassis-"+name)
	}
	base := hashOrder("vpc1", chassises...)
	activeNode := base[0][len("chassis-"):]

	nodes := make([]*corev1.Node, 0, len(names))
	for _, name := range names {
		var labels map[string]string
		if name == activeNode {
			labels = held
		}
		nodes = append(nodes, gatewayNodeWithChassis(name, labels))
	}
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Nodes: nodes,
		Subnets: []*fabricv1.Subnet{
			{ObjectMeta: metav1.ObjectMeta{Name: "transit"}},
			{ObjectMeta: metav1.ObjectMeta{Name: "public"}, Spec: fabricv1.SubnetSpec{Vlan: "vlan-public"}},
		},
		Vlans: []*fabricv1.Vlan{
			{ObjectMeta: metav1.ObjectMeta{Name: "vlan-public"}, Spec: fabricv1.VlanSpec{ID: 100, Provider: "provider-public"}},
		},
	})
	require.NoError(t, err)
	ctrl := fc.fakeController
	ctrl.config.ExternalGatewaySwitch = "transit"
	for _, name := range names {
		fc.mockOvnSbClient.EXPECT().GetChassis("chassis-"+name, false).Return(&ovnsb.Chassis{Name: "chassis-" + name}, nil).AnyTimes()
	}
	fc.mockOvnClient.EXPECT().LogicalRouterPortExists(gomock.Any()).Return(true, nil).AnyTimes()

	// The VPC has enableBfd, as every VPC of bgp mode, and BFD sessions only
	// on the port of the public subnet: the transit port without them must
	// get the priorities of the gateway order.
	fc.mockOvnClient.EXPECT().ListBFDs("vpc1-transit", "").Return(nil, nil)
	fc.mockOvnClient.EXPECT().ListBFDs("vpc1-public", "").Return([]ovnnb.BFD{{LogicalPort: "vpc1-public"}}, nil)
	want := append(append([]string(nil), base[1:]...), base[0])
	fc.mockOvnClient.EXPECT().UpdateGatewayChassises("vpc1-transit", want).Return(nil)
	fc.mockOvnClient.EXPECT().UpdateGatewayChassisMembers("vpc1-public", want).Return(nil)

	vpc := &fabricv1.Vpc{
		ObjectMeta: metav1.ObjectMeta{Name: "vpc1"},
		Spec:       fabricv1.VpcSpec{EnableExternal: true, EnableBfd: true, ExtraExternalSubnets: []string{"public"}},
	}
	require.NoError(t, ctrl.reconcileVpcExternalGatewayChassis(vpc))
}
