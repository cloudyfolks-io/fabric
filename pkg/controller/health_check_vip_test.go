package controller

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/cache"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	fabriclister "github.com/cloudyfolks-io/fabric/pkg/client/listers/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

func TestHealthCheckVIPSurvivesOnlyWhileUsed(t *testing.T) {
	const subnet = "tenant-subnet"
	ctx := context.Background()
	switchService := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "slr-app", UID: "switch-service-uid"},
	}
	routerService := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "rlr-app", UID: "router-service-uid"},
	}
	fixture, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Services: []*corev1.Service{switchService, routerService}})
	require.NoError(t, err)
	controller := fixture.fakeController
	vips := controller.config.FabricClient.FabricV1().Vips()
	services := controller.config.KubeClient.CoreV1().Services("default")

	_, err = controller.getHealthCheckVip(subnet, "192.0.2.10", switchService)
	require.ErrorContains(t, err, "is not ready")
	vip, err := vips.Get(ctx, subnet, metav1.GetOptions{})
	require.NoError(t, err)
	require.JSONEq(t, `{"default/slr-app":"switch-service-uid"}`, vip.Annotations[probeVIPUsersAnnotation])
	vip.Status.V4ip, vip.Status.Mac = "10.0.0.10", "02:00:00:00:00:10"
	_, err = vips.Update(ctx, vip, metav1.UpdateOptions{})
	require.NoError(t, err)
	checkIP, err := controller.getHealthCheckVip(subnet, "198.51.100.10", routerService)
	require.NoError(t, err)
	require.Equal(t, "10.0.0.10", checkIP)

	require.NoError(t, services.Delete(ctx, switchService.Name, metav1.DeleteOptions{}))
	require.NoError(t, controller.gcProbeVIP(subnet))
	vip, err = vips.Get(ctx, subnet, metav1.GetOptions{})
	require.NoError(t, err)
	require.JSONEq(t, `{"default/rlr-app":"router-service-uid"}`, vip.Annotations[probeVIPUsersAnnotation])

	require.NoError(t, services.Delete(ctx, routerService.Name, metav1.DeleteOptions{}))
	replacement := routerService.DeepCopy()
	replacement.UID = "replacement-uid"
	_, err = services.Create(ctx, replacement, metav1.CreateOptions{})
	require.NoError(t, err)

	fixture.mockOvnClient.EXPECT().ListLoadBalancerHealthChecks(gomock.Any()).DoAndReturn(
		func(matches func(*ovnnb.LoadBalancerHealthCheck) bool) ([]ovnnb.LoadBalancerHealthCheck, error) {
			remaining := ovnnb.LoadBalancerHealthCheck{ExternalIDs: map[string]string{util.SwitchLBRuleSubnet: subnet}}
			require.True(t, matches(&remaining))
			require.False(t, matches(&ovnnb.LoadBalancerHealthCheck{}))
			return []ovnnb.LoadBalancerHealthCheck{remaining}, nil
		})
	require.NoError(t, controller.gcProbeVIP(subnet))
	_, err = vips.Get(ctx, subnet, metav1.GetOptions{})
	require.NoError(t, err)

	fixture.mockOvnClient.EXPECT().ListLoadBalancerHealthChecks(gomock.Any()).Return(nil, nil)
	require.NoError(t, controller.gcProbeVIP(subnet))
	_, err = vips.Get(ctx, subnet, metav1.GetOptions{})
	require.True(t, k8serrors.IsNotFound(err), "probe VIP remained after losing all Services and OVN rows")

	_, err = controller.getHealthCheckVip(subnet, "198.51.100.10", replacement)
	require.ErrorContains(t, err, "is not ready")
	vip, err = vips.Get(ctx, subnet, metav1.GetOptions{})
	require.NoError(t, err)
	require.JSONEq(t, `{"default/rlr-app":"replacement-uid"}`, vip.Annotations[probeVIPUsersAnnotation])
}

func TestHealthCheckVIPLeavesLegacyReservationUnowned(t *testing.T) {
	const subnet = "tenant-subnet"
	ctx := context.Background()
	fixture, err := newFakeControllerWithOptions(t, nil)
	require.NoError(t, err)
	controller := fixture.fakeController
	vips := controller.config.FabricClient.FabricV1().Vips()
	legacy := &fabricv1.Vip{
		ObjectMeta: metav1.ObjectMeta{Name: subnet},
		Spec:       fabricv1.VipSpec{Subnet: subnet},
		Status:     fabricv1.VipStatus{V4ip: "10.0.0.10", Mac: "02:00:00:00:00:10"},
	}
	_, err = vips.Create(ctx, legacy, metav1.CreateOptions{})
	require.NoError(t, err)
	service := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "app", UID: "service-uid"}}
	checkIP, err := controller.getHealthCheckVip(subnet, "192.0.2.10", service)
	require.NoError(t, err)
	require.Equal(t, legacy.Status.V4ip, checkIP)
	require.NoError(t, controller.gcProbeVIP(subnet))
	current, err := vips.Get(ctx, subnet, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, legacy, current)
}

