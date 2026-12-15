package controller

import (
	"fmt"
	"sort"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnsb"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

func gatewayNodeWithChassis(name string, labels map[string]string) *corev1.Node {
	all := map[string]string{util.ExGatewayLabel: "true"}
	for k, v := range labels {
		all[k] = v
	}
	return &corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Name:        name,
		Labels:      all,
		Annotations: map[string]string{util.ChassisAnnotation: "chassis-" + name},
	}}
}

// hashOrder is the order of the gateway chassis of a VPC when every node
// reaches the provider network.
func hashOrder(vpc string, chassises ...string) []string {
	sorted := append([]string(nil), chassises...)
	sort.Slice(sorted, func(i, j int) bool {
		return util.Sha256Hash([]byte(vpc+sorted[i])) < util.Sha256Hash([]byte(vpc+sorted[j]))
	})
	return sorted
}

// TestGatewayLeavesTheNodeThatLostItsProviderUplink is the regression test
// of H2: OVN checks the gateway chassis over the Geneve tunnels only, so a
// gateway node that lost its provider uplink stayed the active gateway of
// the VPC. The node with the uplink_down label of the provider network of
// the external subnet must go to the lowest priority, on that subnet only.
func TestGatewayLeavesTheNodeThatLostItsProviderUplink(t *testing.T) {
	names := []string{"gw-a", "gw-b", "gw-c"}
	chassises := make([]string, 0, len(names))
	for _, name := range names {
		chassises = append(chassises, "chassis-"+name)
	}
	base := hashOrder("vpc1", chassises...)
	active := base[0]
	activeNode := active[len("chassis-"):]

	nodes := make([]*corev1.Node, 0, len(names))
	for _, name := range names {
		var labels map[string]string
		if name == activeNode {
			labels = map[string]string{fmt.Sprintf(util.ProviderNetworkUplinkDownTemplate, "provider-public"): "true"}
		}
		nodes = append(nodes, gatewayNodeWithChassis(name, labels))
	}
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Nodes: nodes,
		Subnets: []*fabricv1.Subnet{
			{ObjectMeta: metav1.ObjectMeta{Name: "external"}, Spec: fabricv1.SubnetSpec{Vlan: "vlan-mgmt"}},
			{ObjectMeta: metav1.ObjectMeta{Name: "public"}, Spec: fabricv1.SubnetSpec{Vlan: "vlan-public"}},
		},
		Vlans: []*fabricv1.Vlan{
			{ObjectMeta: metav1.ObjectMeta{Name: "vlan-mgmt"}, Spec: fabricv1.VlanSpec{ID: 10, Provider: "provider-mgmt"}},
			{ObjectMeta: metav1.ObjectMeta{Name: "vlan-public"}, Spec: fabricv1.VlanSpec{ID: 100, Provider: "provider-public"}},
		},
	})
	require.NoError(t, err)
	ctrl := fc.fakeController
	ctrl.config.ExternalGatewaySwitch = "external"

	for _, name := range names {
		fc.mockOvnSbClient.EXPECT().GetChassis("chassis-"+name, false).Return(&ovnsb.Chassis{Name: "chassis-" + name}, nil).AnyTimes()
	}
	fc.mockOvnClient.EXPECT().LogicalRouterPortExists(gomock.Any()).Return(true, nil).AnyTimes()

	wantPublic := append(append([]string(nil), base[1:]...), active)
	// The subnet on the other provider network keeps the usual order.
	fc.mockOvnClient.EXPECT().UpdateGatewayChassises("vpc1-external", base).Return(nil)
	fc.mockOvnClient.EXPECT().UpdateGatewayChassises("vpc1-public", wantPublic).Return(nil)

	vpc := &fabricv1.Vpc{
		ObjectMeta: metav1.ObjectMeta{Name: "vpc1"},
		Spec:       fabricv1.VpcSpec{EnableExternal: true, ExtraExternalSubnets: []string{"public"}},
	}
	require.NoError(t, ctrl.reconcileVpcExternalGatewayChassis(vpc))
}

func TestOrderGatewayChassises(t *testing.T) {
	all := []gatewayCandidate{{chassis: "a"}, {chassis: "b"}, {chassis: "c"}}
	base := orderGatewayChassises("vpc1", all)
	require.Equal(t, hashOrder("vpc1", "a", "b", "c"), base)

	// Every node lost its uplink: the usual order, nothing is removed.
	down := []gatewayCandidate{{chassis: "a", uplinkDown: true}, {chassis: "b", uplinkDown: true}, {chassis: "c", uplinkDown: true}}
	require.Equal(t, base, orderGatewayChassises("vpc1", down))

	// Two nodes lost it: the remaining node leads, the others keep their order.
	mixed := make([]gatewayCandidate, 0, 3)
	for i, chassis := range base {
		mixed = append(mixed, gatewayCandidate{chassis: chassis, uplinkDown: i < 2})
	}
	require.Equal(t, []string{base[2], base[0], base[1]}, orderGatewayChassises("vpc1", mixed))
}
