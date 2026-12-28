package internetgateway_test

import (
	"context"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/internetgateway"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/netapitest"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/program"
)

func TestMain(m *testing.M) { netapitest.Main(m) }

// world is a Network "net" with the router "<ns>-net" on one ExternalNetwork.
type world struct {
	t        *testing.T
	api      *netapitest.API
	f        *netapitest.Fixture
	ns       string
	router   string
	external string
	refusing *refusing
}

// refusing refuses to write the NAT rows of one external address.
type refusing struct {
	netapi.Programmer
	address atomic.Value
}

func (r *refusing) ApplyNATs(ctx context.Context, o netapi.Owner, plan netapi.NATPlan) error {
	if slices.ContainsFunc(plan.Wanted, func(n netapi.NAT) bool { return n.ExternalIP == r.address.Load() }) {
		return &netapi.Refusal{Reason: netv1.ReasonAddressInUse, Message: "taken"}
	}
	return r.Programmer.ApplyNATs(ctx, o, plan)
}

func newWorld(t *testing.T) *world {
	t.Helper()
	api := netapitest.Start(t)
	ns := api.Namespace(t)
	w := &world{t: t, api: api, f: netapitest.NewDeps(t), ns: ns, router: ns + "-net", external: ns + "-ext"}
	require.NoError(t, w.f.OVN.CreateLogicalRouter(w.router))

	external := netapitest.ExternalNetwork(w.external, "p", "192.0.2.0/24", "192.0.2.1")
	api.Create(t, external)
	external.Status.OVNName = w.external
	w.status(external)
	w.refusing = &refusing{Programmer: w.f.Program}
	w.f.Deps.Program = w.refusing
	api.Run(t, w.f.Deps, internetgateway.Setup)
	return w
}

func (w *world) status(obj client.Object) {
	w.t.Helper()
	require.NoError(w.t, w.api.Client.Status().Update(context.Background(), obj))
}

func (w *world) attach() {
	w.t.Helper()
	require.NoError(w.t, w.f.OVN.CreateLogicalRouterPort(w.router, w.router+"-"+w.external, "00:00:5e:00:53:01", []string{"192.0.2.2/24"}))
}

func (w *world) network(cidrs ...string) *netv1.Network {
	w.t.Helper()
	network := netapitest.Network(w.ns, "net", cidrs...)
	w.api.Create(w.t, network)
	network.Status.OVNName = w.router
	network.Status.AcceptedCIDRs = slices.Clone(cidrs)
	w.status(network)
	return network
}

func (w *world) subnet(name, cidr string) *netv1.Subnet {
	w.t.Helper()
	subnet := netapitest.Subnet(w.ns, name, "net", cidr)
	w.api.Create(w.t, subnet)
	subnet.Status.OVNName = w.ns + "-" + name
	w.status(subnet)
	return subnet
}

func (w *world) elasticIP(name, address string) *netv1.ElasticIP {
	w.t.Helper()
	eip := netapitest.ElasticIP(w.ns, name)
	w.api.Create(w.t, eip)
	w.claim(eip, address)
	return eip
}

func (w *world) claim(eip *netv1.ElasticIP, address string) {
	w.t.Helper()
	eip.Status.Addresses = []string{address}
	eip.Status.ExternalNetwork = w.external
	w.status(eip)
}

func (w *world) gateway(name, eip string, subnets ...string) *netv1.InternetGateway {
	w.t.Helper()
	g := netapitest.InternetGateway(w.ns, name, "net", eip)
	for _, s := range subnets {
		g.Spec.SubnetRefs = append(g.Spec.SubnetRefs, netv1.LocalRef{Name: s})
	}
	w.api.Create(w.t, g)
	return g
}

func (w *world) ready(g *netv1.InternetGateway) {
	w.t.Helper()
	w.api.Eventually(w.t, g, func() bool { return meta.IsStatusConditionTrue(g.Status.Conditions, netv1.ConditionReady) })
}

func (w *world) condition(g *netv1.InternetGateway, conditionType, reason string) {
	w.t.Helper()
	w.api.Eventually(w.t, g, func() bool {
		c := meta.FindStatusCondition(g.Status.Conditions, conditionType)
		return c != nil && c.Reason == reason
	})
}

