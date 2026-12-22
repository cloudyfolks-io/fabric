package controller

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

func newNatOwnershipController(t *testing.T, opts *FakeControllerOptions) *fakeController {
	t.Helper()
	fc, err := newFakeControllerWithOptions(t, opts)
	require.NoError(t, err)
	c := fc.fakeController
	c.updateOvnEipQueue = newTypedRateLimitingQueue[string]("UpdateOvnEip", nil)
	c.resetOvnEipQueue = newTypedRateLimitingQueue[string]("ResetOvnEip", nil)
	t.Cleanup(c.updateOvnEipQueue.ShutDown)
	t.Cleanup(c.resetOvnEipQueue.ShutDown)
	return fc
}

func TestHandleAddOvnEip_AddsFinalizer(t *testing.T) {
	existing := &fabricv1.OvnEip{
		ObjectMeta: metav1.ObjectMeta{Name: "eip-existing"},
		Spec:       fabricv1.OvnEipSpec{ExternalSubnet: "public", V4Ip: "192.0.2.10"},
		Status:     fabricv1.OvnEipStatus{V4Ip: "192.0.2.10", MacAddress: "00:00:00:00:00:10", Ready: true},
	}
	fixed := &fabricv1.OvnEip{
		ObjectMeta: metav1.ObjectMeta{Name: "eip-fixed"},
		Spec:       fabricv1.OvnEipSpec{ExternalSubnet: "public", V4Ip: "192.0.2.11"},
	}
	fc := newNatOwnershipController(t, &FakeControllerOptions{
		Subnets: []*fabricv1.Subnet{{ObjectMeta: metav1.ObjectMeta{Name: "public"}, Spec: fabricv1.SubnetSpec{CIDRBlock: "192.0.2.0/24"}}},
		OvnEips: []*fabricv1.OvnEip{existing, fixed},
	})
	c := fc.fakeController
	require.NoError(t, c.ipam.AddOrUpdateSubnet("public", "192.0.2.0/24", "192.0.2.1", nil))

	for _, name := range []string{"eip-existing", "eip-fixed"} {
		require.NoError(t, c.handleAddOvnEip(name))
		got, err := c.config.FabricClient.FabricV1().OvnEips().Get(t.Context(), name, metav1.GetOptions{})
		require.NoError(t, err)
		require.Contains(t, got.Finalizers, util.FabricControllerFinalizer, name)
	}
}

func TestOvnEipInUseByRuleWithoutLabels(t *testing.T) {
	now := metav1.Now()
	eip := &fabricv1.OvnEip{
		ObjectMeta: metav1.ObjectMeta{Name: "eip", DeletionTimestamp: &now, Finalizers: []string{util.FabricControllerFinalizer}},
		Spec:       fabricv1.OvnEipSpec{ExternalSubnet: "public", V4Ip: "192.0.2.10"},
	}
	for kind, opts := range map[string]*FakeControllerOptions{
		"fip":  {OvnFipRules: []*fabricv1.OvnFip{{ObjectMeta: metav1.ObjectMeta{Name: "r"}, Spec: fabricv1.OvnFipSpec{OvnEip: "eip"}}}},
		"snat": {OvnSnatRules: []*fabricv1.OvnSnatRule{{ObjectMeta: metav1.ObjectMeta{Name: "r"}, Spec: fabricv1.OvnSnatRuleSpec{OvnEip: "eip"}}}},
		"dnat": {OvnDnatRules: []*fabricv1.OvnDnatRule{{ObjectMeta: metav1.ObjectMeta{Name: "r"}, Spec: fabricv1.OvnDnatRuleSpec{OvnEip: "eip"}}}},
	} {
		t.Run(kind, func(t *testing.T) {
			opts.OvnEips = []*fabricv1.OvnEip{eip}
			fc := newNatOwnershipController(t, opts)
			require.ErrorContains(t, fc.fakeController.handleUpdateOvnEip("eip"), "still being used")
		})
	}
}

func TestHandleDelOvnEip_KeepsAddressWhileRuleRecordsIt(t *testing.T) {
	eip := &fabricv1.OvnEip{
		ObjectMeta: metav1.ObjectMeta{Name: "eip"},
		Spec:       fabricv1.OvnEipSpec{ExternalSubnet: "public", V4Ip: "192.0.2.10"},
	}
	fc := newNatOwnershipController(t, &FakeControllerOptions{OvnFipRules: []*fabricv1.OvnFip{{
		ObjectMeta: metav1.ObjectMeta{Name: "r", Labels: map[string]string{util.EipV4IpLabel: "192.0.2.10"}},
	}}})
	require.ErrorContains(t, fc.fakeController.handleDelOvnEip(eip), "still being used")
}

