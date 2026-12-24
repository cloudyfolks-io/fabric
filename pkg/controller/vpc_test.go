package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/puzpuzpuz/xsync/v4"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	listerv1 "k8s.io/client-go/listers/core/v1"
	"k8s.io/utils/keymutex"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnsb"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

func Test_handleAddOrUpdateVpc_staticRoutes(t *testing.T) {
	t.Parallel()

	vpcName := "test-vpc"

	srcIPPolicy := ovnnb.LogicalRouterStaticRoutePolicySrcIP
	dstIPPolicy := ovnnb.LogicalRouterStaticRoutePolicyDstIP

	internalStaticRoute := &ovnnb.LogicalRouterStaticRoute{
		UUID: "internal-static-route-uuid",
		ExternalIDs: map[string]string{
			"vendor": util.VendorTag,
		},
		IPPrefix:   "10.0.0.0/24",
		Nexthop:    "1.2.3.4",
		Policy:     &srcIPPolicy,
		RouteTable: util.MainRouteTable,
	}

	managedStaticRoute := &ovnnb.LogicalRouterStaticRoute{
		UUID: "managed-static-route-uuid",
		ExternalIDs: map[string]string{
			"vendor": util.VendorTag,
		},
		IPPrefix:   "192.168.0.0/24",
		Nexthop:    "10.0.0.1",
		Policy:     &dstIPPolicy,
		RouteTable: util.MainRouteTable,
	}

	t.Run("only try to manage static routes with vendor fabric", func(t *testing.T) {
		fakeController := newFakeController(t)
		ctrl := fakeController.fakeController
		fakeinformers := fakeController.fakeInformers
		mockOvnClient := fakeController.mockOvnClient

		ctrl.vpcKeyMutex = keymutex.NewHashed(500)

		vpc := &fabricv1.Vpc{
			ObjectMeta: metav1.ObjectMeta{
				Name: vpcName,
			},
			Spec: fabricv1.VpcSpec{
				StaticRoutes: []*fabricv1.StaticRoute{
					{
						CIDR:       "192.168.0.0/24",
						NextHopIP:  "10.0.0.1",
						Policy:     fabricv1.PolicyDst,
						RouteTable: util.MainRouteTable,
					},
				},
				EnableExternal: false,
				PolicyRoutes:   nil,
			},
			Status: fabricv1.VpcStatus{
				Subnets:        []string{},
				EnableExternal: false,
			},
		}

		_, err := ctrl.config.FabricClient.FabricV1().Vpcs().Create(context.Background(), vpc, metav1.CreateOptions{})
		require.NoError(t, err)

		err = fakeinformers.vpcInformer.Informer().GetStore().Add(vpc)
		require.NoError(t, err)

		existingFabricRoutes := []*ovnnb.LogicalRouterStaticRoute{
			internalStaticRoute,
		}

		externalIDs := map[string]string{"vendor": util.VendorTag}

		mockOvnClient.EXPECT().CreateLogicalRouter(vpcName).Return(nil)
		mockOvnClient.EXPECT().UpdateLogicalRouter(gomock.Any(), gomock.Any()).Return(nil)
		mockOvnClient.EXPECT().ListLogicalRouterStaticRoutes(vpcName, nil, nil, "", externalIDs).Return(existingFabricRoutes, nil)
		mockOvnClient.EXPECT().GetLogicalRouter(vpcName, false).Return(&ovnnb.LogicalRouter{
			Name: vpcName,
			Nat:  []string{},
		}, nil)
		mockOvnClient.EXPECT().DeleteLogicalRouterStaticRoute(vpcName, gomock.Any(), gomock.Any(), "10.0.0.0/24", "1.2.3.4").Return(nil)
		mockOvnClient.EXPECT().AddLogicalRouterStaticRoute(
			vpcName,
			util.MainRouteTable,
			"dst-ip",
			"192.168.0.0/24",
			nil,
			externalIDs,
			"10.0.0.1",
		).Return(nil)
		mockOvnClient.EXPECT().ListLogicalRouterPolicies(vpcName, -1, nil, true).Return(nil, nil)
		mockOvnClient.EXPECT().ListLogicalSwitch(gomock.Any(), gomock.Any()).Return([]ovnnb.LogicalSwitch{}, nil).AnyTimes()
		mockOvnClient.EXPECT().ListLogicalRouter(gomock.Any(), gomock.Any()).Return([]ovnnb.LogicalRouter{}, nil).AnyTimes()
		mockOvnClient.EXPECT().DeleteLogicalRouterPort(fmt.Sprintf("bfd@%s", vpcName)).Return(nil)
		mockOvnClient.EXPECT().DeleteHAChassisGroup(fmt.Sprintf("bfd@%s", vpcName)).Return(nil)
		err = ctrl.handleAddOrUpdateVpc(vpcName)
		require.NoError(t, err)
	})

	t.Run("delete orphaned fabric routes", func(t *testing.T) {
		fakeController := newFakeController(t)
		ctrl := fakeController.fakeController
		fakeinformers := fakeController.fakeInformers
		mockOvnClient := fakeController.mockOvnClient

		ctrl.vpcKeyMutex = keymutex.NewHashed(500)

		vpc := &fabricv1.Vpc{
			ObjectMeta: metav1.ObjectMeta{
				Name: vpcName,
			},
			Spec: fabricv1.VpcSpec{
				StaticRoutes: []*fabricv1.StaticRoute{
					{
						CIDR:       "192.168.0.0/24",
						NextHopIP:  "10.0.0.1",
						Policy:     fabricv1.PolicyDst,
						RouteTable: util.MainRouteTable,
					},
				},
				EnableExternal: false,
				PolicyRoutes:   nil,
			},
			Status: fabricv1.VpcStatus{
				Subnets:        []string{},
				EnableExternal: false,
			},
		}

		_, err := ctrl.config.FabricClient.FabricV1().Vpcs().Create(context.Background(), vpc, metav1.CreateOptions{})
		require.NoError(t, err)

		err = fakeinformers.vpcInformer.Informer().GetStore().Add(vpc)
		require.NoError(t, err)

		existingFabricRoutes := []*ovnnb.LogicalRouterStaticRoute{
			internalStaticRoute,
			managedStaticRoute,
		}

		externalIDs := map[string]string{"vendor": util.VendorTag}

		mockOvnClient.EXPECT().CreateLogicalRouter(vpcName).Return(nil)
		mockOvnClient.EXPECT().UpdateLogicalRouter(gomock.Any(), gomock.Any()).Return(nil)
		mockOvnClient.EXPECT().ListLogicalRouterStaticRoutes(vpcName, nil, nil, "", externalIDs).Return(existingFabricRoutes, nil)
		mockOvnClient.EXPECT().GetLogicalRouter(vpcName, false).Return(&ovnnb.LogicalRouter{
			Name: vpcName,
			Nat:  []string{},
		}, nil)
		mockOvnClient.EXPECT().DeleteLogicalRouterStaticRoute(vpcName, gomock.Any(), gomock.Any(), "10.0.0.0/24", "1.2.3.4").Return(nil)
		mockOvnClient.EXPECT().ListLogicalRouterPolicies(vpcName, -1, nil, true).Return(nil, nil)
		mockOvnClient.EXPECT().ListLogicalSwitch(gomock.Any(), gomock.Any()).Return([]ovnnb.LogicalSwitch{}, nil).AnyTimes()
		mockOvnClient.EXPECT().ListLogicalRouter(gomock.Any(), gomock.Any()).Return([]ovnnb.LogicalRouter{}, nil).AnyTimes()
		mockOvnClient.EXPECT().DeleteLogicalRouterPort(fmt.Sprintf("bfd@%s", vpcName)).Return(nil)
		mockOvnClient.EXPECT().DeleteHAChassisGroup(fmt.Sprintf("bfd@%s", vpcName)).Return(nil)
		err = ctrl.handleAddOrUpdateVpc(vpcName)
		require.NoError(t, err)
	})

	t.Run("handle empty VPC static routes", func(t *testing.T) {
		fakeController := newFakeController(t)
		ctrl := fakeController.fakeController
		fakeinformers := fakeController.fakeInformers
		mockOvnClient := fakeController.mockOvnClient

		ctrl.vpcKeyMutex = keymutex.NewHashed(500)

		vpcEmpty := &fabricv1.Vpc{
			ObjectMeta: metav1.ObjectMeta{
				Name: vpcName,
			},
			Spec: fabricv1.VpcSpec{
				StaticRoutes:   []*fabricv1.StaticRoute{},
				EnableExternal: false,
				PolicyRoutes:   nil,
			},
			Status: fabricv1.VpcStatus{
				Subnets:        []string{},
				EnableExternal: false,
			},
		}

		_, err := ctrl.config.FabricClient.FabricV1().Vpcs().Create(context.Background(), vpcEmpty, metav1.CreateOptions{})
		require.NoError(t, err)

		err = fakeinformers.vpcInformer.Informer().GetStore().Add(vpcEmpty)
		require.NoError(t, err)

		existingFabricRoutes := []*ovnnb.LogicalRouterStaticRoute{
			internalStaticRoute,
			managedStaticRoute,
		}

		externalIDs := map[string]string{"vendor": util.VendorTag}

		mockOvnClient.EXPECT().CreateLogicalRouter(vpcName).Return(nil)
		mockOvnClient.EXPECT().UpdateLogicalRouter(gomock.Any(), gomock.Any()).Return(nil)
		mockOvnClient.EXPECT().ListLogicalRouterStaticRoutes(vpcName, nil, nil, "", externalIDs).Return(existingFabricRoutes, nil)
		mockOvnClient.EXPECT().GetLogicalRouter(vpcName, false).Return(&ovnnb.LogicalRouter{
			Name: vpcName,
			Nat:  []string{},
		}, nil)
		mockOvnClient.EXPECT().DeleteLogicalRouterStaticRoute(vpcName, gomock.Any(), gomock.Any(), "10.0.0.0/24", "1.2.3.4").Return(nil)
		mockOvnClient.EXPECT().DeleteLogicalRouterStaticRoute(vpcName, gomock.Any(), gomock.Any(), "192.168.0.0/24", "10.0.0.1").Return(nil)
		mockOvnClient.EXPECT().ListLogicalRouterPolicies(vpcName, -1, nil, true).Return(nil, nil)
		mockOvnClient.EXPECT().ListLogicalSwitch(gomock.Any(), gomock.Any()).Return([]ovnnb.LogicalSwitch{}, nil).AnyTimes()
		mockOvnClient.EXPECT().ListLogicalRouter(gomock.Any(), gomock.Any()).Return([]ovnnb.LogicalRouter{}, nil).AnyTimes()
		mockOvnClient.EXPECT().DeleteLogicalRouterPort(fmt.Sprintf("bfd@%s", vpcName)).Return(nil)
		mockOvnClient.EXPECT().DeleteHAChassisGroup(fmt.Sprintf("bfd@%s", vpcName)).Return(nil)
		err = ctrl.handleAddOrUpdateVpc(vpcName)
		require.NoError(t, err)
	})

	t.Run("add static routes from VPC spec when none exist", func(t *testing.T) {
		fakeController := newFakeController(t)
		ctrl := fakeController.fakeController
		fakeinformers := fakeController.fakeInformers
		mockOvnClient := fakeController.mockOvnClient

		ctrl.vpcKeyMutex = keymutex.NewHashed(500)

		vpc := &fabricv1.Vpc{
			ObjectMeta: metav1.ObjectMeta{
				Name: vpcName,
			},
			Spec: fabricv1.VpcSpec{
				StaticRoutes: []*fabricv1.StaticRoute{
					{
						CIDR:       "192.168.0.0/24",
						NextHopIP:  "10.0.0.1",
						Policy:     fabricv1.PolicyDst,
						RouteTable: util.MainRouteTable,
					},
				},
				EnableExternal: false,
				PolicyRoutes:   nil,
			},
			Status: fabricv1.VpcStatus{
				Subnets:        []string{},
				EnableExternal: false,
			},
		}

		_, err := ctrl.config.FabricClient.FabricV1().Vpcs().Create(context.Background(), vpc, metav1.CreateOptions{})
		require.NoError(t, err)

		err = fakeinformers.vpcInformer.Informer().GetStore().Add(vpc)
		require.NoError(t, err)

		externalIDs := map[string]string{"vendor": util.VendorTag}

		mockOvnClient.EXPECT().CreateLogicalRouter(vpcName).Return(nil)
		mockOvnClient.EXPECT().UpdateLogicalRouter(gomock.Any(), gomock.Any()).Return(nil)
		mockOvnClient.EXPECT().ListLogicalRouterStaticRoutes(vpcName, nil, nil, "", externalIDs).Return(nil, nil)
		mockOvnClient.EXPECT().GetLogicalRouter(vpcName, false).Return(&ovnnb.LogicalRouter{
			Name: vpcName,
			Nat:  []string{},
		}, nil)
		mockOvnClient.EXPECT().AddLogicalRouterStaticRoute(
			vpcName,
			util.MainRouteTable,
			"dst-ip",
			"192.168.0.0/24",
			nil,
			externalIDs,
			"10.0.0.1",
		).Return(nil)
		mockOvnClient.EXPECT().ListLogicalRouterPolicies(vpcName, -1, nil, true).Return(nil, nil)
		mockOvnClient.EXPECT().ListLogicalSwitch(gomock.Any(), gomock.Any()).Return([]ovnnb.LogicalSwitch{}, nil).AnyTimes()
		mockOvnClient.EXPECT().ListLogicalRouter(gomock.Any(), gomock.Any()).Return([]ovnnb.LogicalRouter{}, nil).AnyTimes()
		mockOvnClient.EXPECT().DeleteLogicalRouterPort(fmt.Sprintf("bfd@%s", vpcName)).Return(nil)
		mockOvnClient.EXPECT().DeleteHAChassisGroup(fmt.Sprintf("bfd@%s", vpcName)).Return(nil)
		err = ctrl.handleAddOrUpdateVpc(vpcName)
		require.NoError(t, err)
	})
}

