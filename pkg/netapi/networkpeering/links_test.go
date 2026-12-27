package networkpeering_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/netapitest"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/networkpeering"
)

func network(namespace, name string, cidrs ...string) *netv1.Network {
	n := netapitest.Network(namespace, name, cidrs...)
	n.Status.OVNName = namespace + "." + name
	return n
}

// peering has no peer namespace when it is its own.
func peering(namespace, network, peerNamespace, peer, connect string, age int) *netv1.NetworkPeering {
	p := netapitest.NetworkPeering(namespace, network+"-"+peer, network, peerNamespace, peer)
	p.UID = types.UID(namespace + "/" + p.Name)
	p.CreationTimestamp = metav1.NewTime(time.Unix(int64(1000+age), 0))
	p.Status.ConnectCIDR = connect
	return p
}

func vpc(name string, peerings ...fabricv1.VpcPeering) *fabricv1.Vpc {
	v := &fabricv1.Vpc{ObjectMeta: metav1.ObjectMeta{Name: name}}
	for i := range peerings {
		v.Spec.VpcPeerings = append(v.Spec.VpcPeerings, &peerings[i])
	}
	return v
}

func peer(remote, address string) fabricv1.VpcPeering {
	return fabricv1.VpcPeering{RemoteVpc: remote, LocalConnectIP: address}
}

func route(cidr, nextHop string) fabricv1.StaticRoute {
	return fabricv1.StaticRoute{Policy: fabricv1.PolicyDst, CIDR: cidr, NextHopIP: nextHop}
}

