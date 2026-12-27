package controller

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/netapitest"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

func externalNetworkClient(t *testing.T, objects ...runtime.Object) ctrlclient.Client {
	t.Helper()
	scheme, err := netapi.NewScheme()
	require.NoError(t, err)
	return ctrlfake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(objects...).Build()
}

func lbExternalNetwork(name, pool, cidr string, isDefault bool) *netv1.ExternalNetwork {
	n := netapitest.ExternalNetwork(name, "provider", cidr, "")
	n.Spec.Gateways = nil
	n.Spec.Default = isDefault
	n.Spec.AllowedNamespaces.From = netv1.NamespacesFromAll
	n.Status.OVNName = pool
	return n
}

func bgpExternalNetwork(name, pool string) *netv1.ExternalNetwork {
	n := lbExternalNetwork(name, pool, "198.51.100.0/24", false)
	n.Spec.Announce = netv1.AnnounceBGP
	return n
}

func servedService(name string, port int32, annotations map[string]string, ingress ...string) *corev1.Service {
	class := util.LoadBalancerClass
	svc := makeLbSvc("default", name, &class, corev1.ServiceTypeLoadBalancer)
	svc.Annotations = annotations
	svc.Spec.Ports = []corev1.ServicePort{{Port: port, Protocol: corev1.ProtocolTCP}}
	for _, ip := range ingress {
		svc.Status.LoadBalancer.Ingress = append(svc.Status.LoadBalancer.Ingress, corev1.LoadBalancerIngress{IP: ip})
	}
	if len(ingress) != 0 {
		svc.Status.Conditions = []metav1.Condition{{
			Type: ovnLbSvcReadyCondition, Status: metav1.ConditionTrue, Reason: reasonOvnLbSvcAllocated,
			Message: "assigned " + strings.Join(ingress, ",") + " from external network public",
		}}
	}
	return svc
}

type lbFixture struct {
	t         *testing.T
	c         *Controller
	fc        *fakeController
	owners    map[string]serviceOwner
	addresses *netapitest.Addresses
}

func newLbFixture(t *testing.T, services []*corev1.Service, networks ...runtime.Object) *lbFixture {
	t.Helper()
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Services: services,
		Vpcs:     []*fabricv1.Vpc{{ObjectMeta: metav1.ObjectMeta{Name: util.DefaultVpc}}},
	})
	require.NoError(t, err)
	c := fc.fakeController
	c.config.EnableOvnLbSvc, c.config.EnableLb = true, true
	c.addOrUpdateEndpointSliceQueue = newTypedRateLimitingQueue[string]("UpdateEndpointSlice", nil)
	c.addOrUpdateOvnLbSvcQueue = newTypedRateLimitingQueue[string]("AddOrUpdateOvnLbSvc", nil)
	t.Cleanup(c.addOrUpdateEndpointSliceQueue.ShutDown)
	t.Cleanup(c.addOrUpdateOvnLbSvcQueue.ShutDown)
	addresses := &netapitest.Addresses{}
	c.serviceAddressClaims = addresses
	c.externalNetworks = externalNetworkClient(t, networks...)
	fc.mockOvnClient.EXPECT().GetLogicalRouterPort(gomock.Not(util.DefaultVpc+"-detached"), true).Return(&ovnnb.LogicalRouterPort{}, nil).AnyTimes()
	fc.mockOvnClient.EXPECT().GetLogicalRouterPort(util.DefaultVpc+"-detached", true).Return(nil, nil).AnyTimes()
	fc.mockOvnClient.EXPECT().SetLogicalSwitchPortNatAddresses(gomock.Any(), "router").Return(nil).AnyTimes()
	fc.mockOvnClient.EXPECT().ListLoadBalancers(gomock.Any()).Return(nil, nil).AnyTimes()
	owners := make(map[string]serviceOwner, len(services))
	for _, svc := range services {
		owners[svc.Name] = serviceOwnerOf(svc)
	}
	return &lbFixture{t: t, c: c, fc: fc, owners: owners, addresses: addresses}
}