func Test_handleAddOrUpdateVpc_policyRoutes_ecmpNextHops(t *testing.T) {
	t.Parallel()

	vpcName := "test-vpc-policy"

	t.Run("empty NextHopIP with non-reroute action should pass nil next-hops", func(t *testing.T) {
		fakeController := newFakeController(t)
		ctrl := fakeController.fakeController
		fakeinformers := fakeController.fakeInformers
		mockOvnClient := fakeController.mockOvnClient

		ctrl.vpcKeyMutex = keymutex.NewHashed(500)

		vpc := &fabricv1.Vpc{
			ObjectMeta: metav1.ObjectMeta{
				Name: vpcName,
			},
			Spec: fabricv1.VpcSpec{
				StaticRoutes:   []*fabricv1.StaticRoute{},
				EnableExternal: false,
				PolicyRoutes: []*fabricv1.PolicyRoute{
					{
						Priority:  200,
						Match:     "ip4.src == 10.0.0.0/8",
						Action:    fabricv1.PolicyRouteActionDrop,
						NextHopIP: "",
					},
				},
			},
			Status: fabricv1.VpcStatus{
				Subnets:        []string{},
				EnableExternal: false,
			},
		}

		_, err := ctrl.config.FabricClient.FabricV1().Vpcs().Create(context.Background(), vpc, metav1.CreateOptions{})
		require.NoError(t, err)

		err = fakeinformers.vpcInformer.Informer().GetStore().Add(vpc)
		require.NoError(t, err)

		externalIDs := map[string]string{"vendor": util.VendorTag}

		mockOvnClient.EXPECT().CreateLogicalRouter(vpcName).Return(nil)
		mockOvnClient.EXPECT().UpdateLogicalRouter(gomock.Any(), gomock.Any()).Return(nil)
		mockOvnClient.EXPECT().ListLogicalRouterStaticRoutes(vpcName, nil, nil, "", externalIDs).Return(nil, nil)
		mockOvnClient.EXPECT().GetLogicalRouter(vpcName, false).Return(&ovnnb.LogicalRouter{
			Name: vpcName,
			Nat:  []string{},
		}, nil)
		mockOvnClient.EXPECT().ListLogicalRouterPolicies(vpcName, -1, nil, true).Return(nil, nil)

		mockOvnClient.EXPECT().AddLogicalRouterPolicy(
			vpcName,
			200,
			"ip4.src == 10.0.0.0/8",
			string(fabricv1.PolicyRouteActionDrop),
			([]string)(nil),
			([]string)(nil),
			externalIDs,
		).Return(nil)
		mockOvnClient.EXPECT().ListLogicalSwitch(gomock.Any(), gomock.Any()).Return([]ovnnb.LogicalSwitch{}, nil).AnyTimes()
		mockOvnClient.EXPECT().ListLogicalRouter(gomock.Any(), gomock.Any()).Return([]ovnnb.LogicalRouter{}, nil).AnyTimes()
		mockOvnClient.EXPECT().DeleteLogicalRouterPort(fmt.Sprintf("bfd@%s", vpcName)).Return(nil)
		mockOvnClient.EXPECT().DeleteHAChassisGroup(fmt.Sprintf("bfd@%s", vpcName)).Return(nil)
		err = ctrl.handleAddOrUpdateVpc(vpcName)
		require.NoError(t, err)
	})

	t.Run("ECMP next-hops are split correctly for custom VPC policy routes", func(t *testing.T) {
		fakeController := newFakeController(t)
		ctrl := fakeController.fakeController
		fakeinformers := fakeController.fakeInformers
		mockOvnClient := fakeController.mockOvnClient

		ctrl.vpcKeyMutex = keymutex.NewHashed(500)

		vpc := &fabricv1.Vpc{
			ObjectMeta: metav1.ObjectMeta{
				Name: vpcName,
			},
			Spec: fabricv1.VpcSpec{
				StaticRoutes:   []*fabricv1.StaticRoute{},
				EnableExternal: false,
				PolicyRoutes: []*fabricv1.PolicyRoute{
					{
						Priority:  100,
						Match:     "ip4.dst == 10.1.0.0/16",
						Action:    fabricv1.PolicyRouteActionReroute,
						NextHopIP: "192.168.1.1,192.168.1.2",
					},
				},
			},
			Status: fabricv1.VpcStatus{
				Subnets:        []string{},
				EnableExternal: false,
			},
		}

		_, err := ctrl.config.FabricClient.FabricV1().Vpcs().Create(context.Background(), vpc, metav1.CreateOptions{})
		require.NoError(t, err)

		err = fakeinformers.vpcInformer.Informer().GetStore().Add(vpc)
		require.NoError(t, err)

		externalIDs := map[string]string{"vendor": util.VendorTag}

		mockOvnClient.EXPECT().CreateLogicalRouter(vpcName).Return(nil)
		mockOvnClient.EXPECT().UpdateLogicalRouter(gomock.Any(), gomock.Any()).Return(nil)
		mockOvnClient.EXPECT().ListLogicalRouterStaticRoutes(vpcName, nil, nil, "", externalIDs).Return(nil, nil)
		mockOvnClient.EXPECT().GetLogicalRouter(vpcName, false).Return(&ovnnb.LogicalRouter{
			Name: vpcName,
			Nat:  []string{},
		}, nil)

		mockOvnClient.EXPECT().ListLogicalRouterPolicies(vpcName, -1, nil, true).Return(nil, nil)

		mockOvnClient.EXPECT().AddLogicalRouterPolicy(
			vpcName,
			100,
			"ip4.dst == 10.1.0.0/16",
			string(fabricv1.PolicyRouteActionReroute),
			[]string{"192.168.1.1", "192.168.1.2"},
			([]string)(nil),
			externalIDs,
		).Return(nil)
		mockOvnClient.EXPECT().ListLogicalSwitch(gomock.Any(), gomock.Any()).Return([]ovnnb.LogicalSwitch{}, nil).AnyTimes()
		mockOvnClient.EXPECT().ListLogicalRouter(gomock.Any(), gomock.Any()).Return([]ovnnb.LogicalRouter{}, nil).AnyTimes()
		mockOvnClient.EXPECT().DeleteLogicalRouterPort(fmt.Sprintf("bfd@%s", vpcName)).Return(nil)
		mockOvnClient.EXPECT().DeleteHAChassisGroup(fmt.Sprintf("bfd@%s", vpcName)).Return(nil)
		err = ctrl.handleAddOrUpdateVpc(vpcName)
		require.NoError(t, err)
	})
}

