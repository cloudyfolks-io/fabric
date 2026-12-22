package controller

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	discoverylisters "k8s.io/client-go/listers/discovery/v1"
	"k8s.io/client-go/tools/cache"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/ovs"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

func sharedParentSlice(service *corev1.Service, ports map[string]int32, addresses ...string) *discoveryv1.EndpointSlice {
	slice := &discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Name:            service.Name + "-ends",
			Namespace:       service.Namespace,
			Labels:          map[string]string{discoveryv1.LabelServiceName: service.Name},
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(service, corev1.SchemeGroupVersion.WithKind("Service"))},
		},
		AddressType: discoveryv1.AddressTypeIPv4,
		Endpoints:   []discoveryv1.Endpoint{{Addresses: addresses}},
	}
	for name, port := range ports {
		slice.Ports = append(slice.Ports, discoveryv1.EndpointPort{Name: &name, Port: &port})
	}
	return slice
}

func useSharedParentSlices(t *testing.T, controller *Controller, slices ...*discoveryv1.EndpointSlice) {
	t.Helper()
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	for _, slice := range slices {
		require.NoError(t, indexer.Add(slice))
	}
	controller.endpointSlicesLister = discoverylisters.NewEndpointSliceLister(indexer)
}

// An EIP parent that opts out of checks must still forward: its generated
// Service claims every port on the row of that port's protocol, without a
// health check, and reserves no probe VIP.
func TestEIPParentOptOutStillForwardsEveryPort(t *testing.T) {
	ctx := context.Background()
	parent := makeUnifiedLB("parent", fabricv1.LoadBalancerFrontend{OvnEip: "eip1"})
	parent.Annotations = map[string]string{util.ServiceHealthCheck: "false"}
	parent.Spec.Namespace = "tenant"
	parent.Spec.Ports = []fabricv1.LoadBalancerPort{
		{Name: "dns-tcp", Port: 53, TargetPort: 5353, Protocol: "TCP"},
		{Name: "dns-udp", Port: 53, TargetPort: 5353, Protocol: "UDP"},
		{Name: "http", Port: 80, TargetPort: 8080, Protocol: "TCP"},
	}
	vpc := &fabricv1.Vpc{
		ObjectMeta: metav1.ObjectMeta{Name: "vpc1"},
		Status:     fabricv1.VpcStatus{TCPLoadBalancer: "vpc1-tcp", UDPLoadBalancer: "vpc1-udp"},
	}
	fixture, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		LoadBalancers: []*fabricv1.LoadBalancer{parent},
		OvnEips:       []*fabricv1.OvnEip{makeUnifiedLBEip("eip1", "192.0.2.9", util.OvnEipTypeNAT, "pubnet")},
		Vpcs:          []*fabricv1.Vpc{vpc},
	})
	require.NoError(t, err)
	controller := fixture.fakeController

	require.NoError(t, controller.handleAddOrUpdateLoadBalancer(parent.Name))
	child, err := controller.config.FabricClient.FabricV1().RouterLBRules().Get(ctx, lbChildName(parent.Name), metav1.GetOptions{})
	require.NoError(t, err)

	// What the router rule handler generates for the child, stamped the way a
	// reconciled Service is.
	service := generateRlrHeadlessService(child, nil, generateRlrSvcName(child.Name), "tenant", "192.0.2.9")
	require.Equal(t, "false", service.Annotations[util.ServiceHealthCheck])
	service.UID, service.ResourceVersion = "rlr-uid", "1"
	service.Annotations[util.VpcAnnotation] = "vpc1"
	service.Annotations[util.LogicalSwitchAnnotation] = "tenant-subnet"
	_, err = controller.config.KubeClient.CoreV1().Services("tenant").Create(ctx, service, metav1.CreateOptions{})
	require.NoError(t, err)
	require.NoError(t, fixture.fakeInformers.serviceInformer.Informer().GetStore().Add(service))
	useSharedParentSlices(t, controller, sharedParentSlice(service, map[string]int32{"dns-tcp": 5353, "dns-udp": 5353, "http": 8080}, "10.0.0.2"))

	owner := "tenant/" + service.Name
	claim := func(backend string) ovs.LoadBalancerVipClaim {
		return ovs.LoadBalancerVipClaim{Owner: owner, UID: "rlr-uid", Backends: []string{backend}}
	}
	fixture.mockOvnClient.EXPECT().LoadBalancerClaimVip("vpc1-tcp", "192.0.2.9:53", claim("10.0.0.2:5353")).Return(nil)
	fixture.mockOvnClient.EXPECT().LoadBalancerClaimVip("vpc1-udp", "192.0.2.9:53", claim("10.0.0.2:5353")).Return(nil)
	fixture.mockOvnClient.EXPECT().LoadBalancerClaimVip("vpc1-tcp", "192.0.2.9:80", claim("10.0.0.2:8080")).Return(nil)

	require.NoError(t, controller.handleUpdateEndpointSlice(owner))
	vips, err := controller.config.FabricClient.FabricV1().Vips().List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	require.Empty(t, vips.Items, "an opted-out listener must not reserve a probe VIP")
}

