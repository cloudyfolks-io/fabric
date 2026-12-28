package sharedservices_test

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/netapitest"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/sharedservices"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

func TestMain(m *testing.M) { netapitest.Main(m) }

// The ACL that runs live, for the pool 100.64.0.0/16 with the VIP ranges as reachable.
const liveMatch = "ip4.src == 100.64.0.0/16 && ip4.src != 100.64.0.0/24 && ip4.src != 100.64.10.0/24" +
	" && ip4.dst == 100.64.0.0/16 && ip4.dst != 100.64.0.0/24 && ip4.dst != 100.64.10.0/24"

type env struct {
	t   *testing.T
	api *netapitest.API
	f   *netapitest.Fixture
	ns  string
}

func newEnv(t *testing.T) *env {
	t.Helper()
	api := netapitest.Start(t)
	e := &env{t: t, api: api, f: netapitest.NewDeps(t), ns: api.Namespace(t)}
	// Runs after the manager of the test has stopped. Networks and ExternalNetworks of one
	// test would attach to those of the next.
	t.Cleanup(e.clean)
	return e
}

func (e *env) clean() {
	ctx := context.Background()
	networks, externals := &netv1.NetworkList{}, &netv1.ExternalNetworkList{}
	require.NoError(e.t, e.api.Client.List(ctx, networks))
	require.NoError(e.t, e.api.Client.List(ctx, externals))
	var objs []client.Object
	for i := range networks.Items {
		objs = append(objs, &networks.Items[i])
	}
	for i := range externals.Items {
		objs = append(objs, &externals.Items[i])
	}
	for _, obj := range objs {
		if len(obj.GetFinalizers()) != 0 {
			before := obj.DeepCopyObject().(client.Object)
			obj.SetFinalizers(nil)
			require.NoError(e.t, client.IgnoreNotFound(e.api.Client.Patch(ctx, obj, client.MergeFrom(before))))
		}
		require.NoError(e.t, client.IgnoreNotFound(e.api.Client.Delete(ctx, obj)))
	}
}

func (e *env) run() {
	e.api.Run(e.t, e.f.Deps, sharedservices.Setup)
}

// shared creates a shared services ExternalNetwork with its switch.
func (e *env) shared(name string, change ...func(*netv1.ExternalNetwork)) *netv1.ExternalNetwork {
	e.t.Helper()
	ext := netapitest.ExternalNetwork(name, "pn", "100.64.0.0/16", "100.64.0.1")
	ext.Spec.Purpose = netv1.PurposeSharedServices
	ext.Spec.ExcludeIPs = []string{"100.64.200.0..100.64.200.255"}
	ext.Spec.SharedServices = &netv1.SharedServices{
		IdentityRange:  "100.64.200.0/24",
		ReachableCIDRs: []string{"100.64.0.0/24", "100.64.10.0/24"},
	}
	for _, c := range change {
		c(ext)
	}
	e.api.Create(e.t, ext)
	ext.Status.OVNName = "sw-" + name
	require.NoError(e.t, e.api.Client.Status().Update(context.Background(), ext))
	require.NoError(e.t, e.f.OVN.CreateBareLogicalSwitch(ext.Status.OVNName))
	return ext
}

// network creates a Network whose router exists, with the identities it already holds.
func (e *env) network(name string, identities ...netv1.SharedServicesAttachment) *netv1.Network {
	e.t.Helper()
	n := netapitest.Network(e.ns, name, "10.0.0.0/16")
	e.api.Create(e.t, n)
	before := n.DeepCopy()
	n.Status.OVNName = "lr-" + name
	n.Status.SharedServices = identities
	// No optimistic lock: a controller that runs writes the Network at the same time.
	require.NoError(e.t, e.api.Client.Status().Patch(context.Background(), n, client.MergeFrom(before)))
	return n
}

func (e *env) identity(n *netv1.Network) string {
	e.t.Helper()
	e.api.Eventually(e.t, n, func() bool { return len(n.Status.SharedServices) == 1 })
	return n.Status.SharedServices[0].Identity
}

func (e *env) owner(n *netv1.Network) netapi.Owner {
	return netapi.Owner{Kind: "Network", Namespace: n.Namespace, Name: n.Name, UID: n.UID}
}