func (f *lbFixture) get(name string) *corev1.Service {
	f.t.Helper()
	svc, err := f.c.config.KubeClient.CoreV1().Services("default").Get(f.t.Context(), name, metav1.GetOptions{})
	require.NoError(f.t, err)
	return svc
}

// sync runs the handler and waits until the lister has what it wrote.
func (f *lbFixture) sync(name string) error {
	f.t.Helper()
	err := f.c.handleAddOrUpdateOvnLbSvc("default/" + name)
	want := f.get(name)
	require.Eventually(f.t, func() bool {
		got, err := f.c.servicesLister.Services("default").Get(name)
		return err == nil && assert.ObjectsAreEqual(want.Status, got.Status) && assert.ObjectsAreEqual(want.Annotations, got.Annotations)
	}, 5*time.Second, 10*time.Millisecond)
	return err
}

func (f *lbFixture) held(pool, service string) []string {
	f.t.Helper()
	name, next := strings.CutSuffix(service, "/next")
	owner, ok := f.owners[name]
	require.True(f.t, ok, "unknown fixture service %s", name)
	key := owner.claimKey()
	if next {
		key = owner.moveKey()
	}
	claim, _ := f.addresses.Held(pool, key)
	return claim.Addresses
}

func (f *lbFixture) reason(name string) string {
	condition := meta.FindStatusCondition(f.get(name).Status.Conditions, ovnLbSvcReadyCondition)
	require.NotNil(f.t, condition)
	return condition.Reason
}

func TestServiceTakesAnAddressOfItsExternalNetwork(t *testing.T) {
	selecting := lbExternalNetwork("selecting", "pool-selecting", "203.0.113.0/24", false)
	selecting.Spec.ServiceSelector = &metav1.LabelSelector{MatchLabels: map[string]string{"tier": "edge"}}
	named := lbExternalNetwork("named", "pool-named", "198.51.100.0/24", false)
	transit := lbExternalNetwork("transit", "pool-transit", "100.64.0.0/24", false)
	transit.Spec.Purpose = netv1.PurposeTransit

	tests := []struct {
		name, pool, address string
		labels, annotations map[string]string
	}{
		{name: "default", pool: "pool-default", address: "192.0.2.10"},
		{name: "selected", pool: "pool-selecting", address: "203.0.113.10", labels: map[string]string{"tier": "edge"}},
		{name: "annotated", pool: "pool-named", address: "198.51.100.10", annotations: map[string]string{util.LoadBalancerPoolAnnotation: "named"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc := servedService("web", 80, tt.annotations)
			svc.Labels = tt.labels
			f := newLbFixture(t, []*corev1.Service{svc},
				lbExternalNetwork("public", "pool-default", "192.0.2.0/24", true), selecting, named, transit)
			f.addresses.Add(tt.pool, tt.address)

			require.NoError(t, f.sync("web"))

			got := f.get("web")
			require.Equal(t, []string{tt.address}, ingressIPs(got))
			require.Equal(t, tt.address, got.Annotations[util.RouterLBRuleVipsAnnotation])
			require.Equal(t, []string{tt.address}, f.held(tt.pool, "web"))
			require.Equal(t, reasonOvnLbSvcAllocated, f.reason("web"))
		})
	}
}