func TestParts(t *testing.T) {
	a := network("x", "a", "10.1.0.0/16")
	b := network("x", "b", "10.2.0.0/16", "10.3.0.0/16", "fd00:2::/64")
	other := network("y", "b", "10.2.0.0/16", "10.3.0.0/16")
	refused := network("x", "b", "10.2.0.0/16")
	netapi.Refuse(&refused.Status.Status, 1, netv1.ReasonConflict, "")
	filtered := peering("x", "a", "", "b", "100.96.0.4/30", 1)
	filtered.Spec.Routes = []string{"10.3.0.0/16", "10.2.5.0/24", "192.168.0.0/16"}
	deleting := peering("x", "a", "", "b", "100.96.0.4/30", 1)
	deleting.DeletionTimestamp, deleting.Finalizers = &metav1.Time{Time: time.Unix(2000, 0)}, []string{"test/hold"}

	linked := netapi.RouterParts{
		Peerings:     []fabricv1.VpcPeering{peer("x.b", "100.96.0.5/30")},
		StaticRoutes: []fabricv1.StaticRoute{route("10.2.0.0/16", "100.96.0.6"), route("10.3.0.0/16", "100.96.0.6")},
	}
	across := netapi.RouterParts{
		Peerings:     []fabricv1.VpcPeering{peer("y.b", "100.96.0.5/30")},
		StaticRoutes: linked.StaticRoutes,
	}
	// A working Network whose last edit is refused.
	edited := network("x", "b", "10.2.0.0/16", "10.9.0.0/16")
	unobserved := edited.DeepCopy()
	unobserved.Status.AcceptedCIDRs = []string{"10.2.0.0/16"}
	netapi.Refuse(&edited.Status.Status, 1, netv1.ReasonCIDRReserved, "")
	unprogrammed := edited.DeepCopy()
	unprogrammed.Status.OVNName = ""
	record := func(name string, p fabricv1.VpcPeering, routes ...fabricv1.StaticRoute) *fabricv1.Vpc {
		v := vpc(name, p)
		for i := range routes {
			v.Spec.StaticRoutes = append(v.Spec.StaticRoutes, &routes[i])
		}
		return v
	}
	recordA := record("x.a", peer("x.b", "100.96.0.5/30"), route("10.2.0.0/16", "100.96.0.6"))

	for name, tc := range map[string]struct {
		of      *netv1.Network
		objects []client.Object
		want    netapi.RouterParts
	}{
		"one object in a namespace": {a, []client.Object{b, peering("x", "a", "", "b", "100.96.0.4/30", 1)}, linked},
		"an unobserved addition cannot become a retained route": {a, []client.Object{
			unobserved, peering("x", "a", "", "b", "100.96.0.4/30", 1), recordA,
		}, netapi.RouterParts{
			Peerings:     linked.Peerings,
			StaticRoutes: []fabricv1.StaticRoute{route("10.2.0.0/16", "100.96.0.6")},
		}},
		"the named side": {b, []client.Object{a, peering("x", "a", "", "b", "100.96.0.4/30", 1)}, netapi.RouterParts{
			Peerings:     []fabricv1.VpcPeering{peer("x.a", "100.96.0.6/30")},
			StaticRoutes: []fabricv1.StaticRoute{route("10.1.0.0/16", "100.96.0.5")},
		}},
		"no connect range yet":                 {a, []client.Object{b, peering("x", "a", "", "b", "", 1)}, netapi.RouterParts{}},
		"one side across namespaces":           {a, []client.Object{other, peering("x", "a", "y", "b", "100.96.0.4/30", 1)}, netapi.RouterParts{}},
		"both sides across namespaces":         {a, []client.Object{other, peering("x", "a", "y", "b", "100.96.0.4/30", 1), peering("y", "b", "x", "a", "", 2)}, across},
		"the other side names a third Network": {a, []client.Object{other, peering("x", "a", "y", "b", "100.96.0.4/30", 1), peering("y", "b", "x", "c", "", 2)}, netapi.RouterParts{}},
		"a deleted object":                     {a, []client.Object{b, deleting}, netapi.RouterParts{}},
		"a refused Network":                    {a, []client.Object{refused, peering("x", "a", "", "b", "100.96.0.4/30", 1)}, netapi.RouterParts{}},
		"a Network refused after it was programmed keeps the recorded routes": {a, []client.Object{
			edited, peering("x", "a", "", "b", "100.96.0.4/30", 1), recordA,
		}, netapi.RouterParts{
			Peerings:     linked.Peerings,
			StaticRoutes: []fabricv1.StaticRoute{route("10.2.0.0/16", "100.96.0.6")},
		}},
		"a refused Network that never had a record name": {a, []client.Object{
			unprogrammed, peering("x", "a", "", "b", "100.96.0.4/30", 1), recordA,
		}, netapi.RouterParts{}},
		"routes filter the import": {a, []client.Object{b, filtered}, netapi.RouterParts{
			Peerings:     linked.Peerings,
			StaticRoutes: []fabricv1.StaticRoute{route("10.2.5.0/24", "100.96.0.6"), route("10.3.0.0/16", "100.96.0.6")},
		}},
		// The records of a running region hold both ends; no status exists yet.
		"adopts the records": {a, []client.Object{
			b, peering("x", "a", "", "b", "", 1),
			vpc("x.a", peer("x.b", "169.254.0.10/30")), vpc("x.b", peer("x.a", "169.254.0.9/30")),
		}, netapi.RouterParts{
			Peerings:     []fabricv1.VpcPeering{peer("x.b", "169.254.0.10/30")},
			StaticRoutes: []fabricv1.StaticRoute{route("10.2.0.0/16", "169.254.0.9"), route("10.3.0.0/16", "169.254.0.9")},
		}},
		"takes the address the other record leaves": {a, []client.Object{
			b, peering("x", "a", "", "b", "", 1), vpc("x.b", peer("x.a", "169.254.0.9/30")),
		}, netapi.RouterParts{
			Peerings:     []fabricv1.VpcPeering{peer("x.b", "169.254.0.10/30")},
			StaticRoutes: []fabricv1.StaticRoute{route("10.2.0.0/16", "169.254.0.9"), route("10.3.0.0/16", "169.254.0.9")},
		}},
	} {
		t.Run(name, func(t *testing.T) {
			scheme, err := netapi.NewScheme()
			require.NoError(t, err)
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(copies(tc.objects)...).Build()
			got, err := networkpeering.Parts(context.Background(), c, tc.of)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

// A peer may add ranges at any time. They must not move traffic of the router's own Network
// or of its other peerings, even when the peer's pair is the oldest.
func TestPartsNewRanges(t *testing.T) {
	a := network("ta", "a", "10.0.0.0/16")
	evil := network("evil", "n", "10.9.0.0/16", "10.2.0.0/16", "10.3.5.0/24", "10.0.0.128/25", "10.7.0.0/16")
	c := network("tc", "c", "10.2.0.0/16")
	d := network("td", "d", "10.3.0.0/16")

	toEvil := peering("ta", "a", "evil", "n", "100.96.0.0/30", 1)
	toEvil.Status.Routes = []string{"10.9.0.0/16"}
	toC := peering("ta", "a", "tc", "c", "100.96.0.4/30", 2)
	toC.Status.Routes = []string{"10.2.0.0/16"}
	// Only the record holds the route to d.
	record := vpc("ta.a", peer("td.d", "100.96.0.9/30"))
	record.Spec.StaticRoutes = []*fabricv1.StaticRoute{{Policy: fabricv1.PolicyDst, CIDR: "10.3.0.0/16", NextHopIP: "100.96.0.10"}}

	scheme, err := netapi.NewScheme()
	require.NoError(t, err)
	client := fake.NewClientBuilder().WithScheme(scheme).WithObjects(copies([]client.Object{
		evil, c, d, record,
		toEvil, peering("evil", "n", "ta", "a", "", 4),
		toC, peering("tc", "c", "ta", "a", "", 5),
		peering("ta", "a", "td", "d", "100.96.0.8/30", 3), peering("td", "d", "ta", "a", "", 6),
	})...).Build()

	parts, err := networkpeering.Parts(context.Background(), client, a)
	require.NoError(t, err)
	require.Equal(t, []fabricv1.StaticRoute{
		route("10.2.0.0/16", "100.96.0.6"),
		route("10.3.0.0/16", "100.96.0.10"),
		route("10.7.0.0/16", "100.96.0.1"),
		route("10.9.0.0/16", "100.96.0.1"),
	}, parts.StaticRoutes)
}

func copies(objs []client.Object) []client.Object {
	out := make([]client.Object, len(objs))
	for i, o := range objs {
		out[i] = o.DeepCopyObject().(client.Object)
	}
	return out
}

// A route wins over the way to the internet, so a tenant cannot take public ranges from a
// peer by adding them to its Network. A platform Network can give them.
func TestPartsPublicRanges(t *testing.T) {
	a := network("x", "a", "10.1.0.0/16")
	for namespace, want := range map[string][]string{
		"y":           {"10.2.0.0/16"},
		"kube-system": {"1.0.0.0/8", "10.2.0.0/16", "128.0.0.0/1"},
	} {
		t.Run(namespace, func(t *testing.T) {
			b := network(namespace, "b", "10.2.0.0/16", "128.0.0.0/1", "1.0.0.0/8")
			scheme, err := netapi.NewScheme()
			require.NoError(t, err)
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(copies([]client.Object{
				b, peering("x", "a", namespace, "b", "100.96.0.4/30", 1), peering(namespace, "b", "x", "a", "", 2),
			})...).Build()

			parts, err := networkpeering.Parts(context.Background(), c, a)
			require.NoError(t, err)
			var got []string
			for _, r := range parts.StaticRoutes {
				got = append(got, r.CIDR)
			}
			require.Equal(t, want, got)
		})
	}
}