func (e *env) programmed(n *netv1.Network, identity, sw string) {
	e.t.Helper()
	var want []netapi.NAT
	for _, cidr := range []string{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16"} {
		want = append(want, netapi.NAT{Router: n.Status.OVNName, Type: "snat", ExternalIP: identity, LogicalIP: cidr, ExternalNetwork: sw})
	}
	require.EventuallyWithT(e.t, func(c *assert.CollectT) {
		got, ok := e.f.Program.Of(e.owner(n))
		require.True(c, ok)
		require.Equal(c, want, got.NATs)
		require.Empty(c, got.LBs)
		require.True(c, e.f.Router.Attached(n.Status.OVNName, sw))
	}, 10*time.Second, 50*time.Millisecond)
}

func (e *env) acls(sw string) []ovnnb.ACL {
	e.t.Helper()
	acls, err := e.f.OVN.ListAcls("", map[string]string{"parent": sw})
	require.NoError(e.t, err)
	return acls
}

func (e *env) condition(ext *netv1.ExternalNetwork, status, reason string) {
	e.t.Helper()
	e.api.Eventually(e.t, ext, func() bool {
		c := meta.FindStatusCondition(ext.Status.Conditions, netv1.ConditionSharedServicesReady)
		return c != nil && string(c.Status) == status && c.Reason == reason
	})
}

func (e *env) gone(obj client.Object) {
	e.t.Helper()
	require.Eventually(e.t, func() bool {
		return apierrors.IsNotFound(e.api.Client.Get(context.Background(), client.ObjectKeyFromObject(obj), obj))
	}, 10*time.Second, 50*time.Millisecond)
}

func attachment(ext, identity string) netv1.SharedServicesAttachment {
	return netv1.SharedServicesAttachment{ExternalNetwork: ext, Identity: identity}
}

func TestAttach(t *testing.T) {
	e := newEnv(t)
	ext := e.shared("attach")
	e.run()
	a := e.network("a")
	first := e.identity(a)
	b := e.network("b")
	second := e.identity(b)

	require.ElementsMatch(t, []string{"100.64.200.1", "100.64.200.2"}, []string{first, second})
	require.Contains(t, a.Finalizers, netv1.FinalizerSharedServices)
	e.programmed(a, first, "sw-attach")
	e.programmed(b, second, "sw-attach")
	e.condition(ext, "True", netv1.ReasonReady)
	require.Contains(t, ext.Finalizers, netv1.FinalizerSharedServices)

	held, ok := e.f.Addresses.Held("sw-attach", "Network/"+e.ns+"/a")
	require.True(t, ok)
	require.Equal(t, []string{first}, held.Addresses)

	acls := e.acls("sw-attach")
	require.Len(t, acls, 1)
	require.Equal(t, "to-lport", acls[0].Direction)
	require.Equal(t, netapi.ACLPrioritySharedServicesDrop, acls[0].Priority)
	require.Equal(t, "drop", acls[0].Action)
	require.Equal(t, util.NetpolACLTier, acls[0].Tier)
	require.Equal(t, liveMatch, acls[0].Match)
	require.Equal(t, netapi.Owner{Kind: "ExternalNetwork", Name: "attach", UID: ext.UID}.Value(netapi.WriterSharedServices), acls[0].ExternalIDs[netapi.OwnerKey])
	require.False(t, e.f.Router.Attached(util.DefaultVpc, "sw-attach"))
}

func TestReachableChange(t *testing.T) {
	e := newEnv(t)
	ext := e.shared("reach")
	e.run()
	e.condition(ext, "True", netv1.ReasonReady)

	before := ext.DeepCopy()
	ext.Spec.SharedServices.ReachableCIDRs = []string{"100.64.0.0/24"}
	require.NoError(t, e.api.Client.Patch(context.Background(), ext, client.MergeFrom(before)))
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		acls := e.acls("sw-reach")
		require.Len(c, acls, 1)
		require.Equal(c, "ip4.src == 100.64.0.0/16 && ip4.src != 100.64.0.0/24 && ip4.dst == 100.64.0.0/16 && ip4.dst != 100.64.0.0/24", acls[0].Match)
	}, 10*time.Second, 50*time.Millisecond)
}