func TestDiffPolicyRouteWithLogical_NormalizesNextHopIPs(t *testing.T) {
	t.Parallel()

	target := []*fabricv1.PolicyRoute{{
		Priority:  32000,
		Match:     "ip4.src == 172.16.8.149/32",
		Action:    fabricv1.PolicyRouteActionReroute,
		NextHopIP: "172.31.255.253,172.31.255.254",
	}}

	existing := []*ovnnb.LogicalRouterPolicy{{
		Priority: 32000,
		Match:    "ip4.src == 172.16.8.149/32",
		Action:   string(fabricv1.PolicyRouteActionReroute),
		Nexthops: []string{"172.31.255.254", "172.31.255.253"},
	}}

	dels, adds := diffPolicyRouteWithLogical(existing, target)
	require.Empty(t, dels)
	require.Empty(t, adds)
}

func TestDiffPolicyRouteWithLogical_HandlesLegacyNextHopField(t *testing.T) {
	t.Parallel()

	nextHop := "172.31.255.253"
	target := []*fabricv1.PolicyRoute{{
		Priority:  32000,
		Match:     "ip4.src == 172.16.8.149/32",
		Action:    fabricv1.PolicyRouteActionReroute,
		NextHopIP: nextHop,
	}}

	existing := []*ovnnb.LogicalRouterPolicy{{
		Priority: 32000,
		Match:    "ip4.src == 172.16.8.149/32",
		Action:   string(fabricv1.PolicyRouteActionReroute),
		Nexthop:  &nextHop,
	}}

	dels, adds := diffPolicyRouteWithLogical(existing, target)
	require.Empty(t, dels)
	require.Empty(t, adds)
}

