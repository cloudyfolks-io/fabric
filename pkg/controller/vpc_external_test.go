package controller

import (
	"errors"
	"testing"

	"github.com/puzpuzpuz/xsync/v4"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/utils/keymutex"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnsb"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

const externalPortMAC = "00:00:00:00:00:10"

func newExternalPortController(t *testing.T, vpc *fabricv1.Vpc) *fakeController {
	t.Helper()
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Vpcs: []*fabricv1.Vpc{vpc},
		Subnets: []*fabricv1.Subnet{{
			ObjectMeta: metav1.ObjectMeta{Name: "public"},
			Spec:       fabricv1.SubnetSpec{CIDRBlock: "192.0.2.0/24", Gateway: "192.0.2.1", Protocol: fabricv1.ProtocolIPv4},
		}},
		Nodes: []*corev1.Node{{ObjectMeta: metav1.ObjectMeta{
			Name:        "gw",
			Labels:      map[string]string{util.ExGatewayLabel: "true"},
			Annotations: map[string]string{util.ChassisAnnotation: "chassis-gw"},
		}}},
	})
	require.NoError(t, err)
	require.NoError(t, fc.fakeController.ipam.AddOrUpdateSubnet("public", "192.0.2.0/24", "192.0.2.1", nil))
	fc.mockOvnSbClient.EXPECT().GetChassis("chassis-gw", false).Return(&ovnsb.Chassis{Name: "chassis-gw"}, nil).AnyTimes()
	return fc
}

func legacyEip(name, subnet, kind, address, mac string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": fabricv1.SchemeGroupVersion.String(),
		"kind":       "OvnEip",
		"metadata":   map[string]any{"name": name, "labels": map[string]any{util.OvnEipTypeLabel: kind}},
		"spec":       map[string]any{"externalSubnet": subnet, "v4Ip": address, "macAddress": mac, "type": kind},
	}}
}

func createLegacyEip(t *testing.T, c *Controller, eip *unstructured.Unstructured) {
	t.Helper()
	_, err := c.config.DynamicClient.Resource(ovnEipResource).Create(t.Context(), eip, metav1.CreateOptions{})
	require.NoError(t, err)
}

func storedExternalPorts(t *testing.T, c *Controller, vpc string) []fabricv1.VpcExternalPort {
	t.Helper()
	stored, err := c.config.FabricClient.FabricV1().Vpcs().Get(t.Context(), vpc, metav1.GetOptions{})
	require.NoError(t, err)
	return stored.Status.ExternalPorts
}

func requirePortAddress(t *testing.T, c *Controller, port, address string) {
	t.Helper()
	held := c.ipam.GetPodAddress(port)
	require.Len(t, held, 1)
	require.Equal(t, address, held[0].IP)
}

func TestAddVpcExternalSubnetStoresTheAddressInTheVpc(t *testing.T) {
	fc := newExternalPortController(t, &fabricv1.Vpc{ObjectMeta: metav1.ObjectMeta{Name: "vpc1"}})
	c := fc.fakeController
	fc.mockOvnClient.EXPECT().GetLogicalRouterPort("vpc1-public", true).Return(nil, nil)
	var network, mac string
	fc.mockOvnClient.EXPECT().CreateLogicalPatchPort("public", "vpc1", "public-vpc1", "vpc1-public", gomock.Any(), gomock.Any(), "chassis-gw").
		DoAndReturn(func(_, _, _, _, ip, m string, _ ...string) error {
			network, mac = ip, m
			return nil
		})

	require.NoError(t, c.handleAddVpcExternalSubnet("vpc1", "public"))

	ports := storedExternalPorts(t, c, "vpc1")
	require.Len(t, ports, 1)
	require.Equal(t, "public", ports[0].Subnet)
	require.Equal(t, ports[0].IP+"/24", network)
	require.Equal(t, ports[0].MAC, mac)
	requirePortAddress(t, c, "vpc1-public", ports[0].IP)
	eips, err := c.config.DynamicClient.Resource(ovnEipResource).List(t.Context(), metav1.ListOptions{})
	require.NoError(t, err)
	require.Empty(t, eips.Items)
}