func owner(g *netv1.InternetGateway) netapi.Owner {
	return netapi.Owner{Kind: "InternetGateway", Namespace: g.Namespace, Name: g.Name, UID: g.UID}
}

func (w *world) snat(address, cidr string) netapi.NAT {
	return netapi.NAT{Router: w.router, Type: "snat", ExternalIP: address, LogicalIP: cidr, ExternalNetwork: w.external}
}

func (w *world) rows(g *netv1.InternetGateway, want ...netapi.NAT) {
	w.t.Helper()
	require.EventuallyWithT(w.t, func(t *assert.CollectT) {
		rows, _ := w.f.Program.Of(owner(g))
		assert.ElementsMatch(t, want, rows.NATs)
	}, 10*time.Second, 20*time.Millisecond)
}

// nextSecond makes the next object younger: creation times are whole seconds.
func nextSecond() { time.Sleep(1100 * time.Millisecond) }

func TestWholeNetwork(t *testing.T) {
	w := newWorld(t)
	w.attach()
	w.network("10.1.0.0/16", "10.2.0.0/24", "fd00:1::/64")
	w.elasticIP("nat", "192.0.2.10")

	g := w.gateway("main", "nat")
	w.ready(g)
	w.rows(g, w.snat("192.0.2.10", "10.1.0.0/16"), w.snat("192.0.2.10", "10.2.0.0/24"))
	require.Equal(t, "192.0.2.10", g.Status.Address)
	require.True(t, meta.IsStatusConditionTrue(g.Status.Conditions, netv1.ConditionAccepted))
	require.Contains(t, g.Finalizers, netv1.Finalizer)

	require.NoError(t, w.api.Client.Delete(context.Background(), g))
	require.Eventually(t, func() bool {
		return apierrors.IsNotFound(w.api.Client.Get(context.Background(), client.ObjectKeyFromObject(g), g))
	}, 10*time.Second, 20*time.Millisecond)
	_, ok := w.f.Program.Of(owner(g))
	require.False(t, ok)
}

func TestWholeNetworkOnlyTranslatesAcceptedRanges(t *testing.T) {
	w := newWorld(t)
	w.attach()
	n := netapitest.Network(w.ns, "net", "10.1.0.0/16")
	w.api.Create(t, n)
	n.Status.OVNName = w.router
	w.status(n)
	w.elasticIP("nat", "192.0.2.10")
	g := w.gateway("main", "nat")
	w.condition(g, netv1.ConditionReady, netv1.ReasonPending)
	w.rows(g)

	n.Status.AcceptedCIDRs = slices.Clone(n.Spec.CIDRs)
	w.status(n)
	w.ready(g)
	first := w.snat("192.0.2.10", "10.1.0.0/16")
	w.rows(g, first)
	n.Spec.CIDRs = append(n.Spec.CIDRs, "10.200.4.0/24")
	require.NoError(t, w.api.Client.Update(context.Background(), n))
	w.keeps(g, first)
	netapi.Refuse(&n.Status.Status, n.Generation, netv1.ReasonCIDRReserved, "reserved")
	w.status(n)
	w.keeps(g, first)

	// After the reservation is lifted the Network controller can admit the range.
	netapi.Accept(&n.Status.Status, n.Generation)
	n.Status.AcceptedCIDRs = slices.Clone(n.Spec.CIDRs)
	w.status(n)
	w.rows(g, first, w.snat("192.0.2.10", "10.200.4.0/24"))
}

func TestSubnetsOverrideTheNetwork(t *testing.T) {
	w := newWorld(t)
	w.attach()
	w.network("10.1.0.0/16")
	w.subnet("a", "10.1.1.0/24")
	w.subnet("b", "10.1.2.0/24")
	w.elasticIP("nat", "192.0.2.10")
	w.elasticIP("nat-a", "192.0.2.11")

	whole := w.gateway("main", "nat")
	override := w.gateway("a", "nat-a", "a")
	w.ready(whole)
	w.ready(override)
	w.rows(whole, w.snat("192.0.2.10", "10.1.0.0/16"))
	w.rows(override, w.snat("192.0.2.11", "10.1.1.0/24"))
}