func TestReconcileVpcBfdLRPClearsHAChassisGroupWhenSelectorMatchesNoNodes(t *testing.T) {
	fakeController := newFakeController(t)
	ctrl := fakeController.fakeController
	mockOvnClient := fakeController.mockOvnClient

	vpc := &fabricv1.Vpc{
		ObjectMeta: metav1.ObjectMeta{Name: "test-vpc-bfd"},
		Spec: fabricv1.VpcSpec{
			BFDPort: &fabricv1.BFDPort{
				Enabled: true,
				IP:      "169.254.0.1/32",
				NodeSelector: &metav1.LabelSelector{
					MatchLabels: map[string]string{"egress": "true"},
				},
			},
		},
	}

	portName := "bfd@test-vpc-bfd"
	networks := []string{"169.254.0.1/32"}
	mockOvnClient.EXPECT().CreateLogicalRouterPort(vpc.Name, portName, "", networks).Return(nil)
	mockOvnClient.EXPECT().UpdateLogicalRouterPortNetworks(portName, networks).Return(nil)
	mockOvnClient.EXPECT().UpdateLogicalRouterPortOptions(portName, map[string]string{"bfd-only": "true"}).Return(nil)
	mockOvnClient.EXPECT().CreateHAChassisGroup(portName, []string{}, map[string]string{"lrp": portName}).Return(nil)
	mockOvnClient.EXPECT().SetLogicalRouterPortHAChassisGroup(portName, portName).Return(nil)

	name, nodes, err := ctrl.reconcileVpcBfdLRP(vpc)
	require.NoError(t, err)
	require.Equal(t, portName, name)
	require.Empty(t, nodes)
}

