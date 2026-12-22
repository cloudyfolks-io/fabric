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
		},
	)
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
	vip.Status.V4ip = "10.0.0.10"
	_, err = vips.Update(ctx, vip, metav1.UpdateOptions{})
	require.NoError(t, err)
	_, err = controller.getHealthCheckVip(subnet, "192.0.2.10", service)
	require.ErrorContains(t, err, "is not ready", "an address alone does not make a managed probe ready")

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

func TestHealthCheckVIPInformerAddOnRestart(t *testing.T) {
	fixture, err := newFakeControllerWithOptions(t, nil)
	require.NoError(t, err)
	controller := fixture.fakeController
	controller.addVirtualIPQueue = newTypedRateLimitingQueue[string]("TestAddVirtualIP", nil)
	controller.updateVirtualIPQueue = newTypedRateLimitingQueue[string]("TestUpdateVirtualIP", nil)
	t.Cleanup(controller.addVirtualIPQueue.ShutDown)
	t.Cleanup(controller.updateVirtualIPQueue.ShutDown)

	now := metav1.Now()
	terminating := &fabricv1.Vip{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "join",
			Annotations:       map[string]string{probeVIPUsersAnnotation: `{"default/app":"service-uid"}`},
			DeletionTimestamp: &now,
		},
		Spec: fabricv1.VipSpec{Subnet: "join"},
	}
	controller.enqueueAddVirtualIP(terminating)
	require.Equal(t, 1, controller.updateVirtualIPQueue.Len(), "initial informer ADD must resume cleanup")
	require.Zero(t, controller.addVirtualIPQueue.Len())
	key, stopped := controller.updateVirtualIPQueue.Get()
	require.False(t, stopped)
	require.Equal(t, terminating.Name, key)
	controller.updateVirtualIPQueue.Done(key)

	pending := terminating.DeepCopy()
	pending.DeletionTimestamp = nil
	controller.enqueueAddVirtualIP(pending)
	require.Equal(t, 1, controller.addVirtualIPQueue.Len(), "a pending VIP must still be allocated on ADD")

	legacy := terminating.DeepCopy()
	legacy.Name, legacy.Spec.Subnet, legacy.Annotations = "legacy", "legacy", nil
	controller.enqueueAddVirtualIP(legacy)
	require.Equal(t, 1, controller.addVirtualIPQueue.Len())
	require.Equal(t, 1, controller.updateVirtualIPQueue.Len(), "no other event follows for a VIP without the annotation")
}

func TestHealthCheckVIPDeletionReleasesOnlyItsIPAMReservation(t *testing.T) {
	const subnet = "join"
	const probeIP = "10.0.0.10"
	const unrelatedIP = "10.0.0.11"
	ctx := context.Background()
	fixture, err := newFakeControllerWithOptions(t, nil)
	require.NoError(t, err)
	controller := fixture.fakeController
	vips := controller.config.FabricClient.FabricV1().Vips()
	require.NoError(t, controller.ipam.AddOrUpdateSubnet(subnet, "10.0.0.0/24", "10.0.0.1", nil))
	// Reserve an address without publishing its status, as after a partial allocation.
	_, _, _, err = controller.ipam.GetStaticAddress(subnet, "join..default.tenant.fabric", probeIP, nil, subnet, true)
	require.NoError(t, err)
	_, _, _, err = controller.ipam.GetStaticAddress(subnet, "join.other-namespace", unrelatedIP, nil, subnet, true)
	require.NoError(t, err)

	now := metav1.Now()
	vip := &fabricv1.Vip{
		ObjectMeta: metav1.ObjectMeta{
			Name:              subnet,
			UID:               "probe-uid",
			Annotations:       map[string]string{probeVIPUsersAnnotation: `{"default/app":"service-uid"}`},
			Finalizers:        []string{util.FabricControllerFinalizer, "example.net/another-finalizer"},
			DeletionTimestamp: &now,
		},
		Spec: fabricv1.VipSpec{Subnet: subnet},
	}
	live := vip.DeepCopy()
	live.UID = "replacement-uid"
	_, err = vips.Create(ctx, live, metav1.CreateOptions{})
	require.NoError(t, err)
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	require.NoError(t, indexer.Add(vip))
	controller.virtualIpsLister = fabriclister.NewVipLister(indexer)

	require.NoError(t, controller.handleUpdateVirtualIP(subnet))
	require.True(t, controller.ipam.ContainAddress(probeIP), "stale UID must not release the replacement's IPAM")
	current, err := vips.Get(ctx, subnet, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, live.Finalizers, current.Finalizers)

	require.NoError(t, indexer.Update(live))
	// No OVN calls are valid for an IPAM-only probe, even when its name is "join".
	require.NoError(t, controller.handleUpdateVirtualIP(subnet))
	require.False(t, controller.ipam.ContainAddress(probeIP))
	require.True(t, controller.ipam.ContainAddress(unrelatedIP))
	current, err = vips.Get(ctx, subnet, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, []string{"example.net/another-finalizer"}, current.Finalizers)
}

func TestLegacyVIPDeletionStillDeletesVirtualPort(t *testing.T) {
	const subnet = "legacy-subnet"
	fixture, err := newFakeControllerWithOptions(t, nil)
	require.NoError(t, err)
	controller := fixture.fakeController
	now := metav1.Now()
	vip := &fabricv1.Vip{
		ObjectMeta: metav1.ObjectMeta{Name: subnet, DeletionTimestamp: &now},
		Spec:       fabricv1.VipSpec{Subnet: subnet},
	}
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	require.NoError(t, indexer.Add(vip))
	controller.virtualIpsLister = fabriclister.NewVipLister(indexer)

	fixture.mockOvnClient.EXPECT().DeleteLogicalSwitchPort(subnet).Return(nil)
	fixture.mockOvnClient.EXPECT().DeleteLogicalSwitchPort("vip:" + subnet + ":ipv6").Return(nil)
	require.NoError(t, controller.handleUpdateVirtualIP(subnet))
}