func TestServiceKeepsItsAddress(t *testing.T) {
	old := lbExternalNetwork("old", "pool-old", "203.0.113.0/24", false)

	t.Run("when another network is the default", func(t *testing.T) {
		f := newLbFixture(t, []*corev1.Service{servedService("web", 80, nil, "203.0.113.7")},
			lbExternalNetwork("public", "pool-default", "192.0.2.0/24", true), old)
		f.addresses.Add("pool-default", "192.0.2.10")

		require.NoError(t, f.sync("web"))

		require.Equal(t, []string{"203.0.113.7"}, ingressIPs(f.get("web")))
		require.Equal(t, []string{"203.0.113.7"}, f.held("pool-old", "web"))
	})

	t.Run("while no network can be chosen", func(t *testing.T) {
		f := newLbFixture(t, []*corev1.Service{servedService("web", 80, map[string]string{util.LoadBalancerPoolAnnotation: "missing"}, "203.0.113.7")}, old)

		require.NoError(t, f.sync("web"))

		require.Equal(t, []string{"203.0.113.7"}, ingressIPs(f.get("web")))
		require.Equal(t, reasonOvnLbSvcNetworkSelectionFailed, f.reason("web"))
	})

	t.Run("while no network holds it", func(t *testing.T) {
		f := newLbFixture(t, []*corev1.Service{servedService("web", 80, nil, "203.0.113.7")},
			lbExternalNetwork("public", "pool", "192.0.2.0/24", true))
		f.addresses.Add("pool", "192.0.2.10")

		require.NoError(t, f.sync("web"))

		require.Equal(t, []string{"203.0.113.7"}, ingressIPs(f.get("web")))
		require.Equal(t, reasonOvnLbSvcNetworkSelectionFailed, f.reason("web"))
	})

	t.Run("while the network has no record", func(t *testing.T) {
		f := newLbFixture(t, []*corev1.Service{servedService("web", 80, nil, "203.0.113.7")},
			lbExternalNetwork("public", "", "203.0.113.0/24", true))

		require.Error(t, f.sync("web"))

		require.Equal(t, []string{"203.0.113.7"}, ingressIPs(f.get("web")))
		require.Equal(t, reasonOvnLbSvcExternalNetworkNotReady, f.reason("web"))
	})
}

func TestServiceMovesToARequestedAddress(t *testing.T) {
	f := newLbFixture(t, []*corev1.Service{servedService("web", 80, map[string]string{util.LoadBalancerIPsAnnotation: "192.0.2.20"}, "192.0.2.10")},
		lbExternalNetwork("public", "pool", "192.0.2.0/24", true))
	f.hold("pool", f.owners["web"].claimKey(), "192.0.2.10")

	require.Error(t, f.sync("web"))
	require.Empty(t, ingressIPs(f.get("web")))
	require.Empty(t, f.held("pool", "web"))
	require.Equal(t, []string{"192.0.2.20"}, f.held("pool", "web/next"))

	require.NoError(t, f.sync("web"))
	require.Equal(t, []string{"192.0.2.20"}, ingressIPs(f.get("web")))
	require.Equal(t, []string{"192.0.2.20"}, f.held("pool", "web"))
	require.Empty(t, f.held("pool", "web/next"))
}

func TestServiceNeedsAPermittedAndReachableNetwork(t *testing.T) {
	t.Run("namespace is not allowed", func(t *testing.T) {
		n := lbExternalNetwork("public", "pool", "192.0.2.0/24", true)
		n.Spec.AllowedNamespaces.From = netv1.NamespacesFromSame
		f := newLbFixture(t, []*corev1.Service{servedService("web", 80, nil)}, n)

		require.NoError(t, f.sync("web"))

		require.Equal(t, reasonOvnLbSvcNetworkSelectionFailed, f.reason("web"))
	})

	t.Run("vpc is not attached", func(t *testing.T) {
		f := newLbFixture(t, []*corev1.Service{servedService("web", 80, nil)},
			lbExternalNetwork("public", "detached", "192.0.2.0/24", true))

		require.Error(t, f.sync("web"))

		require.Equal(t, reasonOvnLbSvcExternalNetworkNotReady, f.reason("web"))
		require.Empty(t, f.held("detached", "web"))
	})

	t.Run("vpc does not advertise", func(t *testing.T) {
		n := bgpExternalNetwork("public", "pool")
		n.Spec.Default = true
		f := newLbFixture(t, []*corev1.Service{servedService("web", 80, nil)}, n)

		require.Error(t, f.sync("web"))

		require.Equal(t, reasonOvnLbSvcDynamicRoutingNotReady, f.reason("web"))
	})

	t.Run("no address is left", func(t *testing.T) {
		f := newLbFixture(t, []*corev1.Service{servedService("web", 80, nil)},
			lbExternalNetwork("public", "pool", "192.0.2.0/24", true))

		require.Error(t, f.sync("web"))

		require.Equal(t, reasonOvnLbSvcAddressExhausted, f.reason("web"))
	})
}

