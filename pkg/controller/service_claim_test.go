package controller

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	discoverylisters "k8s.io/client-go/listers/discovery/v1"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/ovs"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

func TestClaimedEndpointSliceIgnoresLegacyIngress(t *testing.T) {
	class := util.LoadBalancerClass
	svc := makeLbSvc("default", "pool", &class, corev1.ServiceTypeLoadBalancer)
	svc.UID = "current-service"
	svc.Annotations = map[string]string{
		util.RouterLBRuleVipsAnnotation: "192.0.2.10",
		util.VpcAnnotation:              util.DefaultVpc,
		util.ServiceHealthCheck:         "false",
	}
	svc.Spec.ClusterIPs = []string{"10.96.0.10"}
	svc.Spec.Ports = []corev1.ServicePort{{Name: "http", Port: 80, Protocol: corev1.ProtocolTCP}}
	svc.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{IP: "192.0.2.20"}}
	vpc := &fabricv1.Vpc{ObjectMeta: metav1.ObjectMeta{Name: util.DefaultVpc}, Status: fabricv1.VpcStatus{TCPLoadBalancer: "tcp"}}
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Services: []*corev1.Service{svc}, Vpcs: []*fabricv1.Vpc{vpc}})
	require.NoError(t, err)
	c := fc.fakeController
	c.config.EnableLb, c.config.EnableOvnLbSvc = true, true
	port := int32(8080)
	portName := "http"
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	current := &discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "pool-ends",
			Namespace:       "default",
			Labels:          map[string]string{discoveryv1.LabelServiceName: "pool"},
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(svc, corev1.SchemeGroupVersion.WithKind("Service"))},
		},
		AddressType: discoveryv1.AddressTypeIPv4,
		Ports:       []discoveryv1.EndpointPort{{Name: &portName, Port: &port}},
		Endpoints:   []discoveryv1.Endpoint{{Addresses: []string{"10.0.0.2"}}},
	}
	require.NoError(t, indexer.Add(current))
	stale := current.DeepCopy()
	stale.Name = "previous-pool-ends"
	stale.OwnerReferences[0].UID = "previous-service"
	stale.Endpoints[0].Addresses = []string{"10.0.0.3"}
	require.NoError(t, indexer.Add(stale))
	c.endpointSlicesLister = discoverylisters.NewEndpointSliceLister(indexer)
	claim := ovs.LoadBalancerVipClaim{Owner: "default/pool", UID: "current-service", Backends: []string{"10.0.0.2:8080"}}
	// Neither the legacy ingress nor a different requester-supplied annotation
	// proves that the native controller has allocated an address.
	fc.mockOvnClient.EXPECT().LoadBalancerClaimVip("tcp", "10.96.0.10:80", claim).Return(nil)
	require.NoError(t, c.handleUpdateEndpointSlice("default/pool"))
}

func (f *lbFixture) expectServiceFrontends(svc *corev1.Service, ips ...string) {
	f.t.Helper()
	vpc := &fabricv1.Vpc{ObjectMeta: metav1.ObjectMeta{Name: util.DefaultVpc}, Status: fabricv1.VpcStatus{TCPLoadBalancer: "tcp"}}
	require.NoError(f.t, f.fc.fakeInformers.vpcInformer.Informer().GetStore().Update(vpc))
	port := svc.Spec.Ports[0]
	slice := sharedParentSlice(svc, map[string]int32{port.Name: 8080}, "10.0.0.2")
	slice.Endpoints[0].Conditions.Ready = new(true)
	useSharedParentSlices(f.t, f.c, slice)
	key := svc.Namespace + "/" + svc.Name
	for _, ip := range ips {
		f.fc.mockOvnClient.EXPECT().LoadBalancerClaimVip("tcp", util.JoinHostPort(ip, port.Port), ovs.LoadBalancerVipClaim{
			Owner: key, UID: string(svc.UID), Backends: []string{"10.0.0.2:8080"},
		}).Return(nil)
	}
	require.NoError(f.t, f.c.handleUpdateEndpointSlice(key))
}