type fixedNodeLister struct {
	listerv1.NodeLister
	nodes []*corev1.Node
}

func (l fixedNodeLister) List(labels.Selector) ([]*corev1.Node, error) {
	return slices.Clone(l.nodes), nil
}

// The order of the chassis gives their priorities, so it must not change from
// one sync to the next.
func TestReconcileVpcBfdLRPOrdersNodesByName(t *testing.T) {
	var nodes []*corev1.Node
	for _, name := range []string{"node-e", "node-c", "node-a", "node-d", "node-b"} {
		nodes = append(nodes, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}})
	}
	fakeController := newFakeController(t)
	ctrl := fakeController.fakeController
	ctrl.nodesLister = fixedNodeLister{nodes: nodes}
	mockOvnClient := fakeController.mockOvnClient

	vpc := &fabricv1.Vpc{
		ObjectMeta: metav1.ObjectMeta{Name: "test-vpc-bfd"},
		Spec:       fabricv1.VpcSpec{BFDPort: &fabricv1.BFDPort{Enabled: true, IP: "169.254.0.1/32"}},
	}

	for _, node := range []string{"node-a", "node-b", "node-c"} {
		fakeController.mockOvnSbClient.EXPECT().GetChassisByHost(node).Return(&ovnsb.Chassis{Name: "chassis-" + node}, nil)
	}
	portName := "bfd@test-vpc-bfd"
	networks := []string{"169.254.0.1/32"}
	mockOvnClient.EXPECT().CreateLogicalRouterPort(vpc.Name, portName, "", networks).Return(nil)
	mockOvnClient.EXPECT().UpdateLogicalRouterPortNetworks(portName, networks).Return(nil)
	mockOvnClient.EXPECT().UpdateLogicalRouterPortOptions(portName, map[string]string{"bfd-only": "true"}).Return(nil)
	mockOvnClient.EXPECT().CreateHAChassisGroup(portName, []string{"chassis-node-a", "chassis-node-b", "chassis-node-c"}, map[string]string{"lrp": portName}).Return(nil)
	mockOvnClient.EXPECT().SetLogicalRouterPortHAChassisGroup(portName, portName).Return(nil)

	_, names, err := ctrl.reconcileVpcBfdLRP(vpc)
	require.NoError(t, err)
	require.Equal(t, []string{"node-a", "node-b", "node-c"}, names)
}

func TestReconcileVpcBfdLRPNodesWithoutChassis(t *testing.T) {
	vpc := &fabricv1.Vpc{
		ObjectMeta: metav1.ObjectMeta{Name: "test-vpc-bfd"},
		Spec:       fabricv1.VpcSpec{BFDPort: &fabricv1.BFDPort{Enabled: true, IP: "169.254.0.1/32"}},
	}
	setup := func(t *testing.T, missing ...string) *fakeController {
		var nodes []*corev1.Node
		for _, name := range []string{"node-a", "node-b", "node-c", "node-d"} {
			nodes = append(nodes, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}})
		}
		fake := newFakeController(t)
		fake.fakeController.nodesLister = fixedNodeLister{nodes: nodes}
		fake.mockOvnSbClient.EXPECT().GetChassisByHost(gomock.Any()).DoAndReturn(func(node string) (*ovnsb.Chassis, error) {
			if slices.Contains(missing, node) {
				return nil, errors.New("no chassis")
			}
			return &ovnsb.Chassis{Name: "chassis-" + node}, nil
		}).AnyTimes()
		return fake
	}

	expectGroup := func(fake *fakeController, chassis ...string) {
		portName := "bfd@test-vpc-bfd"
		networks := []string{"169.254.0.1/32"}
		fake.mockOvnClient.EXPECT().CreateLogicalRouterPort(vpc.Name, portName, "", networks).Return(nil)
		fake.mockOvnClient.EXPECT().UpdateLogicalRouterPortNetworks(portName, networks).Return(nil)
		fake.mockOvnClient.EXPECT().UpdateLogicalRouterPortOptions(portName, map[string]string{"bfd-only": "true"}).Return(nil)
		fake.mockOvnClient.EXPECT().CreateHAChassisGroup(portName, chassis, map[string]string{"lrp": portName}).Return(nil)
		fake.mockOvnClient.EXPECT().SetLogicalRouterPortHAChassisGroup(portName, portName).Return(nil)
	}

	t.Run("the next node takes its place", func(t *testing.T) {
		fake := setup(t, "node-b")
		expectGroup(fake, "chassis-node-a", "chassis-node-c", "chassis-node-d")

		_, names, err := fake.fakeController.reconcileVpcBfdLRP(vpc)
		require.NoError(t, err)
		require.Equal(t, []string{"node-a", "node-c", "node-d"}, names)
	})

	t.Run("fewer than three nodes have a chassis", func(t *testing.T) {
		fake := setup(t, "node-b", "node-c")
		expectGroup(fake, "chassis-node-a", "chassis-node-d")

		_, names, err := fake.fakeController.reconcileVpcBfdLRP(vpc)
		require.NoError(t, err)
		require.Equal(t, []string{"node-a", "node-d"}, names)
	})

	t.Run("no node has a chassis", func(t *testing.T) {
		fake := setup(t, "node-a", "node-b", "node-c", "node-d")
		_, _, err := fake.fakeController.reconcileVpcBfdLRP(vpc)
		require.ErrorContains(t, err, "failed to get chassis of node node-d")
	})

	t.Run("a selected node has no chassis", func(t *testing.T) {
		fake := setup(t, "node-b")
		selected := vpc.DeepCopy()
		selected.Spec.BFDPort.NodeSelector = &metav1.LabelSelector{}
		_, _, err := fake.fakeController.reconcileVpcBfdLRP(selected)
		require.ErrorContains(t, err, "failed to get chassis of node node-b")
	})
}

