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
	for name, tc := range map[string]struct {
		of      *netv1.Network
		objects []client.Object
		want    netapi.RouterParts
	}{
		"one object in a namespace": {a, []client.Object{b, peering("x", "a", "", "b", "100.96.0.4/30", 1)}, linked},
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

func copies(objs []client.Object) []client.Object {
	out := make([]client.Object, len(objs))
	for i, o := range objs {
		out[i] = o.DeepCopyObject().(client.Object)
	}
	return out
}