func TestSubnetOfTheWholeRange(t *testing.T) {
	w := newWorld(t)
	w.attach()
	w.network("10.1.0.0/24", "10.2.0.0/24")
	w.subnet("a", "10.1.0.0/24")
	w.elasticIP("nat", "192.0.2.10")
	w.elasticIP("nat-a", "192.0.2.11")

	whole := w.gateway("main", "nat")
	w.rows(whole, w.snat("192.0.2.10", "10.1.0.0/24"), w.snat("192.0.2.10", "10.2.0.0/24"))
	override := w.gateway("a", "nat-a", "a")
	w.rows(override, w.snat("192.0.2.11", "10.1.0.0/24"))
	w.rows(whole, w.snat("192.0.2.10", "10.2.0.0/24"))
}

func TestWaitsForWhatIsNotThereYet(t *testing.T) {
	w := newWorld(t)
	network := w.network("10.1.0.0/16")
	eip := netapitest.ElasticIP(w.ns, "nat")
	w.api.Create(t, eip)

	g := w.gateway("main", "nat")
	w.condition(g, netv1.ConditionReady, netv1.ReasonPending)
	require.True(t, meta.IsStatusConditionTrue(g.Status.Conditions, netv1.ConditionAccepted))
	w.claim(eip, "192.0.2.10")
	// The router is not on the ExternalNetwork yet.
	w.api.Eventually(t, g, func() bool {
		c := meta.FindStatusCondition(g.Status.Conditions, netv1.ConditionReady)
		return c != nil && c.Message == "the router "+w.router+" is not on the ExternalNetwork "+w.external+" yet"
	})
	_, ok := w.f.Program.Of(owner(g))
	require.False(t, ok)
	w.attach()
	w.ready(g)
	w.rows(g, w.snat("192.0.2.10", "10.1.0.0/16"))

	// A state that passes leaves the rows.
	require.NoError(t, w.api.Client.Get(context.Background(), client.ObjectKeyFromObject(network), network))
	network.Status.OVNName = ""
	w.status(network)
	w.condition(g, netv1.ConditionReady, netv1.ReasonPending)
	w.rows(g, w.snat("192.0.2.10", "10.1.0.0/16"))
	require.Equal(t, "192.0.2.10", g.Status.Address)
}

func TestOlderWins(t *testing.T) {
	w := newWorld(t)
	w.attach()
	w.network("10.1.0.0/16")
	w.subnet("a", "10.1.1.0/24")
	w.elasticIP("first", "192.0.2.10")
	w.elasticIP("second", "192.0.2.11")
	w.elasticIP("third", "192.0.2.12")

	older := w.gateway("z-older", "first")
	olderA := w.gateway("z-older-a", "third", "a")
	w.ready(older)
	w.ready(olderA)
	nextSecond()

	whole := w.gateway("a-whole", "second")
	sameSubnet := w.gateway("a-subnet", "second", "a")
	w.condition(whole, netv1.ConditionAccepted, netv1.ReasonConflict)
	w.condition(sameSubnet, netv1.ConditionAccepted, netv1.ReasonConflict)
	sameAddress := w.gateway("a-address", "first", "a")
	w.condition(sameAddress, netv1.ConditionAccepted, netv1.ReasonConflict)
	for _, g := range []*netv1.InternetGateway{whole, sameSubnet, sameAddress} {
		_, ok := w.f.Program.Of(owner(g))
		require.False(t, ok, g.Name)
		require.Empty(t, g.Status.Address)
	}

	require.NoError(t, w.api.Client.Delete(context.Background(), older))
	w.ready(whole)
	w.rows(whole, w.snat("192.0.2.11", "10.1.0.0/16"))
}

func TestElasticIPWithATarget(t *testing.T) {
	w := newWorld(t)
	w.attach()
	w.network("10.1.0.0/16")
	eip := w.elasticIP("nat", "192.0.2.10")
	g := w.gateway("main", "nat")
	w.ready(g)

	require.NoError(t, w.api.Client.Get(context.Background(), client.ObjectKeyFromObject(eip), eip))
	eip.Spec.Target = &netv1.WorkloadRef{Kind: netv1.WorkloadPod, Name: "p"}
	require.NoError(t, w.api.Client.Update(context.Background(), eip))
	w.condition(g, netv1.ConditionAccepted, netv1.ReasonConflict)
	_, ok := w.f.Program.Of(owner(g))
	require.False(t, ok)
	require.Empty(t, g.Status.Address)
}