func TestAddVpcExternalSubnetKeepsTheAddressOfAnOldEip(t *testing.T) {
	fc := newExternalPortController(t, &fabricv1.Vpc{ObjectMeta: metav1.ObjectMeta{Name: "vpc1"}})
	c := fc.fakeController
	createLegacyEip(t, c, legacyEip("vpc1-public", "public", util.OvnEipTypeLRP, "192.0.2.77", externalPortMAC))
	fc.mockOvnClient.EXPECT().GetLogicalRouterPort("vpc1-public", true).Return(nil, nil)
	fc.mockOvnClient.EXPECT().CreateLogicalPatchPort("public", "vpc1", "public-vpc1", "vpc1-public", "192.0.2.77/24", externalPortMAC, "chassis-gw").Return(nil)

	require.NoError(t, c.handleAddVpcExternalSubnet("vpc1", "public"))

	require.Equal(t, []fabricv1.VpcExternalPort{{Subnet: "public", IP: "192.0.2.77", MAC: externalPortMAC}}, storedExternalPorts(t, c, "vpc1"))
	requirePortAddress(t, c, "vpc1-public", "192.0.2.77")
}

func TestAddVpcExternalSubnetKeepsTheStoredAddress(t *testing.T) {
	fc := newExternalPortController(t, &fabricv1.Vpc{
		ObjectMeta: metav1.ObjectMeta{Name: "vpc1"},
		Status:     fabricv1.VpcStatus{ExternalPorts: []fabricv1.VpcExternalPort{{Subnet: "public", IP: "192.0.2.66", MAC: externalPortMAC}}},
	})
	c := fc.fakeController
	fc.mockOvnClient.EXPECT().CreateLogicalPatchPort("public", "vpc1", "public-vpc1", "vpc1-public", "192.0.2.66/24", externalPortMAC, "chassis-gw").Return(nil)

	require.NoError(t, c.handleAddVpcExternalSubnet("vpc1", "public"))

	requirePortAddress(t, c, "vpc1-public", "192.0.2.66")
}

// An upgraded router has its port and no entry in the status.
func TestEnsureVpcExternalPortsRecordsAnExistingPort(t *testing.T) {
	vpc := &fabricv1.Vpc{
		ObjectMeta: metav1.ObjectMeta{Name: "vpc1"},
		Spec:       fabricv1.VpcSpec{EnableExternal: true, ExtraExternalSubnets: []string{"public"}},
	}
	fc := newExternalPortController(t, vpc)
	c := fc.fakeController
	fc.mockOvnClient.EXPECT().GetLogicalRouterPort("vpc1-public", true).
		Return(&ovnnb.LogicalRouterPort{Name: "vpc1-public", MAC: externalPortMAC, Networks: []string{"192.0.2.55/24"}}, nil)

	require.NoError(t, c.ensureVpcExternalPorts(vpc))

	require.Equal(t, []fabricv1.VpcExternalPort{{Subnet: "public", IP: "192.0.2.55", MAC: externalPortMAC}}, storedExternalPorts(t, c, "vpc1"))
	requirePortAddress(t, c, "vpc1-public", "192.0.2.55")
}

func TestMarkedPortSurvivesVpcSyncAndAnotherRestart(t *testing.T) {
	vpc := &fabricv1.Vpc{
		ObjectMeta: metav1.ObjectMeta{Name: "shared"},
		Spec:       fabricv1.VpcSpec{EnableExternal: true, ExtraExternalSubnets: []string{"public"}},
	}
	live := ovnnb.LogicalRouterPort{
		Name: "shared-public", MAC: externalPortMAC, Networks: []string{"192.0.2.68/24"},
		ExternalIDs: map[string]string{util.RouterPortKey: "public"},
	}
	for restart := range 2 {
		fc := newExternalPortController(t, vpc)
		c := fc.fakeController
		createLegacyEip(t, c, legacyEip(live.Name, "public", util.OvnEipTypeLRP, "192.0.2.77", "00:00:00:00:00:12"))
		fc.mockOvnClient.EXPECT().ListLogicalRouterPorts(gomock.Nil(), gomock.Any()).Return([]ovnnb.LogicalRouterPort{live}, nil)
		if restart == 0 {
			fc.mockOvnClient.EXPECT().GetLogicalRouterPort(live.Name, true).Return(&live, nil)
		}
		require.NoError(t, c.InitIPAM())
		requirePortAddress(t, c, live.Name, "192.0.2.68")
		require.NoError(t, c.ensureVpcExternalPorts(vpc))
		requirePortAddress(t, c, live.Name, "192.0.2.68")
		vpc = vpc.DeepCopy()
		vpc.Status.ExternalPorts = storedExternalPorts(t, c, vpc.Name)
		require.Equal(t, []fabricv1.VpcExternalPort{{Subnet: "public", IP: "192.0.2.68", MAC: live.MAC}}, vpc.Status.ExternalPorts)
	}
}