// One protocol of a shared address and port loses its endpoints: only this
// Service's record on that protocol's row is withdrawn. The other protocol is
// claimed as before, and nothing is deleted by address and port.
func TestEndpointLossReleasesOnlyTheOwnProtocolRecord(t *testing.T) {
	service := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "tenant", Name: "slr-dns", UID: "dns-uid", ResourceVersion: "1",
			Annotations: map[string]string{
				util.SwitchLBRuleVipsAnnotation: "192.0.2.15",
				util.ServiceHealthCheck:         "false",
				util.LogicalSwitchAnnotation:    "tenant-subnet",
				util.LogicalRouterAnnotation:    "vpc1",
				util.VpcAnnotation:              "vpc1",
			},
		},
		Spec: corev1.ServiceSpec{
			Type:      corev1.ServiceTypeClusterIP,
			ClusterIP: corev1.ClusterIPNone,
			Ports: []corev1.ServicePort{
				{Name: "dns-tcp", Port: 53, Protocol: corev1.ProtocolTCP},
				{Name: "dns-udp", Port: 53, Protocol: corev1.ProtocolUDP},
			},
		},
	}
	vpc := &fabricv1.Vpc{
		ObjectMeta: metav1.ObjectMeta{Name: "vpc1"},
		Status:     fabricv1.VpcStatus{TCPLoadBalancer: "vpc1-tcp", UDPLoadBalancer: "vpc1-udp"},
	}
	// A second controller instance: nothing but the API objects is known.
	for _, restart := range []string{"first run", "after a restart"} {
		t.Run(restart, func(t *testing.T) {
			fixture, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Services: []*corev1.Service{service}, Vpcs: []*fabricv1.Vpc{vpc}})
			require.NoError(t, err)
			controller := fixture.fakeController
			useSharedParentSlices(t, controller, sharedParentSlice(service, map[string]int32{"dns-tcp": 5353}, "10.0.0.2"))

			fixture.mockOvnClient.EXPECT().LoadBalancerClaimVip("vpc1-tcp", "192.0.2.15:53", ovs.LoadBalancerVipClaim{
				Owner: "tenant/slr-dns", UID: "dns-uid", Backends: []string{"10.0.0.2:5353"},
			}).Return(nil)
			fixture.mockOvnClient.EXPECT().LoadBalancerReleaseVip("vpc1-udp", "192.0.2.15:53", "tenant/slr-dns", "dns-uid").Return(false, nil)

			require.NoError(t, controller.handleUpdateEndpointSlice("tenant/slr-dns"))
		})
	}
}

// Deleting the last Service of a frontend releases its record on the rows of
// its own protocol and affinity scope, identified by the UID of the deleted
// object. Whether the frontend goes with it is decided by the records on the
// row (see the pkg/ovs ownership tests).
func TestServiceDeletionReleasesByRecordedIdentity(t *testing.T) {
	deleted := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "tenant", Name: "slr-dns", UID: "dns-uid",
			Annotations: map[string]string{util.SwitchLBRuleVipsAnnotation: "192.0.2.15", util.VpcAnnotation: "vpc1"},
		},
		Spec: corev1.ServiceSpec{
			ClusterIP: corev1.ClusterIPNone,
			Ports:     []corev1.ServicePort{{Name: "dns-udp", Port: 53, Protocol: corev1.ProtocolUDP}},
		},
	}
	// Another Service uses the same address and port over TCP and another one
	// over UDP: neither is consulted or named.
	tcpUser := deleted.DeepCopy()
	tcpUser.Name, tcpUser.UID = "slr-dns-tcp", "tcp-uid"
	tcpUser.Spec.Ports[0].Protocol = corev1.ProtocolTCP
	udpUser := deleted.DeepCopy()
	udpUser.Name, udpUser.UID = "slr-dns-udp-2", "udp-uid"
	vpc := &fabricv1.Vpc{
		ObjectMeta: metav1.ObjectMeta{Name: "vpc1"},
		Status: fabricv1.VpcStatus{
			TCPLoadBalancer: "vpc1-tcp", TCPSessionLoadBalancer: "vpc1-tcp-sess",
			UDPLoadBalancer: "vpc1-udp", UDPSessionLoadBalancer: "vpc1-udp-sess",
		},
	}
	fixture, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Services: []*corev1.Service{tcpUser, udpUser}, Vpcs: []*fabricv1.Vpc{vpc}})
	require.NoError(t, err)
	controller := fixture.fakeController
	controller.config.EnableLb = true
	controller.svcKeyMutex = controller.podKeyMutex
	controller.deleteServiceQueue = newTypedRateLimitingQueue[*vpcService]("DeleteService", nil)
	t.Cleanup(controller.deleteServiceQueue.ShutDown)

	fixture.mockOvnClient.EXPECT().LoadBalancerReleaseVip("vpc1-udp", "192.0.2.15:53", "tenant/slr-dns", "dns-uid").Return(true, nil)
	fixture.mockOvnClient.EXPECT().LoadBalancerReleaseVip("vpc1-udp-sess", "192.0.2.15:53", "tenant/slr-dns", "dns-uid").Return(false, nil)

	controller.enqueueDeleteService(cache.DeletedFinalStateUnknown{Key: "tenant/slr-dns", Obj: deleted})
	require.Equal(t, 1, controller.deleteServiceQueue.Len())
	item, shutdown := controller.deleteServiceQueue.Get()
	require.False(t, shutdown)
	defer controller.deleteServiceQueue.Done(item)
	require.NoError(t, controller.handleDeleteService(item))
}