func TestServicesShareAnAddress(t *testing.T) {
	shared := map[string]string{util.LoadBalancerSharedIPAnnotation: "k"}
	public := lbExternalNetwork("public", "pool", "192.0.2.0/24", true)

	t.Run("one claim that stays with the last user", func(t *testing.T) {
		a, b := servedService("a", 80, shared), servedService("b", 443, shared)
		f := newLbFixture(t, []*corev1.Service{a, b}, public)
		f.addresses.Add("pool", "192.0.2.10", "192.0.2.11")

		require.NoError(t, f.sync("a"))
		require.NoError(t, f.sync("b"))
		require.Equal(t, []string{"192.0.2.10"}, ingressIPs(f.get("b")))
		require.Equal(t, []string{"192.0.2.10"}, f.held("pool", "a"))
		require.Empty(t, f.held("pool", "b"))

		first := f.get("a")
		require.NoError(t, f.c.config.KubeClient.CoreV1().Services("default").Delete(t.Context(), "a", metav1.DeleteOptions{}))
		require.Eventually(t, func() bool {
			_, err := f.c.servicesLister.Services("default").Get("a")
			return err != nil
		}, 5*time.Second, 10*time.Millisecond)
		require.NoError(t, f.c.handleDelOvnLbSvc(newOvnLbSvcRelease(first, util.DefaultVpc)))

		require.Empty(t, f.held("pool", "a"))
		require.Equal(t, []string{"192.0.2.10"}, f.held("pool", "b"))
	})

	t.Run("not for the same port", func(t *testing.T) {
		f := newLbFixture(t, []*corev1.Service{servedService("a", 80, shared, "192.0.2.10"), servedService("b", 80, shared)}, public)

		require.Error(t, f.sync("b"))

		require.Equal(t, reasonOvnLbSvcPortConflict, f.reason("b"))
	})

	t.Run("not without the annotation", func(t *testing.T) {
		f := newLbFixture(t, []*corev1.Service{
			servedService("a", 80, nil, "192.0.2.10"),
			servedService("b", 443, map[string]string{util.LoadBalancerIPsAnnotation: "192.0.2.10"}),
		}, public)

		require.Error(t, f.sync("b"))

		require.Equal(t, reasonOvnLbSvcAllocationFailed, f.reason("b"))
	})
}

func TestServiceThatLosesTheClaimGivesTheAddressBack(t *testing.T) {
	svc := servedService("web", 80, map[string]string{util.RouterLBRuleVipsAnnotation: "192.0.2.10"}, "192.0.2.10")
	other := "example.com/other"
	svc.Spec.LoadBalancerClass = &other
	f := newLbFixture(t, []*corev1.Service{svc}, lbExternalNetwork("public", "pool", "192.0.2.0/24", true))
	f.hold("pool", serviceOwnerOf(svc).claimKey(), "192.0.2.10")
	f.hold("pool", serviceOwnerOf(svc).moveKey(), "192.0.2.20")

	require.NoError(t, f.sync("web"))

	require.Empty(t, f.held("pool", "web"))
	require.Empty(t, f.held("pool", "web/next"))
	require.Empty(t, ingressIPs(f.get("web")))
	require.NotContains(t, f.get("web").Annotations, util.RouterLBRuleVipsAnnotation)
}

func TestRestoreServiceClaims(t *testing.T) {
	foreign := servedService("metallb", 80, nil, "192.0.2.30")
	foreign.Status.Conditions = nil
	reader := externalNetworkClient(t,
		lbExternalNetwork("public", "pool", "192.0.2.0/24", true),
		servedService("spoofed", 80, map[string]string{util.RouterLBRuleVipsAnnotation: "192.0.2.20"}),
		servedService("b", 443, nil, "192.0.2.10"),
		servedService("a", 80, nil, "192.0.2.10"),
		servedService("web", 80, map[string]string{util.RouterLBRuleVipsAnnotation: "192.0.2.20"}, "192.0.2.11"),
		servedService("elsewhere", 80, nil, "203.0.113.1"),
		foreign,
	)

	claims, err := restoreServiceClaims(t.Context(), reader)

	require.NoError(t, err)
	require.Equal(t, []netapi.Claim{
		{Pool: "pool", Key: "Service/default/a/uid-a", Addresses: []string{"192.0.2.10"}},
		{Pool: "pool", Key: "Service/default/web/uid-web", Addresses: []string{"192.0.2.11"}},
	}, claims)
	require.NotEmpty(t, netapi.Restorers())
}