func TestMissingReferences(t *testing.T) {
	w := newWorld(t)
	w.attach()
	noNetwork := w.gateway("no-network", "nat")
	w.condition(noNetwork, netv1.ConditionAccepted, netv1.ReasonRefNotFound)
	require.NoError(t, w.api.Client.Delete(context.Background(), noNetwork))

	w.network("10.1.0.0/16")
	g := w.gateway("main", "nat", "a", "gone")
	w.condition(g, netv1.ConditionAccepted, netv1.ReasonRefNotFound)
	eip := w.elasticIP("nat", "192.0.2.10")
	// No Subnet of the list is there.
	w.condition(g, netv1.ConditionReady, netv1.ReasonRefNotFound)

	w.subnet("a", "10.1.1.0/24")
	w.ready(g)
	w.rows(g, w.snat("192.0.2.10", "10.1.1.0/24"))
	require.False(t, meta.IsStatusConditionTrue(g.Status.Conditions, netv1.ConditionAccepted))

	require.NoError(t, w.api.Client.Delete(context.Background(), eip))
	w.condition(g, netv1.ConditionReady, netv1.ReasonRefNotFound)
	_, ok := w.f.Program.Of(owner(g))
	require.False(t, ok)
}

func TestSubnetOfAnotherNetwork(t *testing.T) {
	w := newWorld(t)
	w.attach()
	w.network("10.1.0.0/16")
	other := netapitest.Subnet(w.ns, "other", "net2", "10.1.9.0/24")
	w.api.Create(t, other)
	w.elasticIP("nat", "192.0.2.10")

	g := w.gateway("main", "nat", "other")
	w.condition(g, netv1.ConditionAccepted, netv1.ReasonInvalid)
	_, ok := w.f.Program.Of(owner(g))
	require.False(t, ok)
}

func TestProgrammerAndDryRun(t *testing.T) {
	w := newWorld(t)
	w.attach()
	w.network("10.1.0.0/16")
	w.elasticIP("nat", "192.0.2.10")
	w.f.Program.Fail(&netapi.Refusal{Reason: netv1.ReasonAddressInUse, Message: "taken"})
	g := w.gateway("main", "nat")
	w.condition(g, netv1.ConditionReady, netv1.ReasonAddressInUse)

	cfg := netapi.DefaultConfig()
	cfg.DryRun = true
	w.f.SetConfig(cfg)
	w.f.Program.Fail(nil)
	w.condition(g, netv1.ConditionReady, netv1.ReasonNotProgrammed)
	require.Empty(t, g.Status.Address)
}

func TestContributor(t *testing.T) {
	w := newWorld(t)
	w.attach()
	network := w.network("10.1.0.0/16")
	var parts netapi.Contributor
	for _, c := range netapi.Contributions() {
		if c.Name == "internetgateway" {
			parts = c.Parts
		}
	}
	require.NotNil(t, parts)
	egress := func() string {
		out, err := parts(context.Background(), w.api.Client, network)
		require.NoError(t, err)
		return out.Egress
	}

	g := w.gateway("main", "nat")
	require.Empty(t, egress())
	w.attach()
	w.elasticIP("nat", "192.0.2.10")
	require.Eventually(t, func() bool { return egress() == netv1.EgressDedicated }, 10*time.Second, 20*time.Millisecond)

	// A gateway that is not Ready but has its rows, as a converted one, still counts.
	w.ready(g)
	require.NoError(t, w.api.Client.Get(context.Background(), client.ObjectKeyFromObject(network), network))
	network.Status.OVNName = ""
	w.status(network)
	w.condition(g, netv1.ConditionReady, netv1.ReasonPending)
	require.Equal(t, netv1.EgressDedicated, egress())
}

// keeps asserts that the rows of the gateway stay while the controller runs.
func (w *world) keeps(g *netv1.InternetGateway, want ...netapi.NAT) {
	w.t.Helper()
	require.Never(w.t, func() bool {
		rows, _ := w.f.Program.Of(owner(g))
		return !slices.Equal(rows.NATs, want)
	}, time.Second, 20*time.Millisecond)
}

// use points the gateway at another ElasticIP.
func (w *world) use(g *netv1.InternetGateway, eip string) {
	w.t.Helper()
	w.update(g, func() { g.Spec.ElasticIPRef.Name = eip })
}