func TestMarkedPortOnAnotherSubnetCannotBeReassigned(t *testing.T) {
	vpc := &fabricv1.Vpc{ObjectMeta: metav1.ObjectMeta{Name: "shared"}}
	fc := newExternalPortController(t, vpc)
	fc.mockOvnClient.EXPECT().GetLogicalRouterPort("shared-public", true).Return(&ovnnb.LogicalRouterPort{
		ExternalIDs: map[string]string{util.RouterPortKey: "other"},
	}, nil)
	_, known, err := fc.fakeController.knownExternalPort(vpc, "public")
	require.ErrorContains(t, err, "different subnet")
	require.False(t, known)
}

func TestDelVpcExternalSubnetReleasesTheAddress(t *testing.T) {
	fc := newExternalPortController(t, &fabricv1.Vpc{
		ObjectMeta: metav1.ObjectMeta{Name: "vpc1"},
		Status:     fabricv1.VpcStatus{ExternalPorts: []fabricv1.VpcExternalPort{{Subnet: "public", IP: "192.0.2.66", MAC: externalPortMAC}}},
	})
	c := fc.fakeController
	createLegacyEip(t, c, legacyEip("vpc1-public", "public", util.OvnEipTypeLRP, "192.0.2.66", externalPortMAC))
	_, _, _, err := c.ipam.GetStaticAddress("vpc1-public", "vpc1-public", "192.0.2.66", nil, "public", true)
	require.NoError(t, err)
	fc.mockOvnClient.EXPECT().RemoveLogicalPatchPort("public-vpc1", "vpc1-public").Return(nil)
	fc.mockOvnClient.EXPECT().DeleteBFDByDstIP("vpc1-public", "").Return(nil)

	require.NoError(t, c.handleDelVpcExternalSubnet("vpc1", "public"))

	require.Empty(t, storedExternalPorts(t, c, "vpc1"))
	require.Empty(t, c.ipam.GetPodAddress("vpc1-public"))
	_, err = c.config.DynamicClient.Resource(ovnEipResource).Get(t.Context(), "vpc1-public", metav1.GetOptions{})
	require.True(t, k8serrors.IsNotFound(err))
}

// A name alone does not establish that the address belongs to the port.
func TestLegacyEipNameCollision(t *testing.T) {
	for _, tc := range []struct{ kind, subnet string }{
		{util.OvnEipTypeNAT, "public"},
		{util.OvnEipTypeLRP, "another"},
	} {
		t.Run(tc.kind+"-"+tc.subnet, func(t *testing.T) {
			vpc := &fabricv1.Vpc{ObjectMeta: metav1.ObjectMeta{Name: "vpc1"}}
			fc := newExternalPortController(t, vpc)
			c := fc.fakeController
			eips := c.config.DynamicClient.Resource(ovnEipResource)
			eip := legacyEip("vpc1-public", tc.subnet, tc.kind, "192.0.2.77", externalPortMAC)
			createLegacyEip(t, c, eip)

			fc.mockOvnClient.EXPECT().GetLogicalRouterPort("vpc1-public", true).Return(nil, nil)
			_, known, err := c.knownExternalPort(vpc, "public")
			require.NoError(t, err)
			require.False(t, known)

			fc.mockOvnClient.EXPECT().RemoveLogicalPatchPort("public-vpc1", "vpc1-public").Return(nil)
			fc.mockOvnClient.EXPECT().DeleteBFDByDstIP("vpc1-public", "").Return(nil)
			require.NoError(t, c.handleDelVpcExternalSubnet("vpc1", "public"))
			kept, err := eips.Get(t.Context(), eip.GetName(), metav1.GetOptions{})
			require.NoError(t, err)
			require.Nil(t, kept.GetDeletionTimestamp())
		})
	}
}