func Test_createVpcRouter_dynamicRouting(t *testing.T) {
	t.Parallel()

	t.Run("dynamic routing enabled sets lr options", func(t *testing.T) {
		fakeController := newFakeController(t)
		ctrl := fakeController.fakeController
		mockOvnClient := fakeController.mockOvnClient

		vpc := &fabricv1.Vpc{
			ObjectMeta: metav1.ObjectMeta{Name: "test-vpc-dr"},
			Spec: fabricv1.VpcSpec{
				DynamicRouting: &fabricv1.VpcDynamicRouting{
					Enabled:      true,
					Redistribute: []fabricv1.RedistributeType{fabricv1.RedistributeNAT, fabricv1.RedistributeLB},
					LocalOnly:    true,
					VrfName:      "vpc-dr",
					VrfID:        1001,
				},
			},
		}

		mockOvnClient.EXPECT().CreateLogicalRouter(vpc.Name).Return(nil)
		mockOvnClient.EXPECT().GetLogicalRouter(vpc.Name, false).Return(&ovnnb.LogicalRouter{Name: vpc.Name}, nil)
		mockOvnClient.EXPECT().UpdateLogicalRouter(gomock.Any(), gomock.Any()).DoAndReturn(
			func(lr *ovnnb.LogicalRouter, _ ...any) error {
				require.Equal(t, map[string]string{
					"mac_binding_age_threshold":               "300",
					"dynamic_neigh_routers":                   "true",
					"dynamic-routing":                         "true",
					"dynamic-routing-redistribute-local-only": "true",
					"dynamic-routing-vrf-name":                "vpc-dr",
					"dynamic-routing-vrf-id":                  "1001",
				}, lr.Options)
				return nil
			},
		)

		require.NoError(t, ctrl.createVpcRouter(vpc, true))
	})

	t.Run("dynamic routing disabled clears lr options", func(t *testing.T) {
		fakeController := newFakeController(t)
		ctrl := fakeController.fakeController
		mockOvnClient := fakeController.mockOvnClient

		vpc := &fabricv1.Vpc{
			ObjectMeta: metav1.ObjectMeta{Name: "test-vpc-dr-off"},
			Spec:       fabricv1.VpcSpec{},
		}

		mockOvnClient.EXPECT().CreateLogicalRouter(vpc.Name).Return(nil)
		mockOvnClient.EXPECT().GetLogicalRouter(vpc.Name, false).Return(&ovnnb.LogicalRouter{
			Name: vpc.Name,
			Options: map[string]string{
				"mac_binding_age_threshold": "300",
				"dynamic_neigh_routers":     "true",
				"dynamic-routing":           "true",
			},
		}, nil)
		mockOvnClient.EXPECT().UpdateLogicalRouter(gomock.Any(), gomock.Any()).DoAndReturn(
			func(lr *ovnnb.LogicalRouter, _ ...any) error {
				require.Equal(t, map[string]string{
					"mac_binding_age_threshold": "300",
					"dynamic_neigh_routers":     "true",
				}, lr.Options)
				return nil
			},
		)

		require.NoError(t, ctrl.createVpcRouter(vpc, true))
	})
}

