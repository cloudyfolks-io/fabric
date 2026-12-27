package controller

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/netapitest"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

func (f *lbFixture) hold(pool, key string, addresses ...string) {
	f.t.Helper()
	_, err := f.addresses.Claim(f.t.Context(), netapi.Claim{Pool: pool, Key: key, Addresses: addresses})
	require.NoError(f.t, err)
}

func TestServiceFixedAddressReservations(t *testing.T) {
	n := lbExternalNetwork("public", "pool", "192.0.2.0/24", true)
	n.Spec.CIDRs = append(n.Spec.CIDRs, "2001:db8::/120")
	n.Spec.Gateways = []string{"192.0.2.1", "2001:db8::1"}
	n.Spec.ExcludeIPs = []string{"192.0.2.5", "192.0.2.20..192.0.2.30", "2001:db8::a", "2001:db8::20..2001:db8::30"}

	for _, ip := range []string{
		"192.0.2.0", "192.0.2.1", "192.0.2.255", "192.0.2.5", "::ffff:192.0.2.5",
		"192.0.2.20", "192.0.2.25", "192.0.2.30",
		"2001:db8::", "2001:0db8::1", "2001:0db8:0:0:0:0:0:A",
		"2001:db8::20", "2001:db8::2f", "2001:db8::30",
	} {
		t.Run(ip, func(t *testing.T) {
			var refusal *netapi.Refusal
			require.ErrorAs(t, netapi.CheckExternalAddress(n, ip), &refusal)
			require.Equal(t, netv1.ReasonAddressReserved, refusal.Reason)
			require.Contains(t, refusal.Message, ip)
		})
	}
	// Both ends of a range are excluded. IPv6 has no broadcast address.
	for _, ip := range []string{"192.0.2.19", "192.0.2.31", "2001:db8::1f", "2001:db8::31", "2001:db8::ff"} {
		require.NoError(t, netapi.CheckExternalAddress(n, ip), ip)
	}
}

func TestServiceRejectsExcludedAddressesBeforeClaim(t *testing.T) {
	n := lbExternalNetwork("public", "pool", "192.0.2.0/24", true)
	n.Spec.CIDRs = append(n.Spec.CIDRs, "2001:db8::/64")
	n.Spec.ExcludeIPs = []string{"192.0.2.20", "2001:db8::20..2001:db8::30"}

	t.Run("one family of a new request is excluded", func(t *testing.T) {
		svc := servedService("web", 80, map[string]string{util.LoadBalancerIPsAnnotation: "192.0.2.10,2001:db8::2a"})
		f := newLbFixture(t, []*corev1.Service{svc}, n)

		require.ErrorContains(t, f.sync("web"), "2001:db8::2a")

		require.Equal(t, reasonOvnLbSvcAllocationFailed, f.reason("web"))
		require.Empty(t, f.held("pool", "web"))
		require.Empty(t, ingressIPs(f.get("web")))
		require.NotContains(t, f.get("web").Annotations, util.RouterLBRuleVipsAnnotation)
	})

	t.Run("a refused move keeps the old claim and frontend", func(t *testing.T) {
		svc := servedService("web", 80, map[string]string{
			util.LoadBalancerIPsAnnotation:  "192.0.2.20",
			util.RouterLBRuleVipsAnnotation: "192.0.2.10",
		}, "192.0.2.10")
		f := newLbFixture(t, []*corev1.Service{svc}, n)
		f.hold("pool", serviceOwnerOf(svc).claimKey(), "192.0.2.10")

		require.ErrorContains(t, f.sync("web"), "192.0.2.20")

		require.Equal(t, reasonOvnLbSvcAllocationFailed, f.reason("web"))
		require.Equal(t, []string{"192.0.2.10"}, f.held("pool", "web"))
		require.Empty(t, f.held("pool", "web/next"))
		require.Equal(t, []string{"192.0.2.10"}, ingressIPs(f.get("web")))
		require.Equal(t, "192.0.2.10", f.get("web").Annotations[util.RouterLBRuleVipsAnnotation])
	})

	t.Run("an existing holder keeps its address but a new service cannot join it", func(t *testing.T) {
		old := servedService("old", 80, map[string]string{
			util.LoadBalancerSharedIPAnnotation: "shared",
			util.LoadBalancerIPsAnnotation:      "2001:0db8::2A",
		}, "2001:db8::2a")
		joining := servedService("new", 443, map[string]string{util.LoadBalancerSharedIPAnnotation: "shared"})
		f := newLbFixture(t, []*corev1.Service{old, joining}, n)

		require.NoError(t, f.sync("old"))
		require.ErrorContains(t, f.sync("new"), "2001:db8::2a")

		require.Equal(t, reasonOvnLbSvcAllocated, f.reason("old"))
		require.Equal(t, []string{"2001:db8::2a"}, f.held("pool", "old"))
		require.Empty(t, f.held("pool", "new"))
		require.Empty(t, ingressIPs(f.get("new")))
	})
}

