package controller

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/tools/cache"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/internal"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

const claimSubnet = "tenant-subnet"

func vipObjects(t *testing.T, vips ...*fabricv1.Vip) *dynamicfake.FakeDynamicClient {
	t.Helper()
	objects := make([]runtime.Object, 0, len(vips))
	for _, vip := range vips {
		content, err := runtime.DefaultUnstructuredConverter.ToUnstructured(vip)
		require.NoError(t, err)
		u := &unstructured.Unstructured{Object: content}
		u.SetAPIVersion(fabricv1.SchemeGroupVersion.String())
		u.SetKind(util.KindVip)
		objects = append(objects, u)
	}
	return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{vipResource: "VipList", ovnEipResource: "OvnEipList"}, objects...)
}

func claimFixture(t *testing.T, subnet *fabricv1.Subnet, vips ...*fabricv1.Vip) *fakeController {
	t.Helper()
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Subnets: []*fabricv1.Subnet{subnet}})
	require.NoError(t, err)
	c := fc.fakeController
	fc.mockOvnClient.EXPECT().ListLogicalRouterPorts(gomock.Nil(), gomock.Any()).Return(nil, nil).AnyTimes() // InitIPAM reads the router ports
	c.config.DynamicClient = vipObjects(t, vips...)
	for _, vip := range vips {
		_, err := c.config.FabricClient.FabricV1().Vips().Create(context.Background(), vip.DeepCopy(), metav1.CreateOptions{})
		require.NoError(t, err)
	}
	require.Eventually(t, func() bool {
		cached, err := c.virtualIpsLister.List(labels.Everything())
		return err == nil && len(cached) == len(vips)
	}, 5*time.Second, 10*time.Millisecond)
	require.NoError(t, c.ipam.AddOrUpdateSubnet(subnet.Name, subnet.Spec.CIDRBlock, subnet.Spec.Gateway, subnet.Spec.ExcludeIps))
	return fc
}

func tenantSubnet(annotations map[string]string) *fabricv1.Subnet {
	return &fabricv1.Subnet{
		ObjectMeta: metav1.ObjectMeta{Name: claimSubnet, Annotations: annotations},
		Spec:       fabricv1.SubnetSpec{Provider: util.OvnProvider, CIDRBlock: "10.0.0.0/24", Gateway: "10.0.0.1", ExcludeIps: []string{"10.0.0.1"}, Protocol: fabricv1.ProtocolIPv4},
	}
}

func probeVip(name, v4ip string) *fabricv1.Vip {
	return &fabricv1.Vip{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       fabricv1.VipSpec{Subnet: claimSubnet},
		Status:     fabricv1.VipStatus{V4ip: v4ip, Mac: "02:00:00:00:00:10"},
	}
}

func recordedSource(t *testing.T, c *Controller) string {
	t.Helper()
	subnet, err := c.config.FabricClient.FabricV1().Subnets().Get(context.Background(), claimSubnet, metav1.GetOptions{})
	require.NoError(t, err)
	return subnet.Annotations[util.HealthCheckSourceAnnotation]
}

func heldAddresses(c *Controller, key string) []string {
	var ips []string
	for _, address := range c.ipam.GetPodAddress(key) {
		ips = append(ips, address.IP)
	}
	return ips
}

func TestHealthCheckSourceIsOneClaimOfTheSubnet(t *testing.T) {
	c := claimFixture(t, tenantSubnet(nil)).fakeController

	first, err := c.getHealthCheckVip(claimSubnet, "192.0.2.10")
	require.NoError(t, err)
	require.NotEmpty(t, first)
	require.Equal(t, first, recordedSource(t, c))
	require.Equal(t, []string{first}, heldAddresses(c, "Subnet//"+claimSubnet))

	second, err := c.getHealthCheckVip(claimSubnet, "198.51.100.10")
	require.NoError(t, err)
	require.Equal(t, first, second)

	vips, err := c.config.FabricClient.FabricV1().Vips().List(context.Background(), metav1.ListOptions{})
	require.NoError(t, err)
	require.Empty(t, vips.Items)
}

func TestHealthCheckSourceKeepsTheAddressOfTheVipOfTheSubnet(t *testing.T) {
	vip := probeVip(claimSubnet, "10.0.0.77")
	c := claimFixture(t, tenantSubnet(nil), vip).fakeController
	require.NoError(t, c.InitIPAM())
	require.Equal(t, []string{"10.0.0.77"}, heldAddresses(c, claimSubnet))

	source, err := c.getHealthCheckVip(claimSubnet, "192.0.2.10")
	require.NoError(t, err)
	require.Equal(t, "10.0.0.77", source)
	require.Equal(t, "10.0.0.77", recordedSource(t, c))
	require.Equal(t, []string{"10.0.0.77"}, heldAddresses(c, "Subnet//"+claimSubnet))
	require.Empty(t, heldAddresses(c, claimSubnet))
}