// A converted region has the identity in the status and the ACL of the engine on the switch.
func TestAdopt(t *testing.T) {
	e := newEnv(t)
	ext := e.shared("adopt")
	require.NoError(t, e.f.OVN.UpdateLogicalSwitchACL("sw-adopt", "100.64.0.0/16", engineACL(), false))
	live := e.acls("sw-adopt")
	require.Len(t, live, 1)
	n := e.network("live", attachment("adopt", "100.64.200.9"))
	e.run()

	e.programmed(n, "100.64.200.9", "sw-adopt")
	e.condition(ext, "True", netv1.ReasonReady)
	require.Equal(t, live, e.acls("sw-adopt"), "the ACL of the engine is not touched and not doubled")
	require.Equal(t, "100.64.200.9", e.identity(n))
	// An identity in use is not given to a new Network.
	m := e.network("new")
	require.Equal(t, "100.64.200.1", e.identity(m))

	// The ACL of the engine keeps closing a range that is added later.
	e.patch(ext, func() {
		ext.Spec.SharedServices.ReachableCIDRs = append(ext.Spec.SharedServices.ReachableCIDRs, "100.64.20.0/24")
	})
	e.condition(ext, "False", netv1.ReasonConflict)
	require.Len(t, e.acls("sw-adopt"), 2)
	require.Equal(t, "100.64.200.2", e.identity(e.network("later")))

	require.NoError(t, e.f.OVN.UpdateLogicalSwitchACL("sw-adopt", "100.64.0.0/16", nil, false))
	e.patch(ext, func() { ext.Spec.SharedServices.AttachClusterRouter = true })
	e.condition(ext, "True", netv1.ReasonReady)
}

func TestDryRun(t *testing.T) {
	e := newEnv(t)
	cfg := netapi.DefaultConfig()
	cfg.DryRun = true
	e.f.SetConfig(cfg)
	ext := e.shared("dry")
	n := e.network("live", attachment("dry", "100.64.200.9"))
	m := e.network("new")
	e.run()

	require.EventuallyWithT(t, func(c *assert.CollectT) {
		_, ok := e.f.Program.Of(e.owner(n))
		require.True(c, ok, "the Programmer reports the NAT rows of a dry run")
	}, 10*time.Second, 50*time.Millisecond)
	time.Sleep(time.Second)
	require.NoError(t, e.api.Client.Get(context.Background(), client.ObjectKeyFromObject(m), m))
	require.NoError(t, e.api.Client.Get(context.Background(), client.ObjectKeyFromObject(ext), ext))
	require.Empty(t, m.Status.SharedServices)
	require.Empty(t, m.Finalizers)
	require.Empty(t, ext.Finalizers)
	require.Empty(t, ext.Status.Conditions)
	require.Empty(t, e.acls("sw-dry"))
	require.False(t, e.f.Router.Attached("lr-live", "sw-dry"))
}

func TestRangeExhausted(t *testing.T) {
	e := newEnv(t)
	ext := e.shared("full", func(x *netv1.ExternalNetwork) { x.Spec.SharedServices.IdentityRange = "100.64.200.0/30" })
	a := e.network("a", attachment("full", "100.64.200.1"))
	b := e.network("b", attachment("full", "100.64.200.2"))
	c := e.network("c")
	e.run()

	e.condition(ext, "False", netv1.ReasonRangeExhausted)
	e.programmed(a, "100.64.200.1", "sw-full")
	e.programmed(b, "100.64.200.2", "sw-full")
	require.NoError(t, e.api.Client.Get(context.Background(), client.ObjectKeyFromObject(c), c))
	require.Empty(t, c.Status.SharedServices)

	require.NoError(t, e.api.Client.Delete(context.Background(), a))
	require.Equal(t, "100.64.200.1", e.identity(c))
	e.condition(ext, "True", netv1.ReasonReady)
}