func TestHandleDelOvnEip_LeavesARecreatedEipAlone(t *testing.T) {
	recreated := &fabricv1.OvnEip{
		ObjectMeta: metav1.ObjectMeta{Name: "eip", UID: "new"},
		Spec:       fabricv1.OvnEipSpec{ExternalSubnet: "public", V4Ip: "192.0.2.10"},
	}
	fc := newNatOwnershipController(t, &FakeControllerOptions{OvnEips: []*fabricv1.OvnEip{recreated}})
	c := fc.fakeController
	require.NoError(t, c.ipam.AddOrUpdateSubnet("public", "192.0.2.0/24", "192.0.2.1", nil))
	_, _, _, err := c.ipam.GetStaticAddress("eip", "eip", "192.0.2.10", nil, "public", true)
	require.NoError(t, err)

	old := recreated.DeepCopy()
	old.UID = "old"
	require.NoError(t, c.handleDelOvnEip(old))
	require.Len(t, c.ipam.GetPodAddress("eip"), 1)

	require.NoError(t, c.config.FabricClient.FabricV1().OvnEips().Delete(t.Context(), "eip", metav1.DeleteOptions{}))
	require.NoError(t, c.handleDelOvnEip(recreated))
	require.Empty(t, c.ipam.GetPodAddress("eip"))
}

func dualStackEip() *fabricv1.OvnEip {
	return &fabricv1.OvnEip{
		ObjectMeta: metav1.ObjectMeta{Name: "eip"},
		Spec:       fabricv1.OvnEipSpec{ExternalSubnet: "public"},
		Status:     fabricv1.OvnEipStatus{V4Ip: "192.0.2.10", V6Ip: "fd00::10"},
	}
}