func (w *world) update(g *netv1.InternetGateway, change func()) {
	w.t.Helper()
	require.NoError(w.t, retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if err := w.api.Client.Get(context.Background(), client.ObjectKeyFromObject(g), g); err != nil {
			return err
		}
		change()
		return w.api.Client.Update(context.Background(), g)
	}))
}

func (w *world) withdrawn(g *netv1.InternetGateway) {
	w.t.Helper()
	w.api.Eventually(w.t, g, func() bool {
		_, ok := w.f.Program.Of(owner(g))
		return !ok && g.Status.Address == ""
	})
}

func TestOverrideThatProgramsNothing(t *testing.T) {
	w := newWorld(t)
	w.attach()
	w.network("10.1.0.0/24")
	w.subnet("a", "10.1.0.0/24")
	w.elasticIP("nat", "192.0.2.10")
	whole := w.gateway("main", "nat")
	w.ready(whole)

	override := w.gateway("a", "nat-a", "a")
	w.condition(override, netv1.ConditionReady, netv1.ReasonRefNotFound)
	w.keeps(whole, w.snat("192.0.2.10", "10.1.0.0/24"))
	eip := netapitest.ElasticIP(w.ns, "nat-a")
	w.api.Create(t, eip)
	w.condition(override, netv1.ConditionReady, netv1.ReasonPending)
	w.keeps(whole, w.snat("192.0.2.10", "10.1.0.0/24"))

	w.claim(eip, "192.0.2.11")
	w.rows(override, w.snat("192.0.2.11", "10.1.0.0/24"))
	w.rows(whole)
	// Nothing leaves by the address of the whole gateway now.
	w.api.Eventually(t, whole, func() bool { return whole.Status.Address == "" })
}

func TestChangedElasticIPWithoutAnAddress(t *testing.T) {
	w := newWorld(t)
	w.attach()
	w.network("10.1.0.0/16")
	w.elasticIP("a", "192.0.2.10")
	b := netapitest.ElasticIP(w.ns, "b")
	w.api.Create(t, b)
	g := w.gateway("main", "a")
	w.ready(g)

	w.use(g, "b")
	w.withdrawn(g)
	w.claim(b, "192.0.2.11")
	w.rows(g, w.snat("192.0.2.11", "10.1.0.0/16"))
}

func TestChangedElasticIPThatIsRefused(t *testing.T) {
	w := newWorld(t)
	w.attach()
	w.network("10.1.0.0/16")
	w.elasticIP("a", "192.0.2.10")
	w.elasticIP("b", "192.0.2.11")
	g := w.gateway("main", "a")
	w.ready(g)

	w.refusing.address.Store("192.0.2.11")
	w.use(g, "b")
	w.condition(g, netv1.ConditionReady, netv1.ReasonAddressInUse)
	w.withdrawn(g)
}

func TestChangedElasticIPInADryRun(t *testing.T) {
	w := newWorld(t)
	w.attach()
	w.network("10.1.0.0/16")
	w.elasticIP("a", "192.0.2.10")
	w.api.Create(t, netapitest.ElasticIP(w.ns, "b"))
	g := w.gateway("main", "a")
	w.ready(g)

	cfg := netapi.DefaultConfig()
	cfg.DryRun = true
	w.f.SetConfig(cfg)
	w.use(g, "b")
	w.condition(g, netv1.ConditionReady, netv1.ReasonPending)
	require.Equal(t, "192.0.2.10", g.Status.Address)

	w.f.SetConfig(netapi.DefaultConfig())
	w.withdrawn(g)
}

func TestSubnetReplacedByOneThatIsNotReady(t *testing.T) {
	w := newWorld(t)
	w.attach()
	w.network("10.1.0.0/16")
	w.subnet("a", "10.1.1.0/24")
	b := netapitest.Subnet(w.ns, "b", "net", "10.1.2.0/24")
	w.api.Create(t, b)
	w.elasticIP("nat", "192.0.2.10")
	g := w.gateway("main", "nat", "a")
	w.ready(g)

	w.update(g, func() { g.Spec.SubnetRefs = []netv1.LocalRef{{Name: "b"}} })
	w.withdrawn(g)
}