func TestHealthCheckSourceFollowsTheFrontendFamily(t *testing.T) {
	subnet := tenantSubnet(map[string]string{util.HealthCheckSourceAnnotation: "10.0.0.9,fd00::9"})
	subnet.Spec = fabricv1.SubnetSpec{Provider: util.OvnProvider, CIDRBlock: "10.0.0.0/24,fd00::/120", Gateway: "10.0.0.1,fd00::1", Protocol: fabricv1.ProtocolDual}
	c := claimFixture(t, subnet).fakeController

	v4, err := c.getHealthCheckVip(claimSubnet, "192.0.2.10")
	require.NoError(t, err)
	require.Equal(t, "10.0.0.9", v4)
	v6, err := c.getHealthCheckVip(claimSubnet, "2001:db8::10")
	require.NoError(t, err)
	require.Equal(t, "fd00::9", v6)
}

func TestADeletingSubnetGetsNoHealthCheckSource(t *testing.T) {
	subnet := tenantSubnet(nil)
	subnet.DeletionTimestamp = new(metav1.Now())
	subnet.Finalizers = []string{util.FabricControllerFinalizer}
	c := claimFixture(t, subnet).fakeController

	_, err := c.getHealthCheckVip(claimSubnet, "192.0.2.10")
	require.Error(t, err)
	require.Empty(t, recordedSource(t, c))
}

func TestInitIPAMRestoresTheHealthCheckSource(t *testing.T) {
	c := claimFixture(t, tenantSubnet(map[string]string{util.HealthCheckSourceAnnotation: "10.0.0.9"})).fakeController
	require.NoError(t, c.InitIPAM())
	require.Equal(t, []string{"10.0.0.9"}, heldAddresses(c, "Subnet//"+claimSubnet))
}

func TestSubnetStatusCountsTheHealthCheckSource(t *testing.T) {
	c := claimFixture(t, tenantSubnet(map[string]string{util.HealthCheckSourceAnnotation: "10.0.0.9"}), probeVip("other", "10.0.0.20")).fakeController
	users, err := c.subnetUsersBesidesGatewayPorts(tenantSubnet(map[string]string{util.HealthCheckSourceAnnotation: "10.0.0.9"}))
	require.NoError(t, err)
	require.True(t, users.EqualInt64(1))
}

func deletingSubnet(annotations map[string]string) *fabricv1.Subnet {
	subnet := tenantSubnet(annotations)
	subnet.DeletionTimestamp = new(metav1.Now())
	subnet.Finalizers = []string{util.FabricControllerFinalizer}
	return subnet
}

func TestADeletingSubnetWaitsForTheVipsThatHoldAnAddress(t *testing.T) {
	vip := probeVip("db-vip", "10.0.0.50")
	c := claimFixture(t, deletingSubnet(nil), vip).fakeController
	require.NoError(t, c.InitIPAM())

	subnet, err := c.calcSubnetStatusIP(deletingSubnet(nil))
	require.NoError(t, err)
	require.True(t, subnet.Status.V4UsingIPs.EqualInt64(1))
	require.False(t, readyToRemoveFinalizer(subnet))
	require.NoError(t, c.releaseDeletingSubnetAddresses(subnet))
	require.Equal(t, []string{"10.0.0.50"}, heldAddresses(c, "db-vip"))

	for c.updateSubnetStatusQueue.Len() > 0 {
		item, _ := c.updateSubnetStatusQueue.Get()
		c.updateSubnetStatusQueue.Done(item)
	}
	c.releaseDeletedVip(cache.DeletedFinalStateUnknown{Obj: vip})
	require.Empty(t, heldAddresses(c, "db-vip"))
	require.Equal(t, 1, c.updateSubnetStatusQueue.Len())
	users, err := c.subnetUsersBesidesGatewayPorts(deletingSubnet(nil))
	require.NoError(t, err)
	require.True(t, users.EqualInt64(0))
}

func TestDeletingSubnetReleasesTheVipNamedLikeIt(t *testing.T) {
	fc := claimFixture(t, deletingSubnet(nil), probeVip(claimSubnet, "10.0.0.77"))
	c := fc.fakeController
	require.NoError(t, c.InitIPAM())
	fc.mockOvnClient.EXPECT().ListLoadBalancerHealthChecks(gomock.Any()).Return(nil, nil)

	require.NoError(t, c.releaseDeletingSubnetAddresses(deletingSubnet(nil)))
	require.Empty(t, heldAddresses(c, claimSubnet))
}

