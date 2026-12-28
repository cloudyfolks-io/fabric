package egressgateway_test

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	netaddresses "github.com/cloudyfolks-io/fabric/pkg/netapi/addresses"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/egressgateway"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/netapitest"
)

func TestMain(m *testing.M) { netapitest.Main(m) }

const (
	waitFor = 10 * time.Second
	tick    = 50 * time.Millisecond
)

// fixture is one EgressGateway and what it needs. Cluster objects and the label of the
// namespaces it serves are named after the test.
type fixture struct {
	*netapitest.Fixture
	api       *netapitest.API
	name      string
	router    string
	external  *netv1.ExternalNetwork
	via       *netv1.ExternalNetwork
	gateway   *netv1.EgressGateway
	addresses []netip.Addr
}

// The tests of a package share one control plane, also when they are repeated.
var runs atomic.Int32

func newFixture(t *testing.T, name string) *fixture {
	t.Helper()
	name = fmt.Sprintf("%s-%d", name, runs.Add(1))
	f := &fixture{Fixture: netapitest.NewDeps(t), api: netapitest.Start(t), name: name, router: "egw." + name}
	f.external = netapitest.ExternalNetwork(name+"-public", "p", "192.0.2.0/24", "192.0.2.1")
	f.via = netapitest.ExternalNetwork(name+"-services", "p", "100.66.0.0/16", "100.66.0.1")
	f.via.Spec.Purpose = netv1.PurposeSharedServices
	f.via.Spec.SharedServices = &netv1.SharedServices{IdentityRange: "100.66.1.0/24"}
	f.gateway = netapitest.EgressGateway(name, f.external.Name, f.via.Name, "192.0.2.10")
	f.gateway.Spec.Addresses = []string{"192.0.2.10", "192.0.2.11"}
	f.gateway.Spec.NetworkSelector = &metav1.LabelSelector{MatchLabels: map[string]string{"egress": name}}
	f.addresses = []netip.Addr{netip.MustParseAddr("192.0.2.10"), netip.MustParseAddr("192.0.2.11")}
	f.Router.SetAddresses(netip.MustParseAddr("100.66.0.2"))
	// The fake of RouterPorts makes no router.
	require.NoError(t, f.OVN.CreateLogicalRouter(f.router))
	// The next manager must not find the gateways of this test: its IPAM restored nothing,
	// so it can give two of them one address. Runs after the manager has stopped.
	t.Cleanup(func() {
		gateways := &netv1.EgressGatewayList{}
		require.NoError(t, f.api.Client.List(context.Background(), gateways))
		for _, g := range gateways.Items {
			g.Finalizers = nil
			require.NoError(t, f.api.Client.Update(context.Background(), &g))
			require.NoError(t, client.IgnoreNotFound(f.api.Client.Delete(context.Background(), &g)))
		}
	})
	return f
}

// networks creates the ExternalNetworks and reports them as programmed.
func (f *fixture) networks(t *testing.T) {
	t.Helper()
	for _, n := range []*netv1.ExternalNetwork{f.external, f.via} {
		f.api.Create(t, n)
		// The record of an adopted ExternalNetwork has a name of its own.
		n.Status.OVNName = n.Name + ".rec"
		require.NoError(t, f.api.Client.Status().Update(context.Background(), n))
	}
}

func (f *fixture) owner() netapi.Owner {
	return netapi.Owner{Kind: "EgressGateway", Name: f.name, UID: f.gateway.UID}
}

func (f *fixture) condition(t *testing.T, conditionType string, status metav1.ConditionStatus, reason string) {
	t.Helper()
	f.api.Eventually(t, f.gateway, func() bool {
		c := meta.FindStatusCondition(f.gateway.Status.Conditions, conditionType)
		return c != nil && c.Status == status && c.Reason == reason && c.ObservedGeneration == f.gateway.Generation
	})
}

func (f *fixture) claimKey(address string) string {
	return "EgressGateway//" + f.name + "/" + address
}