func TestInitIPAMRestoresRouterPorts(t *testing.T) {
	fc := newExternalPortController(t, &fabricv1.Vpc{
		ObjectMeta: metav1.ObjectMeta{Name: "vpc1"},
		Status:     fabricv1.VpcStatus{ExternalPorts: []fabricv1.VpcExternalPort{{Subnet: "public", IP: "192.0.2.66", MAC: externalPortMAC}}},
	})
	c := fc.fakeController
	// Once the Vpc has the port, an older record cannot overwrite its address.
	createLegacyEip(t, c, legacyEip("vpc1-public", "public", util.OvnEipTypeLRP, "192.0.2.76", externalPortMAC))
	createLegacyEip(t, c, legacyEip("vpc2-public", "public", util.OvnEipTypeLRP, "192.0.2.67", "00:00:00:00:00:11"))
	// The marked port wins before Vpc status exists, including against
	// a collision on another subnet and against a stale address here.
	createLegacyEip(t, c, legacyEip("egw-public", "removed", util.OvnEipTypeLRP, "198.51.100.8", externalPortMAC))
	createLegacyEip(t, c, legacyEip("egw-next", "public", util.OvnEipTypeLRP, "192.0.2.77", "00:00:00:00:00:15"))
	// A stale label on an address and a port that is being deleted must
	// not reserve addresses at the next start.
	other := legacyEip("not-a-port", "public", util.OvnEipTypeNAT, "192.0.2.69", "00:00:00:00:00:13")
	other.SetLabels(map[string]string{util.OvnEipTypeLabel: util.OvnEipTypeLRP})
	createLegacyEip(t, c, other)
	removed := legacyEip("deleted-port", "public", util.OvnEipTypeLRP, "192.0.2.70", "00:00:00:00:00:14")
	now := metav1.Now()
	removed.SetDeletionTimestamp(&now)
	createLegacyEip(t, c, removed)
	fc.mockOvnClient.EXPECT().ListLogicalRouterPorts(gomock.Nil(), gomock.Any()).Return([]ovnnb.LogicalRouterPort{{
		Name: "egw-public", MAC: "00:00:00:00:00:12", Networks: []string{"192.0.2.68/24"},
		ExternalIDs: map[string]string{util.RouterPortKey: "public"},
	}, {
		Name: "egw-next", MAC: "00:00:00:00:00:15", Networks: []string{"192.0.2.78/24"},
		ExternalIDs: map[string]string{util.RouterPortKey: "public"},
	}}, nil)

	require.NoError(t, c.InitIPAM())

	requirePortAddress(t, c, "vpc1-public", "192.0.2.66")
	requirePortAddress(t, c, "vpc2-public", "192.0.2.67")
	requirePortAddress(t, c, "egw-public", "192.0.2.68")
	requirePortAddress(t, c, "egw-next", "192.0.2.78")
	require.Empty(t, c.ipam.GetPodAddress("not-a-port"))
	require.Empty(t, c.ipam.GetPodAddress("deleted-port"))
}

func TestSubnetUsageCountsRouterPorts(t *testing.T) {
	fc := newExternalPortController(t, &fabricv1.Vpc{
		ObjectMeta: metav1.ObjectMeta{Name: "vpc1"},
		Status:     fabricv1.VpcStatus{ExternalPorts: []fabricv1.VpcExternalPort{{Subnet: "public", IP: "192.0.2.66", MAC: externalPortMAC}}},
	})
	c := fc.fakeController
	subnet, err := c.subnetsLister.Get("public")
	require.NoError(t, err)

	using, err := c.calculateUsingIPs(subnet, nil, nil)
	require.NoError(t, err)
	require.Equal(t, "1", using.String())
}

