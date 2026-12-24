package sharedservices_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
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
	n := e.network("a")
	e.run()

	e.condition(notExcluded, "False", netv1.ReasonInvalid)
	e.condition(outside, "False", netv1.ReasonInvalid)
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

	require.NoError(t, e.api.Client.Delete(context.Background(), n))
	e.gone(n)
	_, ok := e.f.Program.Of(e.owner(n))
	require.False(t, ok)
	require.False(t, e.f.Router.Attached("lr-a", "sw-del"))
	_, ok = e.f.Addresses.Held("sw-del", "Network/"+e.ns+"/a")
	require.False(t, ok)
}

func TestExternalNetworkDeletion(t *testing.T) {
	e := newEnv(t)
	ext := e.shared("drop", func(x *netv1.ExternalNetwork) { x.Spec.SharedServices.AttachClusterRouter = true })
	e.run()
	n := e.network("a")
	identity := e.identity(n)
	e.programmed(n, identity, "sw-drop")
	require.Eventually(t, func() bool { return e.f.Router.Attached(util.DefaultVpc, "sw-drop") }, 10*time.Second, 50*time.Millisecond)

	require.NoError(t, e.api.Client.Delete(context.Background(), ext))
	e.gone(ext)
	e.api.Eventually(t, n, func() bool { return len(n.Status.SharedServices) == 0 && len(n.Finalizers) == 0 })
	_, ok := e.f.Program.Of(e.owner(n))
	require.False(t, ok)
	require.False(t, e.f.Router.Attached("lr-a", "sw-drop"))
	require.False(t, e.f.Router.Attached(util.DefaultVpc, "sw-drop"))
	require.Empty(t, e.acls("sw-drop"))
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