// network creates a Network that the gateway selects, with its identity on the shared network.
func (f *fixture) network(t *testing.T, change func(*netv1.Network)) *netv1.Network {
	t.Helper()
	ns := f.api.Namespace(t)
	namespace := &corev1.Namespace{}
	require.NoError(t, f.api.Client.Get(context.Background(), client.ObjectKey{Name: ns}, namespace))
	namespace.Labels["egress"] = f.name
	require.NoError(t, f.api.Client.Update(context.Background(), namespace))

	n := netapitest.Network(ns, "n", "10.0.0.0/16")
	f.api.Create(t, n)
	n.Status.SharedServices = []netv1.SharedServicesAttachment{{ExternalNetwork: f.via.Name, Identity: "100.66.1.5"}}
	if change != nil {
		change(n)
		status := n.Status
		require.NoError(t, f.api.Client.Update(context.Background(), n))
		n.Status = status
	}
	require.NoError(t, f.api.Client.Status().Update(context.Background(), n))
	return n
}

func (f *fixture) parts(t *testing.T, n *netv1.Network) netapi.RouterParts {
	t.Helper()
	all := netapi.Contributions()
	i := slices.IndexFunc(all, func(c netapi.Contribution) bool { return c.Name == "egressgateway" })
	require.GreaterOrEqual(t, i, 0, "no contributor")
	parts, err := all[i].Parts(context.Background(), f.api.Client, n)
	require.NoError(t, err)
	return parts
}

func TestEgressGatewayProgramsTheRouter(t *testing.T) {
	f := newFixture(t, "program")
	f.networks(t)
	f.api.Create(t, f.gateway)
	f.api.Run(t, f.Deps, egressgateway.Setup)

	f.condition(t, netv1.ConditionReady, metav1.ConditionTrue, netv1.ReasonReady)
	require.Equal(t, "100.66.0.2", f.gateway.Status.RouterAddress)
	require.Contains(t, f.gateway.Finalizers, netv1.Finalizer)

	owner, ok := f.Router.Router(f.router)
	require.True(t, ok)
	require.Equal(t, f.owner(), owner)
	require.True(t, f.Router.Attached(f.router, f.external.Status.OVNName))
	require.True(t, f.Router.Attached(f.router, f.via.Status.OVNName))
	for _, a := range f.addresses {
		require.Equal(t, f.router, f.Router.AnnouncedBy(a))
		held, ok := f.Addresses.Held(f.external.Status.OVNName, f.claimKey(a.String()))
		require.True(t, ok)
		require.Equal(t, []string{a.String()}, held.Addresses)
	}

	rows, ok := f.Program.Of(f.owner())
	require.True(t, ok)
	require.Len(t, rows.NATs, 4)
	require.Equal(t, netapi.NAT{Router: f.router, Type: "snat", ExternalIP: "192.0.2.11", LogicalIP: "100.66.1.64/26", ExternalNetwork: f.external.Status.OVNName}, rows.NATs[1])

	ids := f.owner().ExternalIDs(netapi.WriterEgress)
	routes, err := f.OVN.ListLogicalRouterStaticRoutes(f.router, nil, nil, "", ids)
	require.NoError(t, err)
	require.Len(t, routes, 1)
	require.Equal(t, "192.0.2.1", routes[0].Nexthop)
	policies, err := f.OVN.ListLogicalRouterPolicies(f.router, -1, ids, false)
	require.NoError(t, err)
	require.Len(t, policies, 1)
	require.Equal(t, "ip4.src == 100.66.1.0/24 && tcp.dst == {25}", policies[0].Match)

	// A smaller pool releases what it no longer has.
	require.NoError(t, f.api.Client.Get(context.Background(), client.ObjectKeyFromObject(f.gateway), f.gateway))
	f.gateway.Spec.Addresses = []string{"192.0.2.10"}
	require.NoError(t, f.api.Client.Update(context.Background(), f.gateway))
	require.Eventually(t, func() bool {
		_, held := f.Addresses.Held(f.external.Status.OVNName, f.claimKey("192.0.2.11"))
		rows, _ := f.Program.Of(f.owner())
		return !held && len(rows.NATs) == 4 && rows.NATs[1].ExternalIP == "192.0.2.10"
	}, waitFor, tick)

	require.NoError(t, f.api.Client.Delete(context.Background(), f.gateway))
	require.Eventually(t, func() bool {
		return k8serrors.IsNotFound(f.api.Client.Get(context.Background(), client.ObjectKeyFromObject(f.gateway), &netv1.EgressGateway{}))
	}, waitFor, tick)
	_, programmed := f.Program.Of(f.owner())
	require.False(t, programmed)
	_, exists := f.Router.Router(f.router)
	require.False(t, exists)
	require.False(t, f.Router.Attached(f.router, f.external.Status.OVNName))
	require.False(t, f.Router.Attached(f.router, f.via.Status.OVNName))
	_, held := f.Addresses.Held(f.external.Status.OVNName, f.claimKey("192.0.2.10"))
	require.False(t, held)
}