func Test_reconcileVpcDynamicRoutingLrpOptions(t *testing.T) {
	t.Parallel()

	routerPorts := []ovnnb.LogicalRouterPort{
		{Name: "test-vpc-dr-int"},
		{Name: "test-vpc-dr-external204"},
		{Name: "test-vpc-dr-peer"},
	}

	newVpc := func(dr *fabricv1.VpcDynamicRouting) *fabricv1.Vpc {
		return &fabricv1.Vpc{
			ObjectMeta: metav1.ObjectMeta{Name: "test-vpc-dr"},
			Spec:       fabricv1.VpcSpec{EnableExternal: true, DynamicRouting: dr},
			Status:     fabricv1.VpcStatus{Subnets: []string{"int"}},
		}
	}

	tests := []struct {
		name string
		dr   *fabricv1.VpcDynamicRouting
		want map[string]map[string]string
	}{
		{
			name: "nat and lb ride the subnet lrp only",
			dr: &fabricv1.VpcDynamicRouting{
				Enabled: true,
				Redistribute: []fabricv1.RedistributeType{
					fabricv1.RedistributeNAT, fabricv1.RedistributeLB, fabricv1.RedistributeStatic,
				},
			},
			want: map[string]map[string]string{
				"test-vpc-dr-int":         {"dynamic-routing-maintain-vrf": "", "dynamic-routing-redistribute": "nat,lb,static"},
				"test-vpc-dr-external204": {"dynamic-routing-maintain-vrf": "", "dynamic-routing-redistribute": "static"},
				"test-vpc-dr-peer":        {"dynamic-routing-maintain-vrf": "", "dynamic-routing-redistribute": "static"},
			},
		},
		{
			name: "maintain vrf rides the external gateway lrp only",
			dr: &fabricv1.VpcDynamicRouting{
				Enabled:     true,
				MaintainVrf: true,
				Redistribute: []fabricv1.RedistributeType{
					fabricv1.RedistributeNAT, fabricv1.RedistributeLB, fabricv1.RedistributeStatic,
				},
			},
			want: map[string]map[string]string{
				"test-vpc-dr-int":         {"dynamic-routing-maintain-vrf": "", "dynamic-routing-redistribute": "nat,lb,static"},
				"test-vpc-dr-external204": {"dynamic-routing-maintain-vrf": "true", "dynamic-routing-redistribute": "static"},
				"test-vpc-dr-peer":        {"dynamic-routing-maintain-vrf": "", "dynamic-routing-redistribute": "static"},
			},
		},
		{
			name: "a nat only vpc leaves the external gateway lrp empty",
			dr: &fabricv1.VpcDynamicRouting{
				Enabled:      true,
				Redistribute: []fabricv1.RedistributeType{fabricv1.RedistributeNAT},
			},
			want: map[string]map[string]string{
				"test-vpc-dr-int":         {"dynamic-routing-maintain-vrf": "", "dynamic-routing-redistribute": "nat"},
				"test-vpc-dr-external204": {"dynamic-routing-maintain-vrf": "", "dynamic-routing-redistribute": ""},
				"test-vpc-dr-peer":        {"dynamic-routing-maintain-vrf": "", "dynamic-routing-redistribute": ""},
			},
		},
		{
			name: "dynamic routing disabled clears every lrp",
			dr:   nil,
			want: map[string]map[string]string{
				"test-vpc-dr-int":         {"dynamic-routing-maintain-vrf": "", "dynamic-routing-redistribute": ""},
				"test-vpc-dr-external204": {"dynamic-routing-maintain-vrf": "", "dynamic-routing-redistribute": ""},
				"test-vpc-dr-peer":        {"dynamic-routing-maintain-vrf": "", "dynamic-routing-redistribute": ""},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeController := newFakeController(t)
			ctrl := fakeController.fakeController
			mockOvnClient := fakeController.mockOvnClient
			ctrl.config.ExternalGatewaySwitch = "external204"

			mockOvnClient.EXPECT().ListLogicalRouterPorts(map[string]string{"lr": "test-vpc-dr"}, nil).Return(routerPorts, nil)
			for lrpName, options := range tt.want {
				mockOvnClient.EXPECT().UpdateLogicalRouterPortOptions(lrpName, options).Return(nil)
			}

			require.NoError(t, ctrl.reconcileVpcDynamicRoutingLrpOptions(newVpc(tt.dr)))
		})
	}
}

func Test_enqueueUpdateVpc_dynamicRouting(t *testing.T) {
	t.Parallel()

	baseVpc := func() *fabricv1.Vpc {
		return &fabricv1.Vpc{
			ObjectMeta: metav1.ObjectMeta{Name: "test-vpc-dr", ResourceVersion: "1"},
			Spec: fabricv1.VpcSpec{
				EnableExternal: true,
				DynamicRouting: &fabricv1.VpcDynamicRouting{
					Enabled:      true,
					Redistribute: []fabricv1.RedistributeType{fabricv1.RedistributeNAT},
				},
			},
		}
	}

	tests := []struct {
		name     string
		mutate   func(vpc *fabricv1.Vpc)
		enqueued bool
	}{
		{
			name:     "no change is skipped",
			mutate:   func(*fabricv1.Vpc) {},
			enqueued: false,
		},
		{
			name:     "disabling dynamic routing is enqueued",
			mutate:   func(vpc *fabricv1.Vpc) { vpc.Spec.DynamicRouting.Enabled = false },
			enqueued: true,
		},
		{
			name: "redistribute change is enqueued",
			mutate: func(vpc *fabricv1.Vpc) {
				vpc.Spec.DynamicRouting.Redistribute = []fabricv1.RedistributeType{fabricv1.RedistributeLB}
			},
			enqueued: true,
		},
		{
			name:     "removing the whole block is enqueued",
			mutate:   func(vpc *fabricv1.Vpc) { vpc.Spec.DynamicRouting = nil },
			enqueued: true,
		},
		{
			name: "adding the block to a vpc without it is enqueued",
			mutate: func(vpc *fabricv1.Vpc) {
				vpc.Spec.DynamicRouting.MaintainVrf = true
			},
			enqueued: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			ctrl := &Controller{
				addOrUpdateVpcQueue: newTypedRateLimitingQueue[string]("AddOrUpdateVpc", nil),
				vpcLastPoliciesMap:  xsync.NewMap[string, string](),
			}
			defer ctrl.addOrUpdateVpcQueue.ShutDown()

			oldVpc, newVpc := baseVpc(), baseVpc()
			newVpc.ResourceVersion = "2"
			tt.mutate(newVpc)

			ctrl.enqueueUpdateVpc(oldVpc, newVpc)
			require.Equal(t, tt.enqueued, ctrl.addOrUpdateVpcQueue.Len() == 1)
		})
	}
}

func TestVpcExternalSubnets(t *testing.T) {
	t.Parallel()

	vpc := &fabricv1.Vpc{Spec: fabricv1.VpcSpec{ExtraExternalSubnets: []string{"vlan-a", "vlan-b"}}}
	require.Equal(t, []string{"external", "vlan-a", "vlan-b"}, vpcExternalSubnets(vpc, "external"))
	require.Equal(t, []string{"vlan-a", "vlan-b"}, vpcExternalSubnets(vpc, ""))
	require.Equal(t, []string{"external"}, vpcExternalSubnets(&fabricv1.Vpc{}, "external"))
}