func TestInvalidRanges(t *testing.T) {
	e := newEnv(t)
	notExcluded := e.shared("notexcluded", func(x *netv1.ExternalNetwork) { x.Spec.ExcludeIPs = []string{"100.64.200.0..100.64.200.100"} })
	outside := e.shared("outside", func(x *netv1.ExternalNetwork) {
		x.Spec.SharedServices.ReachableCIDRs = []string{"10.0.0.0/24"}
	})
	overlap := e.shared("overlap", func(x *netv1.ExternalNetwork) {
		x.Spec.SharedServices.ReachableCIDRs = []string{"100.64.0.0/16"}
	})
	dual := e.shared("dual", func(x *netv1.ExternalNetwork) {
		x.Spec.CIDRs = append(x.Spec.CIDRs, "fd00:5::/64")
		x.Spec.Gateways = append(x.Spec.Gateways, "fd00:5::1")
	})
	n := e.network("a")
	e.run()

	e.condition(notExcluded, "False", netv1.ReasonInvalid)
	e.condition(outside, "False", netv1.ReasonInvalid)
	e.condition(overlap, "False", netv1.ReasonInvalid)
	e.condition(dual, "False", netv1.ReasonInvalid)
	// A range that holds the identities is not opened.
	require.Equal(t, "ip4.src == 100.64.0.0/16 && ip4.dst == 100.64.0.0/16", e.acls("sw-overlap")[0].Match)
	require.NoError(t, e.api.Client.Get(context.Background(), client.ObjectKeyFromObject(n), n))
	require.Empty(t, n.Status.SharedServices)
	require.False(t, e.f.Router.Attached("lr-a", "sw-notexcluded"))
	// The members of a network with a wrong identity range still cannot reach each other.
	require.Len(t, e.acls("sw-notexcluded"), 1)
}

func TestDuplicateIdentity(t *testing.T) {
	e := newEnv(t)
	e.shared("dup")
	older := e.network("a", attachment("dup", "100.64.200.7"))
	time.Sleep(1100 * time.Millisecond)
	newer := e.network("b", attachment("dup", "100.64.200.7"))
	e.run()

	require.Eventually(t, func() bool { return e.identity(newer) == "100.64.200.1" }, 10*time.Second, 50*time.Millisecond)
	require.Equal(t, "100.64.200.7", e.identity(older))
}

func TestNetworkDeletion(t *testing.T) {
	e := newEnv(t)
	e.shared("del")
	e.run()
	n := e.network("a")
	identity := e.identity(n)
	e.programmed(n, identity, "sw-del")

	subnet := netapitest.Subnet(e.ns, "a", "a", "10.0.1.0/24")
	e.api.Create(t, subnet)
	require.NoError(t, e.api.Client.Delete(context.Background(), n))
	require.Never(t, func() bool {
		_, ok := e.f.Program.Of(e.owner(n))
		return !ok || !e.f.Router.Attached("lr-a", "sw-del")
	}, time.Second, 50*time.Millisecond)

	require.NoError(t, e.api.Client.Delete(context.Background(), subnet))
	e.gone(n)
	_, ok := e.f.Program.Of(e.owner(n))
	require.False(t, ok)
	require.False(t, e.f.Router.Attached("lr-a", "sw-del"))
	_, ok = e.f.Addresses.Held("sw-del", "Network/"+e.ns+"/a")
	require.False(t, ok)
}

func (e *env) patch(obj client.Object, change func()) {
	e.t.Helper()
	require.NoError(e.t, e.api.Client.Get(context.Background(), client.ObjectKeyFromObject(obj), obj))
	before := obj.DeepCopyObject().(client.Object)
	change()
	require.NoError(e.t, e.api.Client.Patch(context.Background(), obj, client.MergeFrom(before)))
}

// detached waits until n has nothing of the shared network any more.
func (e *env) detached(n *netv1.Network, sw string) {
	e.t.Helper()
	e.api.Eventually(e.t, n, func() bool { return len(n.Status.SharedServices) == 0 && len(n.Finalizers) == 0 })
	_, ok := e.f.Program.Of(e.owner(n))
	require.False(e.t, ok)
	require.False(e.t, e.f.Router.Attached(n.Status.OVNName, sw))
	_, ok = e.f.Addresses.Held(sw, "Network/"+n.Namespace+"/"+n.Name)
	require.False(e.t, ok)
}