func TestElasticIPWithForwardsOfAnotherNetwork(t *testing.T) {
	w := newWorld(t)
	w.attach()
	w.network("10.1.0.0/16")
	eip := w.elasticIP("nat", "192.0.2.10")
	require.NoError(t, w.f.OVN.CreateLogicalRouter("elsewhere-"+w.ns))
	require.NoError(t, w.f.OVN.CreateLoadBalancer("forward-"+w.ns, "tcp"))
	lb, err := w.f.OVN.GetLoadBalancer("forward-"+w.ns, false)
	require.NoError(t, err)
	lb.ExternalIDs = netapi.Owner{Kind: "ElasticIP", Namespace: eip.Namespace, Name: eip.Name, UID: eip.UID}.ExternalIDs(netapi.WriterPortForward)
	ops, err := w.f.OVN.Where(lb).Update(lb, &lb.ExternalIDs)
	require.NoError(t, err)
	require.NoError(t, w.f.OVN.Transact("lb-owner", ops))
	require.NoError(t, w.f.OVN.LogicalRouterUpdateLoadBalancers("elsewhere-"+w.ns, "insert", "forward-"+w.ns))

	g := w.gateway("main", "nat")
	w.condition(g, netv1.ConditionAccepted, netv1.ReasonConflict)
	_, ok := w.f.Program.Of(owner(g))
	require.False(t, ok)
}

// A router that leaves with BGP has its port on the transit network, not on the pool.
func TestBgpPool(t *testing.T) {
	w := newWorld(t)
	transit := netapitest.ExternalNetwork(w.ns+"-transit", "p", "198.51.100.0/24", "198.51.100.1")
	transit.Spec.Purpose = netv1.PurposeTransit
	w.api.Create(t, transit)
	transit.Status.OVNName = transit.Name
	w.status(transit)
	external := &netv1.ExternalNetwork{}
	require.NoError(t, w.api.Client.Get(context.Background(), client.ObjectKey{Name: w.external}, external))
	external.Spec.Announce, external.Spec.BGPTransitRef = netv1.AnnounceBGP, &netv1.LocalRef{Name: transit.Name}
	require.NoError(t, w.api.Client.Update(context.Background(), external))
	require.NoError(t, w.f.OVN.CreateLogicalRouterPort(w.router, w.router+"-"+transit.Name, "00:00:5e:00:53:02", []string{"198.51.100.2/24"}))
	w.network("10.1.0.0/16")
	w.elasticIP("nat", "192.0.2.10")

	g := w.gateway("main", "nat")
	w.ready(g)
	w.rows(g, w.snat("192.0.2.10", "10.1.0.0/16"))
}

func (w *world) peering(name, network, peer string, routes ...string) *netv1.NetworkPeering {
	w.t.Helper()
	p := netapitest.NetworkPeering(w.ns, name, network, w.ns, peer)
	w.api.Create(w.t, p)
	p.Status.Phase, p.Status.Routes = netv1.PeeringActive, routes
	w.status(p)
	return p
}

// A peer that takes the default route through the Network leaves by its gateway.
func TestTranslatesAPeerThatLeavesThroughTheNetwork(t *testing.T) {
	w := newWorld(t)
	w.attach()
	w.network("10.1.0.0/16")
	w.elasticIP("nat", "192.0.2.10")
	g := w.gateway("main", "nat")
	w.ready(g)

	w.peering("to-a", "net", "a", "10.2.0.0/16")
	w.peering("to-c", "net", "c", "10.4.0.0/16")
	w.peering("from-a", "a", "net", "10.1.0.0/16")
	w.peering("from-c", "c", "net", "0.0.0.0/0", "10.1.0.0/16")
	w.rows(g, w.snat("192.0.2.10", "10.1.0.0/16"), w.snat("192.0.2.10", "10.4.0.0/16"))
}

func TestRefusedOnANetworkThatLeavesThroughAPeering(t *testing.T) {
	w := newWorld(t)
	w.attach()
	record := &fabricv1.Vpc{
		ObjectMeta: metav1.ObjectMeta{Name: w.router},
		Spec: fabricv1.VpcSpec{
			VpcPeerings:  []*fabricv1.VpcPeering{{RemoteVpc: "hub", LocalConnectIP: "100.96.0.2/30"}},
			StaticRoutes: []*fabricv1.StaticRoute{{CIDR: "0.0.0.0/0", NextHopIP: "100.96.0.1", Policy: fabricv1.PolicyDst}},
		},
	}
	w.api.Create(t, record)
	w.network("10.1.0.0/16")
	w.elasticIP("nat", "192.0.2.10")
	g := w.gateway("main", "nat")
	w.condition(g, netv1.ConditionAccepted, netv1.ReasonConflict)
	_, ok := w.f.Program.Of(owner(g))
	require.False(t, ok)
}

