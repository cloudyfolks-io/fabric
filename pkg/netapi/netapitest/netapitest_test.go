package netapitest_test

import (
	"context"
	"errors"
	"net/netip"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/netapitest"
)

func TestMain(m *testing.M) { netapitest.Main(m) }

func TestObjects(t *testing.T) {
	api := netapitest.Start(t)
	ns := api.Namespace(t)
	api.Create(t,
		netapitest.Network(ns, "n", "10.0.0.0/16"),
		netapitest.Subnet(ns, "s", "n", "10.0.1.0/24"),
		netapitest.SecurityGroup(ns, "g"),
		netapitest.ElasticIP(ns, "e"),
		netapitest.LoadBalancer(ns, "l", "e"),
		netapitest.InternetGateway(ns, "i", "n", "e"),
		netapitest.NetworkPeering(ns, "p", "n", "other", "n"),
		netapitest.DNSZone(ns, "z", "example.internal"),
		netapitest.PrivateIP(ns, "v", "s"),
		netapitest.IPPool(ns, "o", "s", "10.0.1.10"),
		netapitest.IPAllocation(ns, "a", "s", "10.0.1.20"),
		netapitest.ProviderNetwork(ns),
		netapitest.ExternalNetwork(ns, ns, "192.0.2.0/24", "192.0.2.1"),
		netapitest.EgressGateway(ns, ns, "shared", "192.0.2.10"),
		netapitest.BGPConfiguration(ns, "192.0.2.2"),
	)
}

// program is the smallest controller that uses the fixture.
func program(mgr manager.Manager, d *netapi.Deps) error {
	return ctrl.NewControllerManagedBy(mgr).For(&netv1.ElasticIP{}).Named("program").Complete(&reconciler{mgr.GetClient(), d})
}

type reconciler struct {
	client client.Client
	deps   *netapi.Deps
}

func (r *reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	eip := &netv1.ElasticIP{}
	if err := r.client.Get(ctx, req.NamespacedName, eip); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	before := eip.DeepCopy()
	owner := netapi.Owner{Kind: "ElasticIP", Namespace: eip.Namespace, Name: eip.Name, UID: eip.UID}
	claim, err := r.deps.Addresses.Claim(ctx, netapi.Claim{Pool: eip.Namespace, Key: eip.Name})
	if err != nil {
		return ctrl.Result{}, err
	}
	if err := r.deps.Program.Apply(ctx, owner, []netapi.NAT{{ExternalIP: claim.Addresses[0]}}, nil); err != nil {
		return ctrl.Result{}, err
	}
	eip.Status.Addresses = claim.Addresses
	netapi.Ready(&eip.Status.Status, eip.Generation)
	return ctrl.Result{}, netapi.Publish(ctx, r.client, eip, before)
}

func TestRun(t *testing.T) {
	api := netapitest.Start(t)
	ns := api.Namespace(t)
	f := netapitest.NewDeps(t)
	f.Addresses.Add(ns, "192.0.2.10")
	api.Run(t, f.Deps, program)

	eip := netapitest.ElasticIP(ns, "e")
	api.Create(t, eip)
	api.Eventually(t, eip, func() bool { return meta.IsStatusConditionTrue(eip.Status.Conditions, netv1.ConditionReady) })
	require.Equal(t, []string{"192.0.2.10"}, eip.Status.Addresses)
	rows, ok := f.Program.Of(netapi.Owner{Kind: "ElasticIP", Namespace: ns, Name: "e", UID: eip.UID})
	require.True(t, ok)
	require.Equal(t, "192.0.2.10", rows.NATs[0].ExternalIP)
}

func TestNB(t *testing.T) {
	f := netapitest.NewDeps(t)
	require.NoError(t, f.OVN.CreateLogicalRouter("r"))
	lr, err := f.OVN.GetLogicalRouter("r", false)
	require.NoError(t, err)
	require.Equal(t, "r", lr.Name)
	global, err := f.OVN.GetNbGlobal()
	require.NoError(t, err)
	require.NotEmpty(t, global.UUID)
}

func TestAddresses(t *testing.T) {
	ctx := context.Background()
	a := &netapitest.Addresses{}
	a.Add("p", "192.0.2.1", "192.0.2.2")
	claim := func(key string, addresses ...string) ([]string, error) {
		c, err := a.Claim(ctx, netapi.Claim{Pool: "p", Key: key, Addresses: addresses})
		return c.Addresses, err
	}
	refusal := func(err error) string {
		var r *netapi.Refusal
		require.ErrorAs(t, err, &r)
		return r.Reason
	}

	got, err := claim("fixed", "192.0.2.1")
	require.NoError(t, err)
	require.Equal(t, []string{"192.0.2.1"}, got)
	got, err = claim("any")
	require.NoError(t, err)
	require.Equal(t, []string{"192.0.2.2"}, got, "a fixed address is not handed out again")
	_, err = claim("other", "192.0.2.2")
	require.Equal(t, netv1.ReasonAddressInUse, refusal(err))
	_, err = claim("other")
	require.Equal(t, netv1.ReasonAddressExhausted, refusal(err))

	a.Release("p", "any")
	got, err = claim("other")
	require.NoError(t, err)
	require.Equal(t, []string{"192.0.2.2"}, got)
	held, ok := a.Held("p", "other")
	require.True(t, ok)
	require.NotEmpty(t, held.MAC)

	a.Fail(errors.New("down"))
	_, err = claim("other")
	require.EqualError(t, err, "down")
}

func TestRouterPorts(t *testing.T) {
	r := &netapitest.RouterPorts{}
	address := netip.MustParseAddr("192.0.2.5")
	r.SetAddresses(address)
	require.NoError(t, r.EnsureRouter("r", netapi.Owner{Kind: "Network"}))
	port, addresses, err := r.AttachExternal("r", "ext")
	require.NoError(t, err)
	require.Equal(t, "r-ext", port)
	require.Equal(t, []netip.Addr{address}, addresses)
	require.NoError(t, r.Announce("r", "ext", address))
	require.True(t, r.Attached("r", "ext"))
	require.Equal(t, "r", r.AnnouncedBy(address))
	owner, ok := r.Router("r")
	require.True(t, ok)
	require.Equal(t, "Network", owner.Kind)
	require.NoError(t, r.DetachExternal("r", "ext"))
	require.NoError(t, r.DeleteRouter("r", owner))
	require.False(t, r.Attached("r", "ext"))
}