func TestHealthCheckVIPReleasedAfterLastUserDisablesChecks(t *testing.T) {
	const subnet = "tenant-subnet"
	ctx := context.Background()
	first := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "slr-first", UID: "first"},
	}
	last := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "slr-last", UID: "last"},
	}
	fixture, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Services: []*corev1.Service{first, last}})
	require.NoError(t, err)
	controller := fixture.fakeController
	vips := controller.config.FabricClient.FabricV1().Vips()
	services := controller.config.KubeClient.CoreV1().Services("default")
	vip := &fabricv1.Vip{
		ObjectMeta: metav1.ObjectMeta{
			Name:        subnet,
			Annotations: map[string]string{probeVIPUsersAnnotation: `{"default/slr-first":"first","default/slr-last":"last"}`},
		},
		Spec:   fabricv1.VipSpec{Subnet: subnet},
		Status: fabricv1.VipStatus{V4ip: "10.0.0.10", Mac: "02:00:00:00:00:10"},
	}
	_, err = vips.Create(ctx, vip, metav1.CreateOptions{})
	require.NoError(t, err)
	disable := func(service *corev1.Service) {
		service = service.DeepCopy()
		service.Annotations = map[string]string{util.ServiceHealthCheck: "false"}
		_, err := services.Update(ctx, service, metav1.UpdateOptions{})
		require.NoError(t, err)
	}

	disable(first)
	require.NoError(t, controller.gcProbeVIP(subnet))
	vip, err = vips.Get(ctx, subnet, metav1.GetOptions{})
	require.NoError(t, err)
	require.JSONEq(t, `{"default/slr-last":"last"}`, vip.Annotations[probeVIPUsersAnnotation])

	disable(last)
	fixture.mockOvnClient.EXPECT().ListLoadBalancerHealthChecks(gomock.Any()).Return([]ovnnb.LoadBalancerHealthCheck{{}}, nil)
	require.NoError(t, controller.gcProbeVIP(subnet))
	_, err = vips.Get(ctx, subnet, metav1.GetOptions{})
	require.NoError(t, err, "OVN still uses the VIP")

	fixture.mockOvnClient.EXPECT().ListLoadBalancerHealthChecks(gomock.Any()).Return(nil, nil)
	require.NoError(t, controller.gcProbeVIP(subnet))
	_, err = vips.Get(ctx, subnet, metav1.GetOptions{})
	require.True(t, k8serrors.IsNotFound(err), "disabled Services still hold the VIP")
}

func TestHealthCheckVIPReclaimsUnallocatedReservation(t *testing.T) {
	const subnet = "tenant-subnet"
	ctx := context.Background()
	fixture, err := newFakeControllerWithOptions(t, nil)
	require.NoError(t, err)
	controller := fixture.fakeController
	vips := controller.config.FabricClient.FabricV1().Vips()
	service := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "app", UID: "gone"}}
	_, err = controller.getHealthCheckVip(subnet, "192.0.2.10", service)
	require.ErrorContains(t, err, "is not ready")
	vip, err := vips.Get(ctx, subnet, metav1.GetOptions{})
	require.NoError(t, err)
	require.Contains(t, vip.Finalizers, util.FabricControllerFinalizer)

	fixture.mockOvnClient.EXPECT().ListLoadBalancerHealthChecks(gomock.Any()).Return(nil, nil)
	require.NoError(t, controller.gcProbeVIP(subnet))
	_, err = vips.Get(ctx, subnet, metav1.GetOptions{})
	require.True(t, k8serrors.IsNotFound(err), "unallocated VIP remained after its Service disappeared")
}

func TestHealthCheckVIPSkipsAllocationAfterDeletionStarts(t *testing.T) {
	const subnet = "gone-subnet"
	ctx := context.Background()
	fixture, err := newFakeControllerWithOptions(t, nil)
	require.NoError(t, err)
	controller := fixture.fakeController
	vips := controller.config.FabricClient.FabricV1().Vips()
	cached := &fabricv1.Vip{
		ObjectMeta: metav1.ObjectMeta{
			Name:        subnet,
			UID:         "vip-uid",
			Annotations: map[string]string{probeVIPUsersAnnotation: `{"default/app":"service-uid"}`},
			Finalizers:  []string{util.FabricControllerFinalizer},
		},
		Spec: fabricv1.VipSpec{Subnet: subnet},
	}
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	require.NoError(t, indexer.Add(cached))
	controller.virtualIpsLister = fabriclister.NewVipLister(indexer)
	terminating := cached.DeepCopy()
	now := metav1.Now()
	terminating.DeletionTimestamp = &now
	_, err = vips.Create(ctx, terminating, metav1.CreateOptions{})
	require.NoError(t, err)

	// Any attempt to allocate would fail because the subnet no longer exists.
	require.NoError(t, controller.handleAddVirtualIP(subnet))
}
