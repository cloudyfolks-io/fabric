package sweep

import (
	"context"
	"net/netip"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/feature/portforward"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/netapitest"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/program"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
)

func TestMain(m *testing.M) { netapitest.Main(m) }

var ctx = context.Background()

func record(obj client.Object, name string, owner netapi.Owner) client.Object {
	obj.SetName(name)
	obj.SetLabels(map[string]string{
		netv1.LabelOwnerKind: owner.Kind, netv1.LabelOwnerNamespace: owner.Namespace,
		netv1.LabelOwnerName: owner.Name, netv1.LabelOwnerUID: string(owner.UID),
	})
	return obj
}

func exists(t *testing.T, c client.Client, obj client.Object) bool {
	t.Helper()
	err := c.Get(ctx, client.ObjectKeyFromObject(obj), obj)
	if k8serrors.IsNotFound(err) {
		return false
	}
	require.NoError(t, err)
	return true
}

type fixture struct {
	api     *netapitest.API
	f       *netapitest.Fixture
	sweeper *sweeper
	deleted []string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	x := &fixture{api: netapitest.Start(t), f: netapitest.NewDeps(t)}
	x.f.Deps.Program = program.New(x.f.OVN, x.f.Deps.Config)
	require.NoError(t, x.f.OVN.CreateLogicalRouter("router"))
	watching, err := client.NewWithWatch(x.api.Config, client.Options{Scheme: x.api.Scheme})
	require.NoError(t, err)
	c := interceptor.NewClient(watching, interceptor.Funcs{
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			x.deleted = append(x.deleted, obj.GetName())
			return c.Delete(ctx, obj, opts...)
		},
	})
	x.sweeper = &sweeper{client: c, scheme: x.api.Scheme, deps: x.f.Deps, now: func() time.Time { return time.Now().Add(time.Hour) }}
	return x
}

func (x *fixture) rows(t *testing.T) []netapi.Owner {
	t.Helper()
	owners, err := program.Owners(x.f.OVN)
	require.NoError(t, err)
	return owners
}

func TestSweepRemovesWhatGoneObjectsLeft(t *testing.T) {
	x := newFixture(t)
	ns := x.api.Namespace(t)
	live := netapitest.ElasticIP(ns, "live")
	x.api.Create(t, live)

	gone := netapi.Owner{Kind: "ElasticIP", Namespace: ns, Name: "gone", UID: "uid-gone"}
	// The object of this owner was made again: its rows stay until it is gone too.
	again := netapi.Owner{Kind: "ElasticIP", Namespace: ns, Name: "live", UID: "uid-before"}
	for i, owner := range []netapi.Owner{gone, again} {
		address := []string{"203.0.113.3", "203.0.113.4"}[i]
		require.NoError(t, x.f.Deps.Program.Apply(ctx, owner, []netapi.NAT{{Router: "router", Type: ovnnb.NATTypeSNAT, ExternalIP: address, LogicalIP: "10.0.0.0/24"}}, nil))
	}

	network := netapi.Owner{Kind: "Network", Namespace: ns, Name: "gone", UID: "uid-net"}
	group := netapi.Owner{Kind: "SecurityGroup", Namespace: ns, Name: "gone", UID: "uid-sg"}
	vpc := record(&fabricv1.Vpc{}, "sweep-vpc", network)
	subnet := record(&fabricv1.Subnet{Spec: fabricv1.SubnetSpec{CIDRBlock: "10.0.0.0/24"}}, "sweep-subnet",
		netapi.Owner{Kind: "Subnet", Namespace: ns, Name: "gone", UID: "uid-subnet"})
	sg := record(&fabricv1.SecurityGroup{}, "sweep-group", group)
	kept := record(&fabricv1.Vpc{}, "sweep-kept", netapi.Owner{Kind: "ElasticIP", Namespace: ns, Name: "live", UID: "uid-before"})
	unknown := record(&fabricv1.Vpc{}, "sweep-unknown", netapi.Owner{Kind: "Gadget", Namespace: ns, Name: "gone", UID: "uid-x"})
	plain := &fabricv1.Vpc{ObjectMeta: metav1.ObjectMeta{Name: "sweep-plain"}}
	x.api.Create(t, vpc, subnet, sg, kept, unknown, plain)

	require.NoError(t, x.sweeper.sweep(ctx))

	require.Equal(t, []netapi.Owner{again}, x.rows(t))
	require.Equal(t, []string{"sweep-group", "sweep-subnet", "sweep-vpc"}, x.deleted)
	require.True(t, exists(t, x.api.Client, kept))
	require.True(t, exists(t, x.api.Client, unknown))
	require.True(t, exists(t, x.api.Client, plain))
}