// Fabric's own default: a rule Service that says nothing about checks gets
// one on its IPv4 frontend once it has backends. Only the literal "false"
// opts out. Converters that render an omitted setting as "false" change the
// behaviour of such a listener.
func TestOmittedHealthCheckSettingMeansChecked(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name    string
		setting *string
		checked bool
	}{
		{name: "omitted", checked: true},
		{name: "empty", setting: new(""), checked: true},
		{name: "true", setting: new("true"), checked: true},
		{name: "unrecognized", setting: new("off"), checked: true},
		{name: "false", setting: new("false"), checked: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service := &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "tenant", Name: "slr-app", UID: "app-uid", ResourceVersion: "1",
					Annotations: map[string]string{
						util.SwitchLBRuleVipsAnnotation: "192.0.2.15",
						util.LogicalSwitchAnnotation:    "tenant-subnet",
						util.LogicalRouterAnnotation:    "vpc1",
						util.VpcAnnotation:              "vpc1",
					},
				},
				Spec: corev1.ServiceSpec{
					Type:      corev1.ServiceTypeClusterIP,
					ClusterIP: corev1.ClusterIPNone,
					Selector:  map[string]string{"app": "x"},
					Ports:     []corev1.ServicePort{{Name: "http", Port: 80, Protocol: corev1.ProtocolTCP}},
				},
			}
			if tc.setting != nil {
				service.Annotations[util.ServiceHealthCheck] = *tc.setting
			}
			vpc := &fabricv1.Vpc{ObjectMeta: metav1.ObjectMeta{Name: "vpc1"}, Status: fabricv1.VpcStatus{TCPLoadBalancer: "vpc1-tcp"}}
			pod := healthCheckBackendPod("tenant", "app-0", "10.0.0.2")
			fixture, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Services: []*corev1.Service{service}, Vpcs: []*fabricv1.Vpc{vpc}, Pods: []*corev1.Pod{pod}, Subnets: []*fabricv1.Subnet{healthCheckBackendSubnet()}})
			require.NoError(t, err)
			controller := fixture.fakeController
			slice := sharedParentSlice(service, map[string]int32{"http": 8080}, "10.0.0.2")
			slice.Endpoints[0].TargetRef = &corev1.ObjectReference{Kind: util.KindPod, Namespace: "tenant", Name: "app-0"}
			useSharedParentSlices(t, controller, slice)
			// A probe VIP that predates managed VIPs: usable, never owned.
			_, err = controller.config.FabricClient.FabricV1().Vips().Create(ctx, &fabricv1.Vip{
				ObjectMeta: metav1.ObjectMeta{Name: "tenant-subnet"},
				Spec:       fabricv1.VipSpec{Subnet: "tenant-subnet"},
				Status:     fabricv1.VipStatus{V4ip: "10.0.0.10", Mac: "02:00:00:00:00:10"},
			}, metav1.CreateOptions{})
			require.NoError(t, err)

			claim := ovs.LoadBalancerVipClaim{Owner: "tenant/slr-app", UID: "app-uid", Backends: []string{"10.0.0.2:8080"}}
			if tc.checked {
				claim.HealthCheck = true
				claim.IPPortMappings = map[string]string{"10.0.0.2": "app-0.tenant:10.0.0.10"}
				fixture.mockOvnClient.EXPECT().GetLogicalSwitchPort("app-0.tenant", true).Return(&ovnnb.LogicalSwitchPort{Name: "app-0.tenant"}, nil)
				claim.HealthCheckExternalIDs = map[string]string{util.SwitchLBRuleSubnet: "tenant-subnet"}
			}
			fixture.mockOvnClient.EXPECT().LoadBalancerClaimVip("vpc1-tcp", "192.0.2.15:80", claim).Return(nil)
			require.NoError(t, controller.handleUpdateEndpointSlice("tenant/slr-app"))
		})
	}
}