func TestHandleAddOvnFip_RecordsRulesBeforeCreatingThem(t *testing.T) {
	fc := newNatOwnershipController(t, &FakeControllerOptions{
		Vpcs:        []*fabricv1.Vpc{{ObjectMeta: metav1.ObjectMeta{Name: "vpc"}}},
		OvnEips:     []*fabricv1.OvnEip{dualStackEip()},
		OvnFipRules: []*fabricv1.OvnFip{{ObjectMeta: metav1.ObjectMeta{Name: "fip"}, Spec: fabricv1.OvnFipSpec{OvnEip: "eip", Vpc: "vpc", V4Ip: "10.0.0.2", V6Ip: "fc00::2"}}},
	})
	fc.mockOvnClient.EXPECT().AddNat("vpc", ovnnb.NATTypeDNATAndSNAT, "192.0.2.10", "10.0.0.2", gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
	fc.mockOvnClient.EXPECT().AddNat("vpc", ovnnb.NATTypeDNATAndSNAT, "fd00::10", "fc00::2", gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(errors.New("boom"))

	require.Error(t, fc.fakeController.handleAddOvnFip("fip"))

	got, err := fc.fakeController.config.FabricClient.FabricV1().OvnFips().Get(t.Context(), "fip", metav1.GetOptions{})
	require.NoError(t, err)
	require.Contains(t, got.Finalizers, util.FabricControllerFinalizer)
	require.False(t, got.Status.Ready)
	require.Equal(t, []string{"vpc", "192.0.2.10", "10.0.0.2", "fd00::10", "fc00::2"},
		[]string{got.Status.Vpc, got.Status.V4Eip, got.Status.V4Ip, got.Status.V6Eip, got.Status.V6Ip})
}

func TestHandleAddOvnSnatRule_RecordsRuleBeforeCreatingIt(t *testing.T) {
	fc := newNatOwnershipController(t, &FakeControllerOptions{
		OvnEips:      []*fabricv1.OvnEip{dualStackEip()},
		OvnSnatRules: []*fabricv1.OvnSnatRule{{ObjectMeta: metav1.ObjectMeta{Name: "snat"}, Spec: fabricv1.OvnSnatRuleSpec{OvnEip: "eip", Vpc: "vpc", V4IpCidr: "10.0.0.0/24"}}},
		Vpcs:         []*fabricv1.Vpc{{ObjectMeta: metav1.ObjectMeta{Name: "vpc"}}},
	})
	fc.mockOvnClient.EXPECT().AddNat("vpc", ovnnb.NATTypeSNAT, "192.0.2.10", "10.0.0.0/24", "", "", "", nil).Return(errors.New("boom"))

	require.Error(t, fc.fakeController.handleAddOvnSnatRule("snat"))

	got, err := fc.fakeController.config.FabricClient.FabricV1().OvnSnatRules().Get(t.Context(), "snat", metav1.GetOptions{})
	require.NoError(t, err)
	require.Contains(t, got.Finalizers, util.FabricControllerFinalizer)
	require.Equal(t, "10.0.0.0/24", got.Status.V4IpCidr)
	require.Equal(t, "192.0.2.10", got.Status.V4Eip)
}

func TestOvnDnatRule_PartialFailureIsRecordedAndDeletable(t *testing.T) {
	dnat := &fabricv1.OvnDnatRule{
		ObjectMeta: metav1.ObjectMeta{Name: "dnat"},
		Spec:       fabricv1.OvnDnatRuleSpec{OvnEip: "eip", Vpc: "vpc", V4Ip: "10.0.0.2", Protocol: "tcp", ExternalPort: "22", InternalPort: "22"},
	}
	fc := newNatOwnershipController(t, &FakeControllerOptions{
		Vpcs:         []*fabricv1.Vpc{{ObjectMeta: metav1.ObjectMeta{Name: "vpc"}}},
		OvnEips:      []*fabricv1.OvnEip{dualStackEip()},
		OvnDnatRules: []*fabricv1.OvnDnatRule{dnat},
	})
	fc.mockOvnClient.EXPECT().CreateLoadBalancer("dnat", "tcp").Return(errors.New("boom"))

	require.Error(t, fc.fakeController.handleAddOvnDnatRule("dnat"))

	got, err := fc.fakeController.config.FabricClient.FabricV1().OvnDnatRules().Get(t.Context(), "dnat", metav1.GetOptions{})
	require.NoError(t, err)
	require.Contains(t, got.Finalizers, util.FabricControllerFinalizer)
	require.Equal(t, "vpc", got.Status.Vpc)
	require.Equal(t, "22", got.Status.ExternalPort)

	// the load balancer was never created: deleting the rule must not get stuck on it
	now := metav1.Now()
	got.DeletionTimestamp = &now
	deleting := newNatOwnershipController(t, &FakeControllerOptions{OvnDnatRules: []*fabricv1.OvnDnatRule{got}})
	deleting.mockOvnClient.EXPECT().LoadBalancerExists("dnat").Return(false, nil)
	require.NoError(t, deleting.fakeController.handleUpdateOvnDnatRule("dnat"))
}

func TestOvnDnatRule_DeleteRemovesTheVipWhenTheRouterIsGone(t *testing.T) {
	now := metav1.Now()
	fc := newNatOwnershipController(t, &FakeControllerOptions{OvnDnatRules: []*fabricv1.OvnDnatRule{{
		ObjectMeta: metav1.ObjectMeta{Name: "dnat", DeletionTimestamp: &now, Finalizers: []string{util.FabricControllerFinalizer}},
		Status:     fabricv1.OvnDnatRuleStatus{Vpc: "vpc", V4Eip: "192.0.2.10", ExternalPort: "22"},
	}}})
	fc.mockOvnClient.EXPECT().LoadBalancerExists("dnat").Return(true, nil)
	fc.mockOvnClient.EXPECT().LogicalRouterExists("vpc").Return(false, nil)
	fc.mockOvnClient.EXPECT().LoadBalancerDeleteVip("dnat", "192.0.2.10:22", true).Return(nil)
	fc.mockOvnClient.EXPECT().DeleteLoadBalancers(gomock.Any()).Return(nil)

	require.NoError(t, fc.fakeController.handleUpdateOvnDnatRule("dnat"))
}

func TestHandleAddOvnFip_BackfillsV6Status(t *testing.T) {
	fc := newNatOwnershipController(t, &FakeControllerOptions{
		Vpcs:    []*fabricv1.Vpc{{ObjectMeta: metav1.ObjectMeta{Name: "vpc"}}},
		OvnEips: []*fabricv1.OvnEip{dualStackEip()},
		IPs:     []*fabricv1.IP{{ObjectMeta: metav1.ObjectMeta{Name: "vm.web"}, Spec: fabricv1.IPSpec{V4IPAddress: "10.0.0.2", V6IPAddress: "fc00::2"}}},
		OvnFipRules: []*fabricv1.OvnFip{{
			ObjectMeta: metav1.ObjectMeta{Name: "fip"},
			Spec:       fabricv1.OvnFipSpec{OvnEip: "eip", IPName: "vm.web"},
			Status:     fabricv1.OvnFipStatus{Ready: true, Vpc: "vpc", V4Eip: "192.0.2.10", V4Ip: "10.0.0.2"},
		}},
	})
	fc.mockOvnClient.EXPECT().EnsureNatGatewayPort("vpc", ovnnb.NATTypeDNATAndSNAT, gomock.Any(), gomock.Any(), "").Return(nil).AnyTimes()

	require.NoError(t, fc.fakeController.handleAddOvnFip("fip"))

	got, err := fc.fakeController.config.FabricClient.FabricV1().OvnFips().Get(t.Context(), "fip", metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, "fd00::10", got.Status.V6Eip)
	require.Equal(t, "fc00::2", got.Status.V6Ip)
	require.Equal(t, "10.0.0.2", got.Status.V4Ip)
}