func TestServiceWithoutAClaimKeepsItsAddress(t *testing.T) {
	public := lbExternalNetwork("public", "pool", "192.0.2.0/24", true)

	for name, port := range map[string]int32{"other port": 443, "same port": 80} {
		t.Run("a new service gets another address, "+name, func(t *testing.T) {
			f := newLbFixture(t, []*corev1.Service{servedService("old", 80, nil, "192.0.2.10"), servedService("anew", port, nil)}, public)
			f.addresses.Add("pool", "192.0.2.10", "192.0.2.11")

			require.NoError(t, f.sync("anew"))
			require.NoError(t, f.sync("old"))

			require.Equal(t, []string{"192.0.2.11"}, ingressIPs(f.get("anew")))
			require.Equal(t, []string{"192.0.2.10"}, ingressIPs(f.get("old")))
			require.Equal(t, []string{"192.0.2.10"}, f.held("pool", "old"))
		})
	}

	t.Run("two services with one address are not renumbered", func(t *testing.T) {
		f := newLbFixture(t, []*corev1.Service{servedService("a", 80, nil, "192.0.2.10"), servedService("b", 443, nil, "192.0.2.10")}, public)
		f.addresses.Add("pool", "192.0.2.11")

		require.Error(t, f.sync("b"))

		require.Equal(t, []string{"192.0.2.10"}, ingressIPs(f.get("b")))
		require.Equal(t, reasonOvnLbSvcAllocationFailed, f.reason("b"))
	})

	t.Run("a new address of a served service is given back", func(t *testing.T) {
		f := newLbFixture(t, []*corev1.Service{servedService("old", 80, nil, "192.0.2.10", "192.0.2.11"), servedService("anew", 80, nil)}, public)
		f.hold("pool", "ElasticIP/x/y", "192.0.2.11")
		f.addresses.Add("pool", "192.0.2.10")

		require.Error(t, f.sync("anew"))

		require.Empty(t, ingressIPs(f.get("anew")))
		require.Empty(t, f.held("pool", "anew"))
	})
}

func TestServiceAnnotationAloneNeverHoldsAnAddress(t *testing.T) {
	n := lbExternalNetwork("public", "pool", "192.0.2.0/24", true)
	n.Spec.ExcludeIPs = []string{"192.0.2.20"}
	for _, shared := range []string{"", "shared"} {
		t.Run("sharing key "+shared, func(t *testing.T) {
			spoof := servedService("spoof", 80, map[string]string{
				util.LoadBalancerIPsAnnotation: "192.0.2.20", util.RouterLBRuleVipsAnnotation: "192.0.2.20,192.0.2.10",
				util.LoadBalancerSharedIPAnnotation: shared,
			})
			other := servedService("other", 443, map[string]string{util.LoadBalancerSharedIPAnnotation: shared})
			f := newLbFixture(t, []*corev1.Service{spoof, other}, n)
			f.addresses.Add("pool", "192.0.2.10")

			require.ErrorContains(t, f.sync("spoof"), "192.0.2.20")
			require.NoError(t, f.sync("other"))
			require.Empty(t, f.held("pool", "spoof"))
			require.Equal(t, []string{"192.0.2.10"}, f.held("pool", "other"))

			// A forged mirror cannot acquire the last user's address on deletion either.
			release := newOvnLbSvcRelease(f.get("other"), util.DefaultVpc)
			require.NoError(t, f.c.config.KubeClient.CoreV1().Services("default").Delete(t.Context(), "other", metav1.DeleteOptions{}))
			require.NoError(t, f.c.handleDelOvnLbSvc(release))
			require.Empty(t, f.held("pool", "other"))
			require.Empty(t, f.held("pool", "spoof"))
		})
	}
}

func TestServiceThatCannotMoveKeepsItsAddress(t *testing.T) {
	public := lbExternalNetwork("public", "pool", "192.0.2.0/24", true)
	wants := func(ip string) map[string]string { return map[string]string{util.LoadBalancerIPsAnnotation: ip} }

	t.Run("requested address is taken", func(t *testing.T) {
		f := newLbFixture(t, []*corev1.Service{servedService("web", 80, wants("192.0.2.20"), "192.0.2.10")}, public)
		f.hold("pool", f.owners["web"].claimKey(), "192.0.2.10")
		f.hold("pool", "ElasticIP/x/y", "192.0.2.20")

		for range 2 {
			require.Error(t, f.sync("web"))
		}

		require.Equal(t, []string{"192.0.2.10"}, ingressIPs(f.get("web")))
		require.Equal(t, []string{"192.0.2.10"}, f.held("pool", "web"))
		require.Equal(t, reasonOvnLbSvcAllocationFailed, f.reason("web"))
	})

	t.Run("the other network is full", func(t *testing.T) {
		f := newLbFixture(t, []*corev1.Service{servedService("web", 80, map[string]string{util.LoadBalancerPoolAnnotation: "full"}, "192.0.2.10")},
			public, lbExternalNetwork("full", "pool-full", "203.0.113.0/24", false))

		require.Error(t, f.sync("web"))

		require.Equal(t, []string{"192.0.2.10"}, ingressIPs(f.get("web")))
		require.Equal(t, reasonOvnLbSvcAddressExhausted, f.reason("web"))
	})

	t.Run("a sharing service has another address", func(t *testing.T) {
		shared := map[string]string{util.LoadBalancerSharedIPAnnotation: "k"}
		moving := map[string]string{util.LoadBalancerSharedIPAnnotation: "k", util.LoadBalancerIPsAnnotation: "192.0.2.20"}
		f := newLbFixture(t, []*corev1.Service{servedService("a", 80, shared, "192.0.2.10"), servedService("b", 443, moving, "192.0.2.10")}, public)

		require.Error(t, f.sync("b"))

		require.Equal(t, []string{"192.0.2.10"}, ingressIPs(f.get("b")))
		require.Equal(t, reasonOvnLbSvcPortConflict, f.reason("b"))
	})
}