func TestDeletingSubnetReleasesItsHealthCheckSource(t *testing.T) {
	deleting := func() *fabricv1.Subnet {
		subnet := tenantSubnet(map[string]string{util.HealthCheckSourceAnnotation: "10.0.0.9"})
		subnet.DeletionTimestamp = new(metav1.Now())
		subnet.Finalizers = []string{util.FabricControllerFinalizer}
		subnet.Status.V4UsingIPs = internal.NewBigInt(1)
		return subnet
	}

	t.Run("nothing else uses the subnet", func(t *testing.T) {
		fc := claimFixture(t, deleting())
		c := fc.fakeController
		c.restoreHealthCheckSource(deleting())
		fc.mockOvnClient.EXPECT().ListLoadBalancerHealthChecks(gomock.Any()).Return(nil, nil)

		require.NoError(t, c.releaseDeletingSubnetAddresses(deleting()))
		require.Empty(t, recordedSource(t, c))
		require.Empty(t, heldAddresses(c, "Subnet//"+claimSubnet))
	})

	t.Run("a health check still refers to the subnet", func(t *testing.T) {
		fc := claimFixture(t, deleting())
		c := fc.fakeController
		fc.mockOvnClient.EXPECT().ListLoadBalancerHealthChecks(gomock.Any()).
			DoAndReturn(func(filter func(*ovnnb.LoadBalancerHealthCheck) bool) ([]ovnnb.LoadBalancerHealthCheck, error) {
				check := ovnnb.LoadBalancerHealthCheck{ExternalIDs: map[string]string{util.SwitchLBRuleSubnet: claimSubnet}}
				require.True(t, filter(&check))
				return []ovnnb.LoadBalancerHealthCheck{check}, nil
			})

		require.NoError(t, c.releaseDeletingSubnetAddresses(deleting()))
		require.Equal(t, "10.0.0.9", recordedSource(t, c))
	})
}

func TestAPodTakesTheAddressOfItsVip(t *testing.T) {
	vip := probeVip("static", "10.0.0.30")
	c := claimFixture(t, tenantSubnet(nil), vip).fakeController
	require.NoError(t, c.InitIPAM())
	net := &fabricNet{Type: providerTypeOriginal, ProviderName: util.OvnProvider, Subnet: tenantSubnet(nil)}
	pod := func(name string) *corev1.Pod {
		return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: name, Annotations: map[string]string{util.VipAnnotation: "static"}}}
	}

	v4, _, mac, _, err := c.acquireAddress(pod("first"), net)
	require.NoError(t, err)
	require.Equal(t, "10.0.0.30", v4)
	require.Equal(t, "02:00:00:00:00:10", mac)
	require.Equal(t, []string{"10.0.0.30"}, heldAddresses(c, "default/first"))

	_, _, _, _, err = c.acquireAddress(pod("second"), net)
	require.ErrorContains(t, err, "static")
	require.Equal(t, []string{"10.0.0.30"}, heldAddresses(c, "default/first"))

	missing := pod("third")
	missing.Annotations[util.VipAnnotation] = "missing"
	_, _, _, _, err = c.acquireAddress(missing, net)
	require.ErrorContains(t, err, "missing")

	c.ipam.ReleaseAddressByPod("default/first", claimSubnet)
	require.NoError(t, c.holdVipByName("static"))
	require.Equal(t, []string{"10.0.0.30"}, heldAddresses(c, "static"))
}

func TestAllowedAddressPairsByVipNameAreGone(t *testing.T) {
	c := claimFixture(t, tenantSubnet(nil), probeVip("ha", "10.0.0.40")).fakeController
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "app", Annotations: map[string]string{
		util.AAPsAnnotation: "ha",
		fmt.Sprintf(util.PortVipAnnotationTemplate, util.OvnProvider): "10.0.0.50",
	}}}
	net := &fabricNet{Type: providerTypeOriginal, ProviderName: util.OvnProvider, Subnet: tenantSubnet(nil)}

	require.Equal(t, map[string]string{claimSubnet + "." + util.OvnProvider: "10.0.0.50"}, c.getVirtualIPs(pod, []*fabricNet{net}))
}

func TestGCKeepsThePortsOfTypedVips(t *testing.T) {
	vip := probeVip("host-vm", "10.0.0.60")
	vip.Spec.Type, vip.Spec.Namespace = util.KubeHostVMVip, "default"
	fc := claimFixture(t, tenantSubnet(nil), vip)
	mock := fc.mockOvnClient.EXPECT()
	mock.ListNormalLogicalSwitchPorts(false, nil).Return([]ovnnb.LogicalSwitchPort{{Name: "host-vm.default"}, {Name: "stray"}}, nil).Times(2)
	mock.DeleteLogicalSwitchPort("stray").Return(nil)

	lastNoPodLSP.Clear()
	require.NoError(t, fc.fakeController.markAndCleanLSP())
	require.NoError(t, fc.fakeController.markAndCleanLSP())
}