func TestEgressGatewayRefuses(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*testing.T, *fixture)
		reason string
	}{
		"reserved-transit": {func(t *testing.T, f *fixture) {
			t.Setenv("FABRIC_HANDOFF_TRANSIT_SWITCH", f.external.Status.OVNName)
		}, netv1.ReasonNotPermitted},
		"address-outside": {func(_ *testing.T, f *fixture) { f.gateway.Spec.Addresses = []string{"198.51.100.1"} }, netv1.ReasonAddressInUse},
		"address-gateway": {func(_ *testing.T, f *fixture) { f.gateway.Spec.Addresses = []string{"192.0.2.1"} }, netv1.ReasonAddressReserved},
		"address-held": {func(t *testing.T, f *fixture) {
			_, err := f.Addresses.Claim(context.Background(), netapi.Claim{Pool: f.external.Status.OVNName, Key: "ElasticIP/a/b", Addresses: []string{"192.0.2.11"}})
			require.NoError(t, err)
		}, netv1.ReasonAddressInUse},
		"via-not-shared": {func(_ *testing.T, f *fixture) { f.gateway.Spec.ViaRef.Name = f.external.Name }, netv1.ReasonNoSharedServices},
		"no-external":    {func(_ *testing.T, f *fixture) { f.gateway.Spec.ExternalNetworkRef.Name = "nothing" }, netv1.ReasonRefNotFound},
		"block-size":     {func(_ *testing.T, f *fixture) { f.gateway.Spec.PortBlockPrefix = 16 }, netv1.ReasonInvalid},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, name)
			f.networks(t)
			tc.change(t, f)
			f.api.Create(t, f.gateway)
			f.api.Run(t, f.Deps, egressgateway.Setup)

			f.condition(t, netv1.ConditionAccepted, metav1.ConditionFalse, tc.reason)
			require.Empty(t, f.gateway.Status.RouterAddress)
			_, programmed := f.Program.Of(f.owner())
			require.False(t, programmed)
			_, exists := f.Router.Router(f.router)
			require.False(t, exists)
			_, held := f.Addresses.Held(f.external.Status.OVNName, f.claimKey("192.0.2.10"))
			require.False(t, held, "a refused gateway holds no address")
		})
	}
}

func TestEgressGatewayDryRun(t *testing.T) {
	f := newFixture(t, "dry")
	cfg := netapi.DefaultConfig()
	cfg.DryRun = true
	f.SetConfig(cfg)
	f.networks(t)
	f.api.Create(t, f.gateway)
	f.api.Run(t, f.Deps, egressgateway.Setup)

	f.condition(t, netv1.ConditionReady, metav1.ConditionFalse, netv1.ReasonNotProgrammed)
	_, exists := f.Router.Router(f.router)
	require.False(t, exists)
	_, programmed := f.Program.Of(f.owner())
	require.False(t, programmed)
	_, held := f.Addresses.Held(f.external.Status.OVNName, f.claimKey("192.0.2.10"))
	require.False(t, held)
}