// The sync ends with a write of the whole status, which must keep the port that the
// same sync connected.
func TestVpcSyncKeepsTheExternalPortItAdded(t *testing.T) {
	fc := newExternalPortController(t, &fabricv1.Vpc{
		ObjectMeta: metav1.ObjectMeta{Name: "vpc1"},
		Spec:       fabricv1.VpcSpec{EnableExternal: true, ExtraExternalSubnets: []string{"public"}},
	})
	c := fc.fakeController
	c.vpcKeyMutex = keymutex.NewHashed(1)
	c.vpcLastPoliciesMap = xsync.NewMap[string, string]()
	c.config.ExternalGatewaySwitch = "external"
	ovn := fc.mockOvnClient
	ovn.EXPECT().CreateLogicalRouter("vpc1").Return(nil)
	ovn.EXPECT().GetLogicalRouter("vpc1", false).Return(&ovnnb.LogicalRouter{Name: "vpc1"}, nil)
	ovn.EXPECT().UpdateLogicalRouter(gomock.Any(), gomock.Any()).Return(nil)
	ovn.EXPECT().ListLogicalRouterStaticRoutes("vpc1", nil, nil, "", gomock.Any()).Return(nil, nil)
	ovn.EXPECT().ListLogicalRouterPolicies("vpc1", -1, nil, true).Return(nil, nil)
	ovn.EXPECT().ListLogicalSwitch(gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
	ovn.EXPECT().LogicalRouterPortExists(gomock.Any()).Return(false, nil).AnyTimes()
	ovn.EXPECT().GetLogicalRouterPort("vpc1-public", true).Return(nil, nil).AnyTimes()
	ovn.EXPECT().CreateLogicalPatchPort("public", "vpc1", "public-vpc1", "vpc1-public", gomock.Any(), gomock.Any(), "chassis-gw").Return(nil)
	ovn.EXPECT().SetGatewayLogicalSwitchPortGarp(gomock.Any(), true).Return(nil).Times(2)
	ovn.EXPECT().ListLogicalRouterPorts(gomock.Any(), nil).Return(nil, nil)
	ovn.EXPECT().DeleteLogicalRouterPort("bfd@vpc1").Return(nil)
	ovn.EXPECT().DeleteHAChassisGroup("bfd@vpc1").Return(nil)

	require.NoError(t, c.handleAddOrUpdateVpc("vpc1"))

	ports := storedExternalPorts(t, c, "vpc1")
	require.Len(t, ports, 1)
	require.Equal(t, "public", ports[0].Subnet)
}

func TestRouterPortEngine(t *testing.T) {
	fc := newExternalPortController(t, &fabricv1.Vpc{
		ObjectMeta: metav1.ObjectMeta{Name: "vpc1"},
		Status:     fabricv1.VpcStatus{ExternalPorts: []fabricv1.VpcExternalPort{{Subnet: "public", IP: "192.0.2.66", MAC: externalPortMAC}}},
	})
	e := routerPortEngine{fc.fakeController}

	networks, mac, err := e.Allocate("egw-public", "public")
	require.NoError(t, err)
	again, againMAC, err := e.Allocate("egw-public", "public")
	require.NoError(t, err)
	require.Equal(t, networks, again)
	require.Equal(t, mac, againMAC)
	require.Regexp(t, `^192\.0\.2\.\d+/24$`, networks)

	e.Release("egw-public", "public")
	require.Empty(t, fc.fakeController.ipam.GetPodAddress("egw-public"))

	for router, want := range map[string]bool{"vpc1": true, "egw": false} {
		recorded, err := e.Recorded(router, "public")
		require.NoError(t, err)
		require.Equal(t, want, recorded, router)
	}
}

func TestReconcileRouterPortGateways(t *testing.T) {
	fc := newExternalPortController(t, &fabricv1.Vpc{ObjectMeta: metav1.ObjectMeta{Name: "vpc1"}})
	fc.mockOvnClient.EXPECT().ListLogicalRouterPorts(gomock.Nil(), gomock.Any()).
		Return([]ovnnb.LogicalRouterPort{{Name: "egw-public", ExternalIDs: map[string]string{util.RouterPortKey: "public"}}}, nil)
	fc.mockOvnClient.EXPECT().ListBFDs("egw-public", "").Return(nil, nil)
	fc.mockOvnClient.EXPECT().UpdateGatewayChassises("egw-public", []string{"chassis-gw"}).Return(nil)

	fc.fakeController.reconcileRouterPortGateways()
}

func TestAFailedConnectIsGivenBack(t *testing.T) {
	stored := []fabricv1.VpcExternalPort{{Subnet: "public", IP: "192.0.2.66", MAC: externalPortMAC}}
	for name, extra := range map[string][]string{"extra subnet": {"public"}, "default subnet": nil} {
		t.Run(name, func(t *testing.T) {
			vpc := &fabricv1.Vpc{
				ObjectMeta: metav1.ObjectMeta{Name: "vpc1"},
				Spec:       fabricv1.VpcSpec{ExtraExternalSubnets: extra},
				Status:     fabricv1.VpcStatus{ExternalPorts: stored},
			}
			defaultSubnet := "other"
			if extra == nil {
				defaultSubnet = "public"
			}

			connect, disconnect := planVpcExternalSubnetChanges(vpc, defaultSubnet, true, false)

			require.Empty(t, connect)
			require.Equal(t, []string{"public"}, disconnect)
			require.True(t, vpcHasExternal(vpc))
		})
	}
}

func TestDelVpcReleasesThePortOfAFailedConnect(t *testing.T) {
	vpc := &fabricv1.Vpc{
		ObjectMeta: metav1.ObjectMeta{Name: "vpc1"},
		Status:     fabricv1.VpcStatus{ExternalPorts: []fabricv1.VpcExternalPort{{Subnet: "public", IP: "192.0.2.66", MAC: externalPortMAC}}},
	}
	fc := newExternalPortController(t, vpc)
	c := fc.fakeController
	c.vpcKeyMutex = keymutex.NewHashed(1)
	c.vpcLastPoliciesMap = xsync.NewMap[string, string]()
	c.config.ExternalGatewaySwitch = "external"
	_, _, _, err := c.ipam.GetStaticAddress("vpc1-public", "vpc1-public", "192.0.2.66", nil, "public", true)
	require.NoError(t, err)
	ovn := fc.mockOvnClient
	ovn.EXPECT().RemoveLogicalPatchPort(gomock.Any(), gomock.Any()).Return(nil).Times(2)
	ovn.EXPECT().DeleteBFDByDstIP(gomock.Any(), "").Return(nil).Times(2)
	ovn.EXPECT().DeleteLogicalRouter(gomock.Any()).Return(nil)
	ovn.EXPECT().ListAddressSets(gomock.Any()).Return(nil, nil).AnyTimes()
	ovn.EXPECT().DeleteAddressSets(gomock.Any()).Return(nil).AnyTimes()

	require.NoError(t, c.handleDelVpc(vpc))

	require.Empty(t, c.ipam.GetPodAddress("vpc1-public"))
}

// The status update of a deleted Vpc finds no object, so the release queues the subnet itself.
func TestDelVpcExternalSubnetUpdatesTheSubnetOfADeletedVpc(t *testing.T) {
	fc := newExternalPortController(t, &fabricv1.Vpc{ObjectMeta: metav1.ObjectMeta{Name: "vpc1"}})
	c := fc.fakeController
	fc.mockOvnClient.EXPECT().RemoveLogicalPatchPort("public-gone", "gone-public").Return(nil)
	fc.mockOvnClient.EXPECT().DeleteBFDByDstIP("gone-public", "").Return(nil)

	require.NoError(t, c.handleDelVpcExternalSubnet("gone", "public"))

	require.Equal(t, 1, c.updateSubnetStatusQueue.Len())
}

// An address that cannot be claimed must not stop the sync, which moves the gateway.
func TestEnsureVpcExternalPortsGoesOnAfterAFailedClaim(t *testing.T) {
	vpc := &fabricv1.Vpc{
		ObjectMeta: metav1.ObjectMeta{Name: "vpc1"},
		Spec:       fabricv1.VpcSpec{EnableExternal: true, ExtraExternalSubnets: []string{"public"}},
	}
	fc := newExternalPortController(t, vpc)
	c := fc.fakeController
	fc.mockOvnClient.EXPECT().GetLogicalRouterPort("vpc1-public", true).
		Return(&ovnnb.LogicalRouterPort{Name: "vpc1-public", MAC: externalPortMAC, Networks: []string{"198.51.100.5/24"}}, nil)

	require.NoError(t, c.ensureVpcExternalPorts(vpc))

	require.Empty(t, storedExternalPorts(t, c, "vpc1"))
}

func TestNatGatewayPort(t *testing.T) {
	routedVpc := func(name string, routing *fabricv1.VpcDynamicRouting) *fabricv1.Vpc {
		return &fabricv1.Vpc{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: fabricv1.VpcSpec{
				ExtraExternalSubnets: []string{"transit", "services"},
				DynamicRouting:       routing,
			},
		}
	}

	t.Run("routed vpc names the lrp of the external subnet", func(t *testing.T) {
		vpc := routedVpc("vpc-a", &fabricv1.VpcDynamicRouting{Enabled: true, ExternalSubnet: "transit"})
		fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Vpcs: []*fabricv1.Vpc{vpc}})
		require.NoError(t, err)
		fc.mockOvnClient.EXPECT().GetLogicalRouterPort("vpc-a-transit", false).Return(&ovnnb.LogicalRouterPort{UUID: "lrp-uuid"}, nil)

		gatewayPort, err := fc.fakeController.natGatewayPort("vpc-a", "transit")
		require.NoError(t, err)
		require.Equal(t, "lrp-uuid", gatewayPort)
	})

	t.Run("nat on an external subnet with its own lrp names that lrp", func(t *testing.T) {
		vpc := routedVpc("vpc-f", &fabricv1.VpcDynamicRouting{Enabled: true, ExternalSubnet: "transit"})
		fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Vpcs: []*fabricv1.Vpc{vpc}})
		require.NoError(t, err)
		fc.mockOvnClient.EXPECT().GetLogicalRouterPort("vpc-f-services", true).Return(&ovnnb.LogicalRouterPort{UUID: "services-lrp-uuid"}, nil)

		gatewayPort, err := fc.fakeController.natGatewayPort("vpc-f", "services")
		require.NoError(t, err)
		require.Equal(t, "services-lrp-uuid", gatewayPort)
	})

	t.Run("nat on a pool subnet without an lrp falls back to the bgp next hop", func(t *testing.T) {
		vpc := routedVpc("vpc-g", &fabricv1.VpcDynamicRouting{Enabled: true, ExternalSubnet: "transit"})
		fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Vpcs: []*fabricv1.Vpc{vpc}})
		require.NoError(t, err)
		fc.mockOvnClient.EXPECT().GetLogicalRouterPort("vpc-g-public-pool", true).Return(nil, nil)
		fc.mockOvnClient.EXPECT().GetLogicalRouterPort("vpc-g-transit", false).Return(&ovnnb.LogicalRouterPort{UUID: "lrp-uuid"}, nil)

		gatewayPort, err := fc.fakeController.natGatewayPort("vpc-g", "public-pool")
		require.NoError(t, err)
		require.Equal(t, "lrp-uuid", gatewayPort)
	})

	t.Run("attached external subnet waits for its own lrp before selecting a gateway", func(t *testing.T) {
		vpc := routedVpc("vpc-pending", &fabricv1.VpcDynamicRouting{Enabled: true, ExternalSubnet: "transit"})
		fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Vpcs: []*fabricv1.Vpc{vpc}})
		require.NoError(t, err)
		fc.mockOvnClient.EXPECT().GetLogicalRouterPort("vpc-pending-services", true).Return(nil, nil)
		gatewayPort, err := fc.fakeController.natGatewayPort(vpc.Name, "services")
		require.ErrorContains(t, err, "not ready")
		require.Empty(t, gatewayPort)

		// A retry uses the newly created services LRP, never the transit LRP.
		fc.mockOvnClient.EXPECT().GetLogicalRouterPort("vpc-pending-services", true).Return(
			&ovnnb.LogicalRouterPort{UUID: "services-lrp-uuid"}, nil,
		)
		gatewayPort, err = fc.fakeController.natGatewayPort(vpc.Name, "services")
		require.NoError(t, err)
		require.Equal(t, "services-lrp-uuid", gatewayPort)
	})

	t.Run("routed vpc without the lrp is retried", func(t *testing.T) {
		vpc := routedVpc("vpc-b", &fabricv1.VpcDynamicRouting{Enabled: true, ExternalSubnet: "transit"})
		fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Vpcs: []*fabricv1.Vpc{vpc}})
		require.NoError(t, err)
		fc.mockOvnClient.EXPECT().GetLogicalRouterPort("vpc-b-transit", false).Return(nil, errors.New("not found"))

		_, err = fc.fakeController.natGatewayPort("vpc-b", "")
		require.Error(t, err)
	})

	t.Run("routed vpc without a named external subnet leaves the choice to northd", func(t *testing.T) {
		vpc := routedVpc("vpc-c", &fabricv1.VpcDynamicRouting{Enabled: true})
		fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Vpcs: []*fabricv1.Vpc{vpc}})
		require.NoError(t, err)

		gatewayPort, err := fc.fakeController.natGatewayPort("vpc-c", "services")
		require.NoError(t, err)
		require.Empty(t, gatewayPort)
	})

	t.Run("vpc without dynamic routing leaves the choice to northd", func(t *testing.T) {
		vpc := routedVpc("vpc-d", nil)
		fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Vpcs: []*fabricv1.Vpc{vpc}})
		require.NoError(t, err)

		gatewayPort, err := fc.fakeController.natGatewayPort("vpc-d", "services")
		require.NoError(t, err)
		require.Empty(t, gatewayPort)
	})

	t.Run("missing vpc is an error", func(t *testing.T) {
		fc := newFakeController(t)
		_, err := fc.fakeController.natGatewayPort("vpc-e", "")
		require.Error(t, err)
	})
}