// without asserts that n has not been given anything.
func (e *env) without(n *netv1.Network, sw string) {
	e.t.Helper()
	require.Never(e.t, func() bool {
		got := &netv1.Network{}
		err := e.api.Client.Get(context.Background(), client.ObjectKeyFromObject(n), got)
		return err != nil || len(got.Status.SharedServices) != 0 || len(got.Finalizers) != 0
	}, time.Second, 50*time.Millisecond)
	require.False(e.t, e.f.Router.Attached(n.Status.OVNName, sw))
}

func TestExternalNetworkDeletion(t *testing.T) {
	e := newEnv(t)
	ext := e.shared("drop", func(x *netv1.ExternalNetwork) { x.Spec.SharedServices.AttachClusterRouter = true })
	e.run()
	a := e.network("a")
	first := e.identity(a)
	e.programmed(a, first, "sw-drop")
	b := e.network("b")
	e.programmed(b, e.identity(b), "sw-drop")
	require.Eventually(t, func() bool { return e.f.Router.Attached(util.DefaultVpc, "sw-drop") }, 10*time.Second, 50*time.Millisecond)

	require.NoError(t, e.api.Client.Delete(context.Background(), ext))
	e.condition(ext, "False", netv1.ReasonInUse)
	late := e.network("late")
	e.without(late, "sw-drop")
	require.Equal(t, first, e.identity(a))
	e.programmed(a, first, "sw-drop")
	require.True(t, e.f.Router.Attached(util.DefaultVpc, "sw-drop"))
	require.Len(t, e.acls("sw-drop"), 1)

	require.NoError(t, e.api.Client.Delete(context.Background(), a))
	e.gone(a)
	// Taking the permission away is how the members leave without being deleted.
	e.patch(ext, func() { ext.Spec.AllowedNamespaces = netv1.AllowedNamespaces{From: netv1.NamespacesFromSame} })
	e.detached(b, "sw-drop")
	e.gone(ext)
	require.False(t, e.f.Router.Attached(util.DefaultVpc, "sw-drop"))
	require.Empty(t, e.acls("sw-drop"))
}

func TestAllowedNamespaces(t *testing.T) {
	e := newEnv(t)
	label := map[string]string{"shared-services": e.ns}
	ext := e.shared("allow", func(x *netv1.ExternalNetwork) {
		x.Spec.AllowedNamespaces = netv1.AllowedNamespaces{From: netv1.NamespacesFromSelector, Selector: &metav1.LabelSelector{MatchLabels: label}}
		x.Spec.SharedServices.IdentityRange = "100.64.200.0/30"
	})
	full := []netv1.SharedServicesAttachment{attachment("allow", "100.64.200.1"), attachment("allow", "100.64.200.2")}
	n := e.network("a")
	e.run()
	e.condition(ext, "True", netv1.ReasonReady)
	e.without(n, "sw-allow")

	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: e.ns}}
	e.patch(namespace, func() { namespace.Labels = label })
	identity := e.identity(n)
	require.Contains(t, []string{full[0].Identity, full[1].Identity}, identity)
	e.programmed(n, identity, "sw-allow")

	e.patch(namespace, func() { delete(namespace.Labels, "shared-services") })
	e.detached(n, "sw-allow")
}

// A Network that the Network controller has not programmed, or has refused, has no router.
func TestNetworkWithoutRouter(t *testing.T) {
	e := newEnv(t)
	ext := e.shared("norouter")
	e.run()
	e.condition(ext, "True", netv1.ReasonReady)
	n := netapitest.Network(e.ns, "a", "10.0.0.0/16")
	e.api.Create(t, n)
	e.without(n, "sw-norouter")
	_, ok := e.f.Addresses.Held("sw-norouter", "Network/"+e.ns+"/a")
	require.False(t, ok)

	require.NoError(t, e.api.Client.Get(context.Background(), client.ObjectKeyFromObject(n), n))
	before := n.DeepCopy()
	n.Status.OVNName = "lr-a"
	require.NoError(t, e.api.Client.Status().Patch(context.Background(), n, client.MergeFrom(before)))
	e.programmed(n, e.identity(n), "sw-norouter")
}