func TestEgressGatewayServesNetworks(t *testing.T) {
	f := newFixture(t, "serve")
	f.networks(t)
	plain := f.network(t, nil)
	attached := f.network(t, func(n *netv1.Network) { n.Spec.ExternalNetworkRefs = []netv1.LocalRef{{Name: f.external.Name}} })
	private := f.network(t, func(n *netv1.Network) { n.Spec.InternetAccess = netv1.InternetAccessPrivate })
	dedicated := f.network(t, func(n *netv1.Network) { n.Status.DedicatedSources = []string{"10.0.0.0/16"} })
	stranger := f.network(t, func(n *netv1.Network) { n.Status.SharedServices = nil })
	f.api.Create(t, f.gateway)
	f.api.Run(t, f.Deps, egressgateway.Setup)

	f.api.Eventually(t, f.gateway, func() bool { return f.gateway.Status.Networks == 2 })

	parts := f.parts(t, plain)
	require.Equal(t, netv1.EgressShared, parts.Egress)
	require.Equal(t, []fabricv1.StaticRoute{{Policy: fabricv1.PolicyDst, CIDR: "0.0.0.0/0", NextHopIP: "100.66.0.2"}}, parts.StaticRoutes)
	require.Len(t, parts.PolicyRoutes, 1)
	require.Equal(t, "100.66.0.2", parts.PolicyRoutes[0].NextHopIP)
	require.Empty(t, f.parts(t, attached).StaticRoutes, "a Network on an ExternalNetwork has its own default route")
	require.Len(t, f.parts(t, attached).PolicyRoutes, 1)
	for _, n := range []*netv1.Network{private, dedicated, stranger} {
		require.Equal(t, netapi.RouterParts{}, f.parts(t, n))
	}

	// The older gateway keeps the Networks.
	younger := netapitest.EgressGateway(f.name+"-younger", f.external.Name, f.via.Name, "192.0.2.20")
	younger.Spec.NetworkSelector = f.gateway.Spec.NetworkSelector
	require.NoError(t, f.OVN.CreateLogicalRouter(f.router+"-younger"))
	// Creation times count whole seconds.
	time.Sleep(1100 * time.Millisecond)
	f.api.Create(t, younger)
	f.api.Eventually(t, younger, func() bool {
		c := meta.FindStatusCondition(younger.Status.Conditions, netv1.ConditionReady)
		return c != nil && c.Status == metav1.ConditionTrue && c.Message != ""
	})
	require.Zero(t, younger.Status.Networks)

	require.NoError(t, f.api.Client.Delete(context.Background(), f.gateway))
	require.Eventually(t, func() bool {
		return f.api.Client.Get(context.Background(), client.ObjectKeyFromObject(f.gateway), &netv1.EgressGateway{}) != nil
	}, waitFor, tick)
	f.api.Eventually(t, younger, func() bool { return younger.Status.Networks == 2 })
}

func TestEgressGatewayClaimsAreRestored(t *testing.T) {
	f := newFixture(t, "restore")
	f.networks(t)
	f.api.Create(t, f.gateway)
	f.api.Run(t, f.Deps, egressgateway.Setup)
	f.condition(t, netv1.ConditionReady, metav1.ConditionTrue, netv1.ReasonReady)

	var claims []netapi.Claim
	for _, restore := range netapi.Restorers() {
		got, err := restore(context.Background(), f.api.Client)
		require.NoError(t, err)
		claims = append(claims, got...)
	}
	for _, a := range []string{"192.0.2.10", "192.0.2.11"} {
		require.Contains(t, claims, netapi.Claim{Pool: f.external.Status.OVNName, Key: f.claimKey(a), Addresses: []string{a}})
	}
}

// restored is what IPAM holds after a restart of the controller.
func (f *fixture) restored(t *testing.T) []string {
	t.Helper()
	a := &netapitest.Addresses{}
	require.NoError(t, netaddresses.Restore(context.Background(), f.api.Client, a, netapi.Restorers()))
	var held []string
	for _, address := range []string{"192.0.2.10", "192.0.2.11"} {
		if _, ok := a.Held(f.external.Status.OVNName, f.claimKey(address)); ok {
			held = append(held, address)
		}
	}
	return held
}

func (f *fixture) setAddresses(t *testing.T, addresses ...string) {
	t.Helper()
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		require.NoError(c, f.api.Client.Get(context.Background(), client.ObjectKeyFromObject(f.gateway), f.gateway))
		f.gateway.Spec.Addresses = addresses
		require.NoError(c, f.api.Client.Update(context.Background(), f.gateway))
	}, waitFor, tick)
}

func (f *fixture) held(address string) bool {
	_, ok := f.Addresses.Held(f.external.Status.OVNName, f.claimKey(address))
	return ok
}

// A dry run accepts two gateways with one address. A restart must survive that.
func TestEgressGatewayDryRunLeavesNoClaimToRestore(t *testing.T) {
	f := newFixture(t, "dry-conflict")
	cfg := netapi.DefaultConfig()
	cfg.DryRun = true
	f.SetConfig(cfg)
	f.networks(t)
	other := netapitest.EgressGateway(f.name+"-other", f.external.Name, f.via.Name, "192.0.2.10")
	f.api.Create(t, f.gateway)
	f.api.Create(t, other)
	f.api.Run(t, f.Deps, egressgateway.Setup)

	f.condition(t, netv1.ConditionAccepted, metav1.ConditionTrue, netv1.ReasonAccepted)
	f.api.Eventually(t, other, func() bool { return meta.IsStatusConditionTrue(other.Status.Conditions, netv1.ConditionAccepted) })
	require.Empty(t, f.restored(t))
}