func TestServiceAddressesRequireAnExactAssignment(t *testing.T) {
	const ip = "192.0.2.10"
	for _, tc := range []struct {
		name, message, reason string
		status                metav1.ConditionStatus
	}{
		{"empty message", "", reasonOvnLbSvcAllocated, metav1.ConditionTrue},
		{"event instead of condition", "assigned ip 192.0.2.10 from pool old", reasonOvnLbSvcAllocated, metav1.ConditionTrue},
		{"address prefix", "assigned 192.0.2.100 from pool old", reasonOvnLbSvcAllocated, metav1.ConditionTrue},
		{"invalid address list", "assigned 192.0.2.10,garbage from pool old", reasonOvnLbSvcAllocated, metav1.ConditionTrue},
		{"invalid source", "assigned 192.0.2.10 from external network ", reasonOvnLbSvcAllocated, metav1.ConditionTrue},
		{"wrong reason", "assigned 192.0.2.10 from pool old", reasonOvnLbSvcAllocationFailed, metav1.ConditionTrue},
		{"false", "assigned 192.0.2.10 from pool old", reasonOvnLbSvcAllocated, metav1.ConditionFalse},
		{"unknown", "assigned 192.0.2.10 from pool old", reasonOvnLbSvcAllocated, metav1.ConditionUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := servedService("web", 80, map[string]string{util.RouterLBRuleVipsAnnotation: ip}, ip)
			svc.Status.Conditions[0] = metav1.Condition{Type: ovnLbSvcReadyCondition, Status: tc.status, Reason: tc.reason, Message: tc.message}
			require.Empty(t, serviceAddresses(svc))
			require.Empty(t, newOvnLbSvcRelease(svc, util.DefaultVpc).addresses)
		})
	}

	svc := servedService("web", 80, nil, ip, "2001:db8::1")
	svc.Status.Conditions[0].Message = "assigned 192.0.2.10,2001:0db8::1 from pool old"
	svc.Status.LoadBalancer.Ingress = append(svc.Status.LoadBalancer.Ingress, corev1.LoadBalancerIngress{IP: "192.0.2.11"})
	require.Equal(t, []string{ip, "2001:0db8::1"}, serviceAddresses(svc))
	setOvnLbSvcAllocation(svc, []string{ip}, svc.Generation)
	require.Equal(t, []string{ip}, serviceAddresses(svc))
	svc.UID = "replacement"
	require.Empty(t, serviceAddresses(svc), "a different UID cannot fall back to a stale Ready condition")
}

func TestRestoreServiceClaimsSharesOnlyProvenAddresses(t *testing.T) {
	network := lbExternalNetwork("public", "pool", "2001:db8::/64", true)
	first := servedService("b", 80, nil, "2001:db8::10")
	setOvnLbSvcAllocation(first, []string{"2001:db8::10"}, first.Generation)
	first.Status.Conditions[0].Status = metav1.ConditionFalse
	other := servedService("c", 443, nil, "2001:0db8::10")
	foreign := servedService("a", 8080, nil, "2001:db8::10")
	foreign.Status.Conditions[0].Status = metav1.ConditionFalse

	claims, err := restoreServiceClaims(t.Context(), externalNetworkClient(t, network, other, foreign, first))
	require.NoError(t, err)
	require.Equal(t, []netapi.Claim{{Pool: "pool", Key: serviceOwnerOf(first).claimKey(), Addresses: []string{"2001:db8::10"}}}, claims)
}