func TestPurposeImmutable(t *testing.T) {
	e := newEnv(t)
	ext := e.shared("purpose")
	before := ext.DeepCopy()
	ext.Spec.Purpose = netv1.PurposeAddresses
	ext.Spec.SharedServices = nil
	err := e.api.Client.Patch(context.Background(), ext, client.MergeFrom(before))
	require.ErrorContains(t, err, "purpose is immutable")
}

type countingProgrammer struct {
	netapi.Programmer
	applied atomic.Int64
}

func (p *countingProgrammer) Apply(ctx context.Context, o netapi.Owner, nats []netapi.NAT, lbs []netapi.LB) error {
	p.applied.Add(1)
	return p.Programmer.Apply(ctx, o, nats, lbs)
}

func TestExternalNetworkEventsThatDoNotMatter(t *testing.T) {
	e := newEnv(t)
	counting := &countingProgrammer{Programmer: e.f.Program}
	e.f.Deps.Program = counting
	ext := e.shared("quiet")
	e.run()
	n := e.network("a")
	e.programmed(n, e.identity(n), "sw-quiet")

	settled := func() int64 {
		last := int64(-1)
		require.Eventually(t, func() bool {
			now := counting.applied.Load()
			same := now == last
			last = now
			return same
		}, 10*time.Second, 500*time.Millisecond)
		return last
	}
	applied := settled()

	require.NoError(t, e.api.Client.Get(context.Background(), client.ObjectKeyFromObject(ext), ext))
	before := ext.DeepCopy()
	ext.Status.InUse = 5
	require.NoError(t, e.api.Client.Status().Patch(context.Background(), ext, client.MergeFrom(before)))
	e.api.Create(t, netapitest.ExternalNetwork("quiet-other", "pn", "203.0.113.0/24", "203.0.113.1"))
	require.Equal(t, applied, settled())
}

func TestClusterRouterTurnedOff(t *testing.T) {
	e := newEnv(t)
	ext := e.shared("cluster", func(x *netv1.ExternalNetwork) { x.Spec.SharedServices.AttachClusterRouter = true })
	e.run()
	require.Eventually(t, func() bool { return e.f.Router.Attached(util.DefaultVpc, "sw-cluster") }, 10*time.Second, 50*time.Millisecond)
	e.condition(ext, "True", netv1.ReasonReady)

	before := ext.DeepCopy()
	ext.Spec.SharedServices.AttachClusterRouter = false
	require.NoError(t, e.api.Client.Patch(context.Background(), ext, client.MergeFrom(before)))
	require.Eventually(t, func() bool { return !e.f.Router.Attached(util.DefaultVpc, "sw-cluster") }, 10*time.Second, 50*time.Millisecond)
}

func TestRestorer(t *testing.T) {
	e := newEnv(t)
	e.shared("restore")
	older := e.network("a", attachment("restore", "100.64.200.7"))
	time.Sleep(1100 * time.Millisecond)
	e.network("b", attachment("restore", "100.64.200.7"), attachment("unknown", "100.64.200.8"))

	var claims []netapi.Claim
	for _, restore := range netapi.Restorers() {
		got, err := restore(context.Background(), e.api.Client)
		require.NoError(t, err)
		claims = append(claims, got...)
	}
	require.Equal(t, []netapi.Claim{{Pool: "sw-restore", Key: "Network/" + e.ns + "/" + older.Name, Addresses: []string{"100.64.200.7"}}}, claims)
}

// engineACL is what the Subnet record of the region holds.
func engineACL() []fabricv1.ACL {
	return []fabricv1.ACL{{Direction: "to-lport", Priority: 2000, Match: liveMatch, Action: "drop"}}
}

func TestHandoffWaitsForServicesPort(t *testing.T) {
	e := newEnv(t)
	ext := e.shared("services-handoff")
	n := e.network("handoff")
	t.Setenv("FABRIC_HANDOFF_TRANSIT_SWITCH", "public-transit")
	e.f.Router.Fail(context.DeadlineExceeded)
	e.run()
	identity := e.identity(n)
	require.Never(t, func() bool {
		_, found := e.f.Program.Of(e.owner(n))
		return found
	}, 250*time.Millisecond, 10*time.Millisecond)
	e.f.Router.Fail(nil)
	e.programmed(n, identity, ext.Status.OVNName)
}