func TestPlanVpcExternalSubnetChanges(t *testing.T) {
	t.Parallel()

	vpc := func(specEnabled bool, specExtra []string, statusEnabled bool, statusExtra []string) *fabricv1.Vpc {
		return &fabricv1.Vpc{
			Spec:   fabricv1.VpcSpec{EnableExternal: specEnabled, ExtraExternalSubnets: specExtra},
			Status: fabricv1.VpcStatus{EnableExternal: statusEnabled, ExtraExternalSubnets: statusExtra},
		}
	}
	cases := []struct {
		name             string
		vpc              *fabricv1.Vpc
		defaultExists    bool
		defaultConnected bool
		wantConnect      []string
		wantDisconnect   []string
	}{
		{
			name:          "first enable with no extras connects the default subnet",
			vpc:           vpc(true, nil, false, nil),
			defaultExists: true,
			wantConnect:   []string{"external"},
		},
		{
			name:          "first enable with extras connects only the extras",
			vpc:           vpc(true, []string{"vlan-a"}, false, nil),
			defaultExists: true,
			wantConnect:   []string{"vlan-a"},
		},
		{
			name:             "extras added later disconnect the default subnet",
			vpc:              vpc(true, []string{"vlan-a"}, true, nil),
			defaultExists:    true,
			defaultConnected: true,
			wantConnect:      []string{"vlan-a"},
			wantDisconnect:   []string{"external"},
		},
		{
			name:             "a default subnet left over next to extras is disconnected",
			vpc:              vpc(true, []string{"vlan-a"}, true, []string{"vlan-a"}),
			defaultExists:    true,
			defaultConnected: true,
			wantDisconnect:   []string{"external"},
		},
		{
			name:             "a list that names the connected default subnet keeps its port",
			vpc:              vpc(true, []string{"external", "vlan-a"}, true, nil),
			defaultExists:    true,
			defaultConnected: true,
			wantConnect:      []string{"vlan-a"},
		},
		{
			name:             "a listed default subnet stays connected",
			vpc:              vpc(true, []string{"external", "vlan-a"}, true, []string{"external", "vlan-a"}),
			defaultExists:    true,
			defaultConnected: true,
		},
		{
			name:          "a listed default subnet is connected when it has no port",
			vpc:           vpc(true, []string{"external"}, false, nil),
			defaultExists: true,
			wantConnect:   []string{"external"},
		},
		{
			name:           "extras removed reconnect the default subnet",
			vpc:            vpc(true, nil, true, []string{"vlan-a"}),
			defaultExists:  true,
			wantConnect:    []string{"external"},
			wantDisconnect: []string{"vlan-a"},
		},
		{
			name:             "steady state changes nothing",
			vpc:              vpc(true, nil, true, nil),
			defaultExists:    true,
			defaultConnected: true,
		},
		{
			name:          "a default lrp deleted by hand is not recreated",
			vpc:           vpc(true, nil, true, nil),
			defaultExists: true,
		},
		{
			name:             "disable disconnects everything",
			vpc:              vpc(false, nil, true, []string{"vlan-a", "vlan-b"}),
			defaultExists:    true,
			defaultConnected: true,
			wantDisconnect:   []string{"external", "vlan-a", "vlan-b"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			connect, disconnect := planVpcExternalSubnetChanges(tc.vpc, "external", tc.defaultExists, tc.defaultConnected)
			require.Equal(t, tc.wantConnect, connect)
			require.Equal(t, tc.wantDisconnect, disconnect)
		})
	}
}

func TestReconcileVpcExternalSubnetConnectionsDropsDefaultNextToExtras(t *testing.T) {
	t.Parallel()

	vpc := &fabricv1.Vpc{
		ObjectMeta: metav1.ObjectMeta{Name: "vpc-transit"},
		Spec:       fabricv1.VpcSpec{EnableExternal: true, ExtraExternalSubnets: []string{"transit"}},
		Status:     fabricv1.VpcStatus{EnableExternal: true, ExtraExternalSubnets: []string{"transit"}},
	}
	fakeController := newFakeController(t)
	ctrl := fakeController.fakeController
	mockOvnClient := fakeController.mockOvnClient
	ctrl.config.ExternalGatewaySwitch = "external"

	mockOvnClient.EXPECT().LogicalRouterPortExists("vpc-transit-external").Return(true, nil)
	mockOvnClient.EXPECT().RemoveLogicalPatchPort("external-vpc-transit", "vpc-transit-external").Return(nil)
	mockOvnClient.EXPECT().DeleteBFDByDstIP("vpc-transit-external", "").Return(nil)

	require.NoError(t, ctrl.reconcileVpcExternalSubnetConnections(vpc, true))
}

func TestReconcileVpcExternalSubnetConnectionsKeepsSteadyState(t *testing.T) {
	t.Parallel()

	vpc := &fabricv1.Vpc{
		ObjectMeta: metav1.ObjectMeta{Name: "vpc-default"},
		Spec:       fabricv1.VpcSpec{EnableExternal: true},
		Status:     fabricv1.VpcStatus{EnableExternal: true},
	}
	fakeController := newFakeController(t)
	ctrl := fakeController.fakeController
	ctrl.config.ExternalGatewaySwitch = "external"

	fakeController.mockOvnClient.EXPECT().LogicalRouterPortExists("vpc-default-external").Return(true, nil)

	require.NoError(t, ctrl.reconcileVpcExternalSubnetConnections(vpc, true))
}