func TestServiceFrontendsFollowAllocationStatus(t *testing.T) {
	const cluster, assigned, excluded = "10.96.0.10", "192.0.2.10", "192.0.2.20"
	network := lbExternalNetwork("public", "pool", "192.0.2.0/24", true)
	network.Spec.ExcludeIPs = []string{excluded}
	service := func(request string, current ...string) *corev1.Service {
		svc := servedService("web", 80, map[string]string{
			util.VpcAnnotation: util.DefaultVpc, util.ServiceHealthCheck: "false",
			util.LoadBalancerIPsAnnotation: request, util.RouterLBRuleVipsAnnotation: request,
			util.SwitchLBRuleVipsAnnotation: excluded,
		}, current...)
		svc.Spec.ClusterIP = cluster
		return svc
	}

	t.Run("a refused request with a forged VIP still serves its ClusterIP", func(t *testing.T) {
		svc := service(excluded)
		f := newLbFixture(t, []*corev1.Service{svc}, network)
		require.ErrorContains(t, f.sync("web"), excluded)
		require.Equal(t, reasonOvnLbSvcAllocationFailed, f.reason("web"))
		require.Empty(t, ingressIPs(f.get("web")))
		require.Empty(t, f.held("pool", "web"))
		f.expectServiceFrontends(svc, cluster)
	})

	t.Run("a refused move with a changed mirror keeps the old frontend", func(t *testing.T) {
		svc := service(excluded, assigned)
		f := newLbFixture(t, []*corev1.Service{svc}, network)
		f.hold("pool", serviceOwnerOf(svc).claimKey(), assigned)
		require.ErrorContains(t, f.sync("web"), excluded)
		require.Equal(t, []string{assigned}, f.held("pool", "web"))
		f.expectServiceFrontends(svc, cluster, assigned)
	})

	t.Run("a prefilled mirror still queues endpoints when allocation succeeds", func(t *testing.T) {
		svc := service(assigned)
		f := newLbFixture(t, []*corev1.Service{svc}, network)
		require.NoError(t, f.sync("web"))
		require.Equal(t, 1, f.c.addOrUpdateEndpointSliceQueue.Len())
		f.expectServiceFrontends(svc, cluster, assigned)
	})

	t.Run("the allocation survives an interrupted annotation patch", func(t *testing.T) {
		svc := service(assigned)
		delete(svc.Annotations, util.RouterLBRuleVipsAnnotation)
		f := newLbFixture(t, []*corev1.Service{svc}, network)
		f.c.config.KubeClient.(*fake.Clientset).PrependReactor("patch", "services", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, errors.New("patch interrupted")
		})
		require.ErrorContains(t, f.sync("web"), "patch interrupted")
		require.NotContains(t, f.get("web").Annotations, util.RouterLBRuleVipsAnnotation)
		f.expectServiceFrontends(svc, cluster, assigned)
	})

	t.Run("another class keeps its status ingress but cannot add an annotation-only VIP", func(t *testing.T) {
		svc := service(excluded, assigned)
		svc.Spec.LoadBalancerClass = new("other.example/lb")
		svc.Status.Conditions = nil
		f := newLbFixture(t, []*corev1.Service{svc}, network)
		f.expectServiceFrontends(svc, cluster, assigned)
	})
}

func TestServiceLegacyRuleRequiresItsOwnFrontendRecord(t *testing.T) {
	svc := servedService("web", 80, map[string]string{
		util.VpcAnnotation: util.DefaultVpc, util.ServiceHealthCheck: "false",
		util.RouterLBRuleVipsAnnotation: "192.0.2.10,192.0.2.20,192.0.2.30",
	})
	svc.Spec.Type, svc.Spec.ClusterIP, svc.Spec.LoadBalancerClass = corev1.ServiceTypeClusterIP, corev1.ClusterIPNone, nil
	f := newLbFixture(t, []*corev1.Service{svc})
	row := &ovnnb.LoadBalancer{ExternalIDs: map[string]string{
		ovs.LoadBalancerVipOwnerKeyPrefix + "192.0.2.10:80/default/web": "uid-web||10.0.0.1:8080",
		ovs.LoadBalancerVipOwnerKeyPrefix + "192.0.2.20:80/default/web": "old-uid||10.0.0.1:8080",
	}}
	f.fc.mockOvnClient.EXPECT().GetLoadBalancer("tcp", true).Return(row, nil).AnyTimes()
	f.expectServiceFrontends(svc, "192.0.2.10")
}