func TestHandoffSNAT(t *testing.T) {
	w := newWorld(t)
	leg := w.api.Handoff(t, w.external)
	netapitest.DynamicRouter(t, w.f.OVN, w.router)
	require.NoError(t, w.f.OVN.CreateLogicalRouterPort(w.router, w.router+"-"+leg, "00:00:5e:00:53:02", []string{"100.65.1.11/16"}))
	w.network("10.1.0.0/16")
	w.elasticIP("nat", "192.0.2.10")
	require.NoError(t, w.f.OVN.CreateLoadBalancer("public-vip", "tcp"))
	require.NoError(t, w.f.OVN.LoadBalancerAddVip("public-vip", "192.0.2.10:2222", "10.1.0.5:22"))
	require.NoError(t, w.f.OVN.LogicalRouterUpdateLoadBalancers(w.router, "insert", "public-vip"))
	g := w.gateway("main", "nat")
	w.ready(g)
	want := w.snat("192.0.2.10", "10.1.0.0/16")
	want.ExternalNetwork = leg
	w.rows(g, want)
}

func TestHandoffSNATRefusesForeignVIP(t *testing.T) {
	w := newWorld(t)
	leg := w.api.Handoff(t, w.external)
	nb := w.f.OVN
	netapitest.DynamicRouter(t, nb, w.router)
	require.NoError(t, nb.CreateLogicalRouterPort(w.router, w.router+"-"+leg, "00:00:5e:00:53:02", []string{"100.65.1.11/16"}))
	w.network("10.1.0.0/16")
	w.elasticIP("nat", "192.0.2.10")
	require.NoError(t, nb.CreateLogicalRouter("other"))
	require.NoError(t, nb.CreateLoadBalancer("other-vip", "tcp"))
	require.NoError(t, nb.LoadBalancerAddVip("other-vip", "192.0.2.10:2222", "10.2.0.5:22"))
	require.NoError(t, nb.LogicalRouterUpdateLoadBalancers("other", "insert", "other-vip"))
	g := w.gateway("main", "nat")
	w.api.Eventually(t, g, func() bool {
		c := meta.FindStatusCondition(g.Status.Conditions, netv1.ConditionReady)
		return c != nil && c.Reason == netv1.ReasonPending && c.Message == netv1.ReasonConflict+": VIP 192.0.2.10 is not exclusively on router "+w.router
	})
	_, programmed := w.f.Program.Of(owner(g))
	require.False(t, programmed)
}

func TestHandoffSNATRefusesLoadBalancer(t *testing.T) {
	w := newWorld(t)
	leg := w.api.Handoff(t, w.external)
	nb := w.f.OVN
	netapitest.DynamicRouter(t, nb, w.router)
	require.NoError(t, nb.CreateLogicalRouterPort(w.router, w.router+"-"+leg, "00:00:5e:00:53:02", []string{"100.65.1.11/16"}))
	w.network("10.1.0.0/16")
	w.elasticIP("nat", "192.0.2.10")
	lb := netapi.Owner{Kind: "LoadBalancer", Namespace: w.ns, Name: "public", UID: "public-lb"}
	listener := netapi.LB{Router: w.router, Protocol: "TCP", VIP: "192.0.2.10:80", Backends: []netapi.Backend{{Address: "10.1.1.5", Port: 8080}}}
	require.NoError(t, program.New(nb, w.f.Deps.Config).Apply(t.Context(), lb, nil, []netapi.LB{listener}))
	before, err := nb.ListLoadBalancers(nil)
	require.NoError(t, err)
	require.Len(t, before, 1)
	g := w.gateway("main", "nat")
	w.api.Eventually(t, g, func() bool {
		c := meta.FindStatusCondition(g.Status.Conditions, netv1.ConditionReady)
		return c != nil && c.Reason == netv1.ReasonPending && c.Message == netv1.ReasonConflict+": only port forwards can share SNAT address 192.0.2.10"
	})
	_, programmed := w.f.Program.Of(owner(g))
	require.False(t, programmed)
	after, err := nb.ListLoadBalancers(nil)
	require.NoError(t, err)
	require.Equal(t, before, after)
}