func TestEgressGatewayRefusedChangeKeepsItsClaims(t *testing.T) {
	f := newFixture(t, "refused-change")
	f.networks(t)
	f.api.Create(t, f.gateway)
	f.api.Run(t, f.Deps, egressgateway.Setup)
	f.condition(t, netv1.ConditionReady, metav1.ConditionTrue, netv1.ReasonReady)

	f.setAddresses(t, "192.0.2.10", "198.51.100.1")
	f.condition(t, netv1.ConditionAccepted, metav1.ConditionFalse, netv1.ReasonAddressInUse)
	require.Equal(t, []string{"192.0.2.10", "192.0.2.11"}, f.restored(t))
}

func TestEgressGatewayKeepsADroppedAddressWhileTheNATUsesIt(t *testing.T) {
	f := newFixture(t, "drop")
	f.networks(t)
	f.api.Create(t, f.gateway)
	f.api.Run(t, f.Deps, egressgateway.Setup)
	f.condition(t, netv1.ConditionReady, metav1.ConditionTrue, netv1.ReasonReady)

	f.Program.Fail(errors.New("northbound down"))
	f.setAddresses(t, "192.0.2.10")
	f.condition(t, netv1.ConditionReady, metav1.ConditionFalse, netv1.ReasonNotProgrammed)
	require.True(t, f.held("192.0.2.11"))
	require.Equal(t, []string{"192.0.2.10", "192.0.2.11"}, f.restored(t))

	f.Program.Fail(nil)
	f.api.Eventually(t, f.gateway, func() bool { return slices.Equal([]string{"192.0.2.10"}, f.gateway.Status.Addresses) })
	require.Eventually(t, func() bool { return !f.held("192.0.2.11") }, waitFor, tick)
}

func TestEgressGatewayTriesARefusedAddressAgain(t *testing.T) {
	f := newFixture(t, "retry")
	f.networks(t)
	_, err := f.Addresses.Claim(context.Background(), netapi.Claim{Pool: f.external.Status.OVNName, Key: "ElasticIP/a/b", Addresses: []string{"192.0.2.11"}})
	require.NoError(t, err)
	retry := *egressgateway.ClaimRetry
	*egressgateway.ClaimRetry = 200 * time.Millisecond
	// Registered before the manager starts, so it runs after the manager has stopped.
	t.Cleanup(func() { *egressgateway.ClaimRetry = retry })
	f.api.Create(t, f.gateway)
	f.api.Run(t, f.Deps, egressgateway.Setup)
	f.condition(t, netv1.ConditionAccepted, metav1.ConditionFalse, netv1.ReasonAddressInUse)

	// No watched object changes.
	f.Addresses.Release(f.external.Status.OVNName, "ElasticIP/a/b")
	f.condition(t, netv1.ConditionReady, metav1.ConditionTrue, netv1.ReasonReady)
}

func TestEgressGatewayDryRunKeepsAHalfProgrammedGateway(t *testing.T) {
	f := newFixture(t, "half")
	f.networks(t)
	f.Program.Fail(errors.New("northbound down"))
	f.api.Create(t, f.gateway)
	f.api.Run(t, f.Deps, egressgateway.Setup)
	f.condition(t, netv1.ConditionReady, metav1.ConditionFalse, netv1.ReasonNotProgrammed)
	require.Empty(t, f.gateway.Status.RouterAddress)

	cfg := netapi.DefaultConfig()
	cfg.DryRun = true
	f.SetConfig(cfg)
	f.Program.Fail(nil)
	require.NoError(t, f.api.Client.Delete(context.Background(), f.gateway))
	gone := func() bool {
		return k8serrors.IsNotFound(f.api.Client.Get(context.Background(), client.ObjectKeyFromObject(f.gateway), &netv1.EgressGateway{}))
	}
	require.Never(t, gone, 2*time.Second, tick)
	_, exists := f.Router.Router(f.router)
	require.True(t, exists)

	f.SetConfig(netapi.DefaultConfig())
	// A change of a watched object, so that the test does not wait for the retry.
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: f.api.Namespace(t)}}
	require.NoError(t, f.api.Client.Patch(context.Background(), namespace, client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"labels":{"poke":"1"}}}`))))
	require.Eventually(t, gone, waitFor, tick)
	_, exists = f.Router.Router(f.router)
	require.False(t, exists)
	require.False(t, f.held("192.0.2.10"))
}