func TestSweepSparesYoungRecords(t *testing.T) {
	x := newFixture(t)
	x.sweeper.now = time.Now
	vpc := record(&fabricv1.Vpc{}, "sweep-young", netapi.Owner{Kind: "Network", Namespace: x.api.Namespace(t), Name: "gone", UID: "uid"})
	x.api.Create(t, vpc)

	require.NoError(t, x.sweeper.sweep(ctx))

	require.True(t, exists(t, x.api.Client, vpc))
	require.NoError(t, x.api.Client.Delete(ctx, vpc))
}

func TestSweepInDryRunRemovesNothing(t *testing.T) {
	x := newFixture(t)
	cfg := netapi.DefaultConfig()
	owner := netapi.Owner{Kind: "ElasticIP", Namespace: x.api.Namespace(t), Name: "gone", UID: "uid"}
	require.NoError(t, x.f.Deps.Program.Apply(ctx, owner, []netapi.NAT{{Router: "router", Type: ovnnb.NATTypeSNAT, ExternalIP: "203.0.113.3", LogicalIP: "10.0.0.0/24"}}, nil))
	vpc := record(&fabricv1.Vpc{}, "sweep-dry", owner)
	x.api.Create(t, vpc)
	cfg.DryRun = true
	x.f.SetConfig(cfg)

	require.NoError(t, x.sweeper.sweep(ctx))

	require.Equal(t, []netapi.Owner{owner}, x.rows(t))
	require.True(t, exists(t, x.api.Client, vpc))
	require.NoError(t, x.api.Client.Delete(ctx, vpc))
}

func TestSweepSparesAVlanInUse(t *testing.T) {
	x := newFixture(t)
	gone := netapi.Owner{Kind: "ExternalNetwork", Name: "sweep-gone", UID: "uid"}
	used := record(&fabricv1.Vlan{Spec: fabricv1.VlanSpec{ID: 7, Provider: "p"}}, "sweep-vlan-used", gone)
	unused := record(&fabricv1.Vlan{Spec: fabricv1.VlanSpec{ID: 8, Provider: "p"}}, "sweep-vlan-unused", gone)
	subnet := &fabricv1.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "sweep-on-vlan"}, Spec: fabricv1.SubnetSpec{CIDRBlock: "192.0.2.0/24", Vlan: "sweep-vlan-used"}}
	x.api.Create(t, used, unused, subnet)

	require.NoError(t, x.sweeper.sweep(ctx))
	require.True(t, exists(t, x.api.Client, used))
	require.False(t, exists(t, x.api.Client, unused))
}

func TestSweepRemovesForwardsOfAGoneElasticIP(t *testing.T) {
	x := newFixture(t)
	owner := netapi.Owner{Kind: "ElasticIP", Namespace: x.api.Namespace(t), Name: "gone", UID: "uid"}
	require.NoError(t, portforward.Sync(x.f.OVN, owner, "router", netip.MustParseAddr("203.0.113.9"),
		[]portforward.Rule{{Protocol: netv1.ProtocolTCP, Port: 22, Backend: netip.MustParseAddr("10.0.0.5")}}, nil))

	require.NoError(t, x.sweeper.sweep(ctx))
	lbs, err := x.f.OVN.ListLoadBalancers(nil)
	require.NoError(t, err)
	require.Empty(t, lbs)
}