func TestServiceForeignIngressNeverBecomesAnAllocation(t *testing.T) {
	const cluster, foreign = "10.96.0.10", "192.0.2.20"
	network := lbExternalNetwork("public", "pool", "192.0.2.0/24", true)
	network.Spec.ExcludeIPs = []string{foreign}
	for _, tc := range []struct {
		name, pool, request, reason, wantError string
	}{
		{"missing pool", "missing", "", reasonOvnLbSvcNetworkSelectionFailed, ""},
		{"excluded request", "", foreign, reasonOvnLbSvcAllocationFailed, foreign},
		{"existing foreign ingress", "", "", reasonOvnLbSvcAllocationFailed, "ingress"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := servedService("web", 80, map[string]string{
				util.VpcAnnotation: util.DefaultVpc, util.ServiceHealthCheck: "false",
				util.LoadBalancerPoolAnnotation: tc.pool, util.LoadBalancerIPsAnnotation: tc.request,
				util.RouterLBRuleVipsAnnotation: foreign,
			})
			svc.Spec.ClusterIP, svc.Spec.LoadBalancerClass = cluster, nil
			svc.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{IP: foreign}, {Hostname: "lb.example.com"}}
			svc.Status.Conditions = []metav1.Condition{{Type: "example.com/Ready", Status: metav1.ConditionTrue, Reason: "Ready"}}
			f := newLbFixture(t, []*corev1.Service{svc}, network)
			f.c.config.DefaultLoadBalancerClass, f.c.config.EnableOVNLBPreferLocal = true, true
			f.addresses.Add("pool", "192.0.2.10")

			// A second pass sees the diagnostic written by the first one.
			for range 2 {
				err := f.sync("web")
				if tc.wantError == "" {
					require.NoError(t, err)
				} else {
					require.ErrorContains(t, err, tc.wantError)
				}
			}
			got := f.get("web")
			require.Equal(t, tc.reason, f.reason("web"))
			require.Nil(t, meta.FindStatusCondition(got.Status.Conditions, ovnLbSvcAllocatedCondition))
			require.Empty(t, serviceAddresses(got))
			require.Empty(t, f.held("pool", "web"))
			require.Empty(t, f.held("pool", "web/next"))
			require.Equal(t, svc.Status.LoadBalancer, got.Status.LoadBalancer)
			claims, err := restoreServiceClaims(t.Context(), externalNetworkClient(t, network, got))
			require.NoError(t, err)
			require.Empty(t, claims)
			// No VIP or external traffic policy write for the foreign address.
			f.expectServiceFrontends(got, cluster)

			rel := newOvnLbSvcRelease(got, util.DefaultVpc)
			require.Empty(t, rel.addresses)
			got.Spec.LoadBalancerClass = new("other.example/lb")
			_, err = f.c.config.KubeClient.CoreV1().Services(got.Namespace).Update(t.Context(), got, metav1.UpdateOptions{})
			require.NoError(t, err)
			require.NoError(t, f.c.handleDelOvnLbSvc(rel))
			require.Equal(t, svc.Status, f.get("web").Status)
			require.Equal(t, svc.Annotations, f.get("web").Annotations)
		})
	}
}

func TestServiceLegacyAllocationSurvivesRefusedMove(t *testing.T) {
	const cluster, assigned, excluded = "10.96.0.10", "192.0.2.10", "192.0.2.20"
	network := lbExternalNetwork("public", "pool", "192.0.2.0/24", true)
	network.Spec.ExcludeIPs = []string{assigned, excluded}
	for _, source := range []string{"pool services-plane", "external network public"} {
		t.Run(source, func(t *testing.T) {
			svc := servedService("web", 80, map[string]string{
				util.VpcAnnotation: util.DefaultVpc, util.ServiceHealthCheck: "false",
				util.LoadBalancerIPsAnnotation: excluded, util.RouterLBRuleVipsAnnotation: excluded,
			}, assigned)
			svc.Spec.ClusterIP, svc.Generation = cluster, 3
			svc.Status.Conditions[0].ObservedGeneration = 2
			svc.Status.Conditions[0].Message = "assigned " + assigned + " from " + source
			want := []netapi.Claim{{Pool: "pool", Key: serviceOwnerOf(svc).claimKey(), Addresses: []string{assigned}}}
			claims, err := restoreServiceClaims(t.Context(), externalNetworkClient(t, network, svc))
			require.NoError(t, err)
			require.Equal(t, want, claims)
			f := newLbFixture(t, []*corev1.Service{svc}, network)
			f.hold("pool", want[0].Key, assigned)
			for range 2 {
				require.ErrorContains(t, f.sync("web"), excluded)
			}
			got := f.get("web")
			require.Equal(t, reasonOvnLbSvcAllocationFailed, f.reason("web"))
			allocation := meta.FindStatusCondition(got.Status.Conditions, ovnLbSvcAllocatedCondition)
			require.NotNil(t, allocation)
			require.Equal(t, int64(2), allocation.ObservedGeneration)
			require.Equal(t, want[0].Addresses, f.held("pool", "web"))
			claims, err = restoreServiceClaims(t.Context(), externalNetworkClient(t, network, got))
			require.NoError(t, err)
			require.Equal(t, want, claims)
			f.expectServiceFrontends(got, cluster, assigned)
		})
	}
}
