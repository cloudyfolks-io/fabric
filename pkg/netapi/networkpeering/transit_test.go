package networkpeering_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/networkpeering"
)

const (
	anyV4    = "0.0.0.0/0"
	platform = "kube-system"
)

// side is one NetworkPeering of a hub and spoke test.
func side(namespace, network, peerNamespace, peer, connect string, age int, routes, exports []string) *netv1.NetworkPeering {
	p := peering(namespace, network, peerNamespace, peer, connect, age)
	p.Spec.Routes, p.Spec.Exports = routes, exports
	return p
}

func private(namespace, name string, cidrs ...string) *netv1.Network {
	n := network(namespace, name, cidrs...)
	n.Spec.InternetAccess = netv1.InternetAccessPrivate
	return n
}

// hubAndSpokes are a hub and three spokes of one namespace. The first two spokes leave by
// themselves and reach the third through the hub; the third also leaves through the hub.
func hubAndSpokes(namespace string) []client.Object {
	hub := private(namespace, "hub", "10.1.0.0/16")
	a, b, c := private(namespace, "a", "10.2.0.0/16"), private(namespace, "b", "10.3.0.0/16"), private(namespace, "c", "10.4.0.0/16")
	return []client.Object{
		hub, a, b, c,
		side(namespace, "hub", "", "a", "100.96.0.0/30", 1, nil, []string{"10.4.0.0/16"}),
		side(namespace, "a", "", "hub", "100.96.0.0/30", 2, []string{"10.1.0.0/16", "10.4.0.0/16"}, nil),
		side(namespace, "hub", "", "b", "100.96.0.4/30", 3, nil, []string{"10.4.0.0/16"}),
		side(namespace, "b", "", "hub", "100.96.0.4/30", 4, []string{"10.1.0.0/16", "10.4.0.0/16"}, nil),
		side(namespace, "hub", "", "c", "100.96.0.8/30", 5, nil, []string{anyV4, "10.2.0.0/16", "10.3.0.0/16"}),
		side(namespace, "c", "", "hub", "100.96.0.8/30", 6, []string{anyV4, "10.1.0.0/16", "10.2.0.0/16", "10.3.0.0/16"}, nil),
	}
}

// sidesOf renames the sides of hubAndSpokes, whose names are all x.
func named(objs []client.Object) []client.Object {
	for _, o := range objs {
		if p, ok := o.(*netv1.NetworkPeering); ok {
			p.Name = p.Spec.NetworkRef.Name + "-" + p.Spec.PeerRef.Name
		}
	}
	return objs
}

func partsOf(t *testing.T, objs []client.Object, namespace, name string) netapi.RouterParts {
	t.Helper()
	scheme, err := netapi.NewScheme()
	require.NoError(t, err)
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(copies(objs)...).Build()
	n := &netv1.Network{}
	require.NoError(t, c.Get(context.Background(), client.ObjectKey{Namespace: namespace, Name: name}, n))
	parts, err := networkpeering.Parts(context.Background(), c, n)
	require.NoError(t, err)
	return parts
}

func cidrsOf(parts netapi.RouterParts) []string {
	var out []string
	for _, r := range parts.StaticRoutes {
		out = append(out, r.CIDR)
	}
	return out
}

func TestPartsTransit(t *testing.T) {
	objs := named(hubAndSpokes("x"))
	for name, want := range map[string][]string{
		"hub": {"10.2.0.0/16", "10.3.0.0/16", "10.4.0.0/16"},
		"a":   {"10.1.0.0/16", "10.4.0.0/16"},
		"b":   {"10.1.0.0/16", "10.4.0.0/16"},
		"c":   {anyV4, "10.1.0.0/16", "10.2.0.0/16", "10.3.0.0/16"},
	} {
		parts := partsOf(t, objs, "x", name)
		require.Equal(t, want, cidrsOf(parts), name)
		require.Empty(t, parts.PolicyRoutes, "every pair agreed: "+name)
	}
}

