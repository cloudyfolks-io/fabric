package networkpeering_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/netapitest"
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
		if name != "hub" {
			require.Empty(t, parts.PolicyRoutes, "one peering: "+name)
			continue
		}
		// The first two spokes did not ask for each other.
		require.Equal(t, []string{
			dropped("x", "a", "10.2.0.0/16", "10.3.0.0/16"),
			dropped("x", "b", "10.3.0.0/16", "10.2.0.0/16"),
		}, dropsOf(t, parts))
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
		require.Equal(t, []string{
			dropped("x", "a", "10.2.0.0/16", "10.3.0.0/16"),
			dropped("x", "a", "10.2.0.0/16", "10.5.0.0/16"),
			dropped("x", "b", "10.3.0.0/16", "10.2.0.0/16"),
			dropped("x", "b", "10.3.0.0/16", "10.5.0.0/16"),
			dropped("x", "c", "10.4.0.0/16", "10.5.0.0/16"),
			dropped("x", "d", "10.5.0.0/16", "10.2.0.0/16"),
			dropped("x", "d", "10.5.0.0/16", "10.3.0.0/16"),
			dropped("x", "d", "10.5.0.0/16", "10.4.0.0/16"),
		}, dropsOf(t, parts))
	})
}

// dropped is the match of a drop on the router of the hub.
func dropped(namespace, sender, source, destination string) string {
	return fmt.Sprintf(`inport == "%[1]s.hub-%[1]s.%[2]s" && ip4.src == %[3]s && ip4.dst == %[4]s`, namespace, sender, source, destination)
}

func dropsOf(t *testing.T, parts netapi.RouterParts) []string {
	t.Helper()
	var out []string
	for _, r := range parts.PolicyRoutes {
		require.Equal(t, netapi.RouterPolicyPriorityPeeringTransit, r.Priority)
		require.Equal(t, fabricv1.PolicyRouteActionDrop, r.Action)
		out = append(out, r.Match)
	}
	return out
}

// The hub routes to all of its peers, so it drops what a peer sends to another one that
// does not take it back by name, whatever the sender itself asked for.
func TestPartsTransitNeedsConsentOfTheDestination(t *testing.T) {
	// s takes what the hub exports to it. v takes routes.
	objects := func(sender []string, routes []string) []client.Object {
		return named([]client.Object{
			private("x", "hub", "10.1.0.0/16"), private("x", "s", "10.2.0.0/16", "10.7.0.0/16"), private("x", "v", "10.3.0.0/16"),
			side("x", "hub", "", "s", "100.96.0.0/30", 1, nil, []string{"10.3.0.0/16"}),
			side("x", "s", "", "hub", "100.96.0.0/30", 2, sender, nil),
			side("x", "hub", "", "v", "100.96.0.4/30", 3, nil, []string{anyV4, "10.2.0.0/16", "10.7.0.0/16"}),
			side("x", "v", "", "hub", "100.96.0.4/30", 4, routes, nil),
		})
	}
	wide := []string{"10.1.0.0/16", "10.3.0.0/16"}
	toS := func(source string) []string {
		return []string{dropped("x", "v", source, "10.2.0.0/16"), dropped("x", "v", source, "10.7.0.0/16")}
	}
	toV := func(source string) string { return dropped("x", "s", source, "10.3.0.0/16") }

	for name, c := range map[string]struct {
		sender, routes []string
		want           []string
	}{
		"a default route takes nobody":    {sender: wide, routes: []string{anyV4}, want: []string{toV("{10.2.0.0/16, 10.7.0.0/16}")}},
		"one of two ranges of the sender": {sender: wide, routes: []string{"10.1.0.0/16", "10.2.0.0/16"}, want: []string{toV("10.7.0.0/16")}},
		"a part of a range of the sender": {sender: wide, routes: []string{"10.1.0.0/16", "10.2.0.0/17", "10.7.0.0/16"}, want: []string{toV("10.2.128.0/17")}},
		"neither asks for anything":       {want: append([]string{toV("{10.2.0.0/16, 10.7.0.0/16}")}, toS("10.3.0.0/16")...)},
	} {
		t.Run(name, func(t *testing.T) {
			require.ElementsMatch(t, c.want, dropsOf(t, partsOf(t, objects(c.sender, c.routes), "x", "hub")))
		})
	}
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

// A default route would take the answers of a floating address or a port forward away from
// its NAT, so it is refused while an ElasticIP leads into the Network.
func TestPartsDefaultRouteGivesWayToAnElasticIP(t *testing.T) {
	address := netv1.WorkloadRef{Kind: netv1.WorkloadAddress, SubnetRef: &netv1.LocalRef{Name: "web"}, Address: "10.4.0.9"}
	pod := netv1.WorkloadRef{Kind: netv1.WorkloadPod, Name: "vm"}
	for name, spec := range map[string]netv1.ElasticIPSpec{
		"a target":                {Target: &address},
		"a target without subnet": {Target: &pod},
		"a port forward":          {PortForwards: []netv1.PortForward{{Port: 80, Target: address}}},
	} {
		t.Run(name, func(t *testing.T) {
			eip := &netv1.ElasticIP{Spec: spec}
			eip.Namespace, eip.Name = "x", "public"
			subnet := netapitest.Subnet("x", "web", "c", "10.4.0.0/24")
			record := &fabricv1.Subnet{Spec: fabricv1.SubnetSpec{Vpc: "x.c"}}
			record.Name = "web-record"
			ip := &fabricv1.IP{Spec: fabricv1.IPSpec{Namespace: "x", PodName: "vm", Subnet: "web-record"}}
			ip.Name = "vm.x"
			objs := append(named(hubAndSpokes("x")), eip, subnet, record, ip)
			require.Equal(t, []string{"10.1.0.0/16", "10.2.0.0/16", "10.3.0.0/16"}, cidrsOf(partsOf(t, objs, "x", "c")))
		})
	}
}