func TestServiceOnASharedServicesNetwork(t *testing.T) {
	services := lbExternalNetwork("services", "services", "100.66.0.0/24", true)
	services.Spec.Purpose = netv1.PurposeSharedServices
	services.Spec.ServiceSelector = nil
	services.Spec.ExcludeIPs = []string{"100.66.0.10"}
	pool := func(name string) map[string]string {
		return map[string]string{util.LoadBalancerPoolAnnotation: name}
	}

	for name, annotations := range map[string]map[string]string{
		"named":              pool("services"),
		"by its address":     nil,
		"under the old pool": pool("services-plane"),
	} {
		t.Run(name, func(t *testing.T) {
			f := newLbFixture(t, []*corev1.Service{servedService("web", 80, annotations, "100.66.0.10")}, services)

			require.NoError(t, f.sync("web"))

			require.Equal(t, []string{"100.66.0.10"}, f.held("services", "web"))
			require.Equal(t, reasonOvnLbSvcAllocated, f.reason("web"))
		})
	}

	t.Run("claim is restored", func(t *testing.T) {
		claims, err := restoreServiceClaims(t.Context(), externalNetworkClient(t, services, servedService("web", 80, pool("services-plane"), "100.66.0.10")))

		require.NoError(t, err)
		require.Equal(t, []netapi.Claim{{Pool: "services", Key: "Service/default/web/uid-web", Addresses: []string{"100.66.0.10"}}}, claims)
	})

	t.Run("foreign ingress cannot select the old pool", func(t *testing.T) {
		svc := servedService("web", 80, pool("services-plane"))
		svc.Spec.LoadBalancerClass = nil
		svc.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{IP: "100.66.0.10"}}
		f := newLbFixture(t, []*corev1.Service{svc}, services)
		f.c.config.DefaultLoadBalancerClass = true
		for range 2 {
			require.NoError(t, f.sync("web"))
			require.Equal(t, reasonOvnLbSvcNetworkSelectionFailed, f.reason("web"))
		}
		require.Empty(t, f.held("services", "web"))
	})

	t.Run("not the default of a service", func(t *testing.T) {
		f := newLbFixture(t, []*corev1.Service{servedService("web", 80, nil)}, services)
		f.addresses.Add("services", "100.66.0.20")

		require.NoError(t, f.sync("web"))

		require.Empty(t, ingressIPs(f.get("web")))
		require.Equal(t, reasonOvnLbSvcNetworkSelectionFailed, f.reason("web"))
	})
}

func TestServiceIsRetriedWhenTheNamespaceCannotBeRead(t *testing.T) {
	network := lbExternalNetwork("public", "pool", "192.0.2.0/24", true)
	network.Spec.AllowedNamespaces = netv1.AllowedNamespaces{From: netv1.NamespacesFromSelector, Selector: &metav1.LabelSelector{}}
	f := newLbFixture(t, []*corev1.Service{servedService("web", 80, nil)}, network)
	f.c.externalNetworks = interceptor.NewClient(f.c.externalNetworks.(ctrlclient.WithWatch), interceptor.Funcs{
		Get: func(context.Context, ctrlclient.WithWatch, ctrlclient.ObjectKey, ctrlclient.Object, ...ctrlclient.GetOption) error {
			return errors.New("no answer")
		},
	})

	require.ErrorContains(t, f.sync("web"), "no answer")

	require.Empty(t, f.get("web").Status.Conditions)
}

func TestNamespaceLabelsRequeueServices(t *testing.T) {
	api := netapitest.Start(t)
	f := newLbFixture(t, []*corev1.Service{servedService("web", 80, nil)})
	f.c.config.KubeRestConfig = api.Config
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default"}}
	require.NoError(t, ctrlclient.IgnoreAlreadyExists(api.Client.Create(ctx, namespace)))
	require.NoError(t, f.c.startExternalNetworkSource(ctx))
	require.Zero(t, f.c.addOrUpdateOvnLbSvcQueue.Len())

	require.NoError(t, api.Client.Patch(ctx, namespace, ctrlclient.RawPatch("application/merge-patch+json", []byte(`{"metadata":{"labels":{"tier":"edge"}}}`))))

	require.Eventually(t, func() bool { return f.c.addOrUpdateOvnLbSvcQueue.Len() == 1 }, 10*time.Second, 20*time.Millisecond)
}