func TestPartsNoTransitWithoutConsent(t *testing.T) {
	t.Run("an export that is not named gives nothing", func(t *testing.T) {
		objs := named(hubAndSpokes("x"))
		objs = append(objs[:5:5], objs[6:]...) // without the side of a
		parts := partsOf(t, objs, "x", "a")
		require.Equal(t, []string{"10.1.0.0/16"}, cidrsOf(parts))
	})
	t.Run("a range that is named and not exported gives nothing", func(t *testing.T) {
		ta, hub, other := private("ta", "a", "10.2.0.0/16"), private("th", "hub", "10.1.0.0/16"), private("tc", "c", "10.4.0.0/16")
		parts := partsOf(t, []client.Object{
			ta, hub, other,
			side("ta", "a", "th", "hub", "100.96.0.0/30", 1, []string{anyV4, "10.4.0.0/16"}, nil),
			side("th", "hub", "ta", "a", "", 2, nil, nil),
			side("th", "hub", "tc", "c", "100.96.0.4/30", 3, nil, nil),
			side("tc", "c", "th", "hub", "", 4, nil, nil),
		}, "ta", "a")
		require.Equal(t, []string{"10.1.0.0/16"}, cidrsOf(parts))
	})
	t.Run("a tenant exports no default route and no public range", func(t *testing.T) {
		a, b := private("ta", "a", "10.2.0.0/16"), private("tb", "b", "10.3.0.0/16")
		parts := partsOf(t, []client.Object{
			a, b,
			side("ta", "a", "tb", "b", "100.96.0.0/30", 1, []string{anyV4, "1.0.0.0/8", "10.9.0.0/16"}, nil),
			side("tb", "b", "ta", "a", "", 2, nil, []string{anyV4, "1.0.0.0/8", "10.9.0.0/16"}),
		}, "ta", "a")
		require.Equal(t, []string{"10.3.0.0/16", "10.9.0.0/16"}, cidrsOf(parts))
	})
	t.Run("a default export does not open a peer that did not take the range", func(t *testing.T) {
		objs := named(hubAndSpokes("x"))
		d := private("x", "d", "10.5.0.0/16")
		objs = append(objs, d, peering("x", "hub", "", "d", "100.96.0.12/30", 7))
		parts := partsOf(t, objs, "x", "hub")
		require.Equal(t, []fabricv1.PolicyRoute{{
			Priority: netapi.RouterPolicyPriorityPeeringTransit, Match: `inport == "x.hub-x.c" && ip4.dst == 10.5.0.0/16`,
			Action: fabricv1.PolicyRouteActionDrop,
		}}, parts.PolicyRoutes)
	})
}

func TestPartsDefaultRoute(t *testing.T) {
	spoke := func() []client.Object {
		return named(hubAndSpokes("x"))
	}
	for name, change := range map[string]func(*netv1.Network) []client.Object{
		"internetAccess Shared": func(c *netv1.Network) []client.Object { c.Spec.InternetAccess = netv1.InternetAccessShared; return nil },
		"externalNetworkRefs": func(c *netv1.Network) []client.Object {
			c.Spec.ExternalNetworkRefs = []netv1.LocalRef{{Name: "e"}}
			return nil
		},
		"an InternetGateway": func(*netv1.Network) []client.Object {
			g := &netv1.InternetGateway{Spec: netv1.InternetGatewaySpec{NetworkRef: netv1.LocalRef{Name: "c"}, ElasticIPRef: netv1.LocalRef{Name: "ip"}}}
			g.Namespace, g.Name = "x", "own"
			return []client.Object{g}
		},
	} {
		t.Run(name, func(t *testing.T) {
			objs := spoke()
			objs = append(objs, change(objs[3].(*netv1.Network))...)
			require.Equal(t, []string{"10.1.0.0/16", "10.2.0.0/16", "10.3.0.0/16"}, cidrsOf(partsOf(t, objs, "x", "c")))
		})
	}
	t.Run("a default route does not give way to a narrower one", func(t *testing.T) {
		objs := spoke()
		q := private("x", "q", "10.6.0.0/16")
		objs = append(objs, q, peering("x", "c", "", "q", "100.96.0.12/30", 7))
		require.Equal(t, []string{anyV4, "10.1.0.0/16", "10.2.0.0/16", "10.3.0.0/16", "10.6.0.0/16"}, cidrsOf(partsOf(t, objs, "x", "c")))
	})
}

// Two peerings that give one range: the older one keeps it. A range of the taker's own
// Network is never taken.
func TestPartsExportConflicts(t *testing.T) {
	spoke := private("x", "s", "10.4.0.0/16")
	one, two := private("x", "one", "10.1.0.0/16"), private("x", "two", "10.2.0.0/16")
	exports := []string{anyV4, "10.9.0.0/16", "10.0.0.0/8"}
	routes := []string{anyV4, "10.9.0.0/16", "10.0.0.0/8"}
	parts := partsOf(t, named([]client.Object{
		spoke, one, two,
		side("x", "s", "", "one", "100.96.0.0/30", 1, routes, nil), side("x", "one", "", "s", "100.96.0.0/30", 2, nil, exports),
		side("x", "s", "", "two", "100.96.0.4/30", 3, []string{anyV4, "10.9.0.0/16", "10.2.0.0/16"}, nil),
		side("x", "two", "", "s", "100.96.0.4/30", 4, nil, exports),
	}), "x", "s")
	require.Equal(t, []fabricv1.StaticRoute{
		route(anyV4, "100.96.0.1"), route("10.1.0.0/16", "100.96.0.1"), route("10.2.0.0/16", "100.96.0.6"), route("10.9.0.0/16", "100.96.0.1"),
	}, parts.StaticRoutes)
}
