package networkpeering_test

import (
	"context"
	"fmt"
	"net/netip"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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

func TestPartsFrozenTransit(t *testing.T) {
	const direct, beyond = "10.2.5.0/24", "10.8.0.0/16"
	// A refused edit must not add another direct range or keep a revoked
	// transit route. A narrow, already working direct route can stay.
	for _, refused := range []string{"spoke", "hub"} {
		t.Run(refused, func(t *testing.T) {
			spoke := private("tenant", "spoke", "10.1.0.0/16")
			hub := private(platform, "hub", "10.2.0.0/16", "10.7.0.0/16")
			n := spoke
			if refused == "hub" {
				n = hub
			}
			netapi.Refuse(&n.Status.Status, 1, netv1.ReasonCIDRReserved, "")
			record := vpc(spoke.Status.OVNName, peer(hub.Status.OVNName, "100.96.0.5/30"))
			record.Spec.StaticRoutes = []*fabricv1.StaticRoute{
				{Policy: fabricv1.PolicyDst, CIDR: direct, NextHopIP: "100.96.0.6"},
				{Policy: fabricv1.PolicyDst, CIDR: anyV4, NextHopIP: "100.96.0.6"},
			}
			all := []string{anyV4, direct, beyond}
			for name, tc := range map[string]struct {
				routes, exports, want []string
			}{
				"consent remains":  {all, []string{anyV4}, all},
				"exports cleared":  {all, nil, []string{direct}},
				"routes cleared":   {nil, []string{anyV4}, []string{direct}},
				"exports narrowed": {all, []string{beyond}, []string{direct, beyond}},
				"default alone":    {[]string{anyV4}, []string{anyV4}, []string{anyV4, direct}},
				"direct filtered":  {[]string{beyond}, []string{beyond}, []string{beyond}},
			} {
				t.Run(name, func(t *testing.T) {
					ask := side("tenant", "spoke", platform, "hub", "100.96.0.4/30", 1, tc.routes, nil)
					ask.Status.Routes = []string{direct, beyond}
					give := side(platform, "hub", "tenant", "spoke", "", 2, nil, tc.exports)
					parts := partsOf(t, []client.Object{spoke, hub, record, ask, give}, "tenant", "spoke")
					require.Equal(t, []fabricv1.VpcPeering{peer(hub.Status.OVNName, "100.96.0.5/30")}, parts.Peerings)
					require.Equal(t, tc.want, cidrsOf(parts))
				})
			}
		})
	}
}

func TestMayExportTenantRequiresPrivateRange(t *testing.T) {
	cfg := netapi.DefaultConfig()
	cfg.SubnetAllowedRanges = []string{anyV4, "::/0"}
	for _, cidr := range []string{anyV4, "::/0", "203.0.113.0/24", "2001:db8::/32", "10.0.0.0/7"} {
		p := netip.MustParsePrefix(cidr)
		require.False(t, networkpeering.MayExport(cfg, "a", "b", p), cidr)
		require.True(t, networkpeering.MayExport(cfg, "a", "a", p), cidr)
		require.True(t, networkpeering.MayExport(cfg, platform, "b", p), cidr)
	}
	require.True(t, networkpeering.MayImport(cfg, "a", netip.MustParsePrefix("203.0.113.0/24")), "direct imports still follow the configured ranges")
	for _, cidr := range []string{"10.9.0.0/16", "100.64.0.0/10", "172.16.0.0/12", "192.168.0.0/16", "fd00::/64"} {
		require.True(t, networkpeering.MayExport(cfg, "a", "b", netip.MustParsePrefix(cidr)), cidr)
	}
	cfg.SubnetAllowedRanges = []string{"10.2.0.0/16"}
	require.False(t, networkpeering.MayExport(cfg, "a", "b", netip.MustParsePrefix("10.0.0.0/8")))
	require.True(t, networkpeering.MayExport(cfg, "a", "b", netip.MustParsePrefix("10.2.5.0/24")))
}

func TestHubChecksUnlistedSourcesFromForwardingVM(t *testing.T) {
	const vpnRange = "172.20.0.0/16"
	vpn := private("x", "vpn", "10.2.0.0/16")
	vpn.Spec.StaticRoutes = []netv1.StaticRoute{{CIDR: vpnRange, NextHop: "10.2.0.10"}}
	toVPN := side("x", "hub", "", "vpn", "100.96.0.0/30", 1, nil, []string{"10.3.0.0/16"})
	fromVPN := side("x", "vpn", "", "hub", "", 2, []string{"10.1.0.0/16", "10.3.0.0/16"}, nil)
	toDest := side("x", "hub", "", "dest", "100.96.0.4/30", 3, nil, []string{anyV4})
	fromDest := side("x", "dest", "", "hub", "", 4, []string{anyV4, "10.2.0.0/16"}, nil)
	dest := private("x", "dest", "10.3.0.0/16")
	objs := []client.Object{private("x", "hub", "10.1.0.0/16"), vpn, dest, toVPN, fromVPN, toDest, fromDest}
	// A VPN client can use any source, including one absent from all the
	// peering routes. Only a source routed back over both links can pass.
	check := func(except string) {
		t.Helper()
		require.Equal(t, []string{
			`inport == "x.hub-x.dest" && outport == "x.hub-x.vpn" && ip4.src != 10.3.0.0/16`,
			`inport == "x.hub-x.vpn" && outport == "x.hub-x.dest" && ip4.src != ` + except,
		}, dropsOf(t, partsOf(t, objs, "x", "hub")))
	}
	check("10.2.0.0/16")
	fromDest.Spec.Routes = append(fromDest.Spec.Routes, vpnRange)
	check("10.2.0.0/16")
	fromVPN.Spec.Exports = []string{vpnRange}
	toVPN.Spec.Routes = []string{"10.2.0.0/16", "172.20.32.0/20"}
	check("{10.2.0.0/16, 172.20.32.0/20}")
	toVPN.Spec.Routes = []string{"10.2.0.0/16", vpnRange}
	check("{10.2.0.0/16, 172.20.0.0/16}")

	// Freeze the destination link with the old consent still in its status.
	netapi.Refuse(&dest.Status.Status, 1, netv1.ReasonCIDRReserved, "")
	objs = append(objs, vpc("x.dest", peer("x.hub", "100.96.0.5/30")))
	toDest.Status.Routes = []string{"10.3.0.0/16"}
	fromDest.Status.Routes = fromDest.Spec.Routes
	check("{10.2.0.0/16, 172.20.0.0/16}")
	fromDest.Spec.Routes = []string{anyV4, "10.2.0.0/16"}
	check("10.2.0.0/16")
	fromDest.Spec.Routes = fromDest.Status.Routes
	toDest.Spec.Exports = []string{"10.2.0.0/16"}
	check("10.2.0.0/16")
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
		// The first two spokes did not ask for each other. Both can exchange
		// traffic with c, and c can still leave by the hub's external port.
		require.Equal(t, []string{
			dropped("a", "b", ""), dropped("a", "c", "10.2.0.0/16"),
			dropped("b", "a", ""), dropped("b", "c", "10.3.0.0/16"),
			dropped("c", "a", "10.4.0.0/16"), dropped("c", "b", "10.4.0.0/16"),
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
			dropped("a", "b", ""), dropped("a", "c", "10.2.0.0/16"), dropped("a", "d", ""),
			dropped("b", "a", ""), dropped("b", "c", "10.3.0.0/16"), dropped("b", "d", ""),
			dropped("c", "a", "10.4.0.0/16"), dropped("c", "b", "10.4.0.0/16"), dropped("c", "d", ""),
			dropped("d", "a", ""), dropped("d", "b", ""), dropped("d", "c", ""),
		}, dropsOf(t, parts))
	})
}

func TestHubChecksSourcesForwardedFromAnotherHub(t *testing.T) {
	objects := func(namedReturn bool) []client.Object {
		taken := []string{"10.1.0.0/16", "10.2.0.0/16", anyV4}
		if namedReturn {
			taken = append(taken, "10.8.0.0/16")
		}
		return named([]client.Object{
			private("x", "hub", "10.1.0.0/16"), private("x", "first", "10.2.0.0/16"),
			private("x", "source", "10.8.0.0/16"), private("x", "dest", "10.3.0.0/16"),
			side("x", "hub", "", "first", "100.96.0.0/30", 1, []string{"10.2.0.0/16", "10.8.0.0/16"}, []string{"10.3.0.0/16"}),
			side("x", "first", "", "hub", "100.96.0.0/30", 2, []string{"10.1.0.0/16", "10.3.0.0/16"}, []string{"10.8.0.0/16"}),
			side("x", "hub", "", "dest", "100.96.0.4/30", 3, nil, []string{anyV4}),
			side("x", "dest", "", "hub", "100.96.0.4/30", 4, taken, nil),
			side("x", "first", "", "source", "100.96.0.8/30", 5, nil, []string{"10.3.0.0/16"}),
			side("x", "source", "", "first", "100.96.0.8/30", 6, []string{"10.2.0.0/16", "10.3.0.0/16"}, nil),
		})
	}
	require.Contains(t, dropsOf(t, partsOf(t, objects(false), "x", "hub")), dropped("first", "dest", "10.2.0.0/16"))
	require.Contains(t, dropsOf(t, partsOf(t, objects(true), "x", "hub")), dropped("first", "dest", "{10.2.0.0/16, 10.8.0.0/16}"))
}

// dropped matches traffic crossing the hub from one peer to another, except
// for sources whose return path is explicitly agreed.
func dropped(from, to, except string) string {
	match := fmt.Sprintf(`inport == "x.hub-x.%s" && outport == "x.hub-x.%s" && ip4`, from, to)
	if except != "" {
		match += ".src != " + except
	}
	return match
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
	objects := func(sender, routes []string) []client.Object {
		return named([]client.Object{
			private("x", "hub", "10.1.0.0/16"), private("x", "s", "10.2.0.0/16", "10.7.0.0/16"), private("x", "v", "10.3.0.0/16"),
			side("x", "hub", "", "s", "100.96.0.0/30", 1, nil, []string{"10.3.0.0/16"}),
			side("x", "s", "", "hub", "100.96.0.0/30", 2, sender, nil),
			side("x", "hub", "", "v", "100.96.0.4/30", 3, nil, []string{anyV4, "10.2.0.0/16", "10.7.0.0/16"}),
			side("x", "v", "", "hub", "100.96.0.4/30", 4, routes, nil),
		})
	}
	wide := []string{"10.1.0.0/16", "10.3.0.0/16"}
	for name, c := range map[string]struct {
		sender, routes []string
		toV, toS       string
	}{
		"a default route takes nobody":    {sender: wide, routes: []string{anyV4}, toS: "10.3.0.0/16"},
		"one of two ranges of the sender": {sender: wide, routes: []string{"10.1.0.0/16", "10.2.0.0/16"}, toV: "10.2.0.0/16", toS: "10.3.0.0/16"},
		"a part of a range of the sender": {sender: wide, routes: []string{"10.1.0.0/16", "10.2.0.0/17", "10.7.0.0/16"}, toV: "{10.2.0.0/17, 10.7.0.0/16}", toS: "10.3.0.0/16"},
		"neither asks for anything":       {},
	} {
		t.Run(name, func(t *testing.T) {
			want := []string{dropped("s", "v", c.toV), dropped("v", "s", c.toS)}
			require.Equal(t, want, dropsOf(t, partsOf(t, objects(c.sender, c.routes), "x", "hub")))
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
	vip := netv1.WorkloadRef{Kind: netv1.WorkloadPrivateIP, Name: "vip", SubnetRef: &netv1.LocalRef{Name: "other"}}
	for name, spec := range map[string]netv1.ElasticIPSpec{
		"a target":                {Target: &address},
		"a target without subnet": {Target: &pod},
		"a port forward":          {PortForwards: []netv1.PortForward{{Port: 80, Target: address}}},
		"PrivateIP's own subnet":  {PortForwards: []netv1.PortForward{{Port: 80, Target: vip}}},
	} {
		t.Run(name, func(t *testing.T) {
			eip := &netv1.ElasticIP{Spec: spec}
			eip.Namespace, eip.Name = "x", "public"
			subnet := netapitest.Subnet("x", "web", "c", "10.4.0.0/24")
			record := &fabricv1.Subnet{Spec: fabricv1.SubnetSpec{Vpc: "x.c"}}
			record.Name = "web-record"
			subnet.Status.OVNName = record.Name
			record.Labels = map[string]string{
				netv1.LabelOwnerKind: "Subnet", netv1.LabelOwnerNamespace: subnet.Namespace, netv1.LabelOwnerName: subnet.Name,
			}
			ip := &fabricv1.IP{Spec: fabricv1.IPSpec{Namespace: "x", PodName: "vm", Subnet: "web-record"}}
			ip.Name = "vm.x"
			objs := append(named(hubAndSpokes("x")), eip, subnet, record, ip, netapitest.PrivateIP("x", "vip", "web"))
			require.Equal(t, []string{"10.1.0.0/16", "10.2.0.0/16", "10.3.0.0/16"}, cidrsOf(partsOf(t, objs, "x", "c")))
		})
	}
}

func TestPartsDefaultRouteChecksSubnetAttachment(t *testing.T) {
	spoke := private("owner", "spoke", "10.4.0.0/16")
	hub := private("owner", "hub", "10.1.0.0/16")
	ask := side("owner", "spoke", "", "hub", "100.96.0.0/30", 1, []string{anyV4}, nil)
	give := side("owner", "hub", "", "spoke", "", 2, nil, []string{anyV4})
	subnet := netapitest.Subnet("apps", "web", spoke.Name, "10.4.0.0/24")
	subnet.Spec.NetworkRef.Namespace = spoke.Namespace
	eip := netapitest.ElasticIP("apps", "public")
	eip.Spec.Target = &netv1.WorkloadRef{Kind: netv1.WorkloadAddress, SubnetRef: &netv1.LocalRef{Name: subnet.Name}, Address: "10.4.0.9"}
	record := &fabricv1.Subnet{Spec: fabricv1.SubnetSpec{Vpc: spoke.Status.OVNName}}
	record.Name = netv1.RecordName(subnet.Namespace, subnet.Name)
	record.Labels = map[string]string{
		netv1.LabelOwnerKind: "Subnet", netv1.LabelOwnerNamespace: subnet.Namespace, netv1.LabelOwnerName: subnet.Name,
	}
	shared := spoke.DeepCopy()
	shared.Spec.AllowedNamespaces = netv1.AllowedNamespaces{
		From:     netv1.NamespacesFromSelector,
		Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"team": "blue"}},
	}
	apps := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "apps", Labels: map[string]string{"team": "blue"}}}
	check := func(t *testing.T, protected bool, n *netv1.Network, s *netv1.Subnet, extra ...client.Object) {
		t.Helper()
		objs := append([]client.Object{n, hub, ask, give, s, eip}, extra...)
		want := []string{"10.1.0.0/16"}
		if !protected {
			want = append([]string{anyV4}, want...)
		}
		require.Equal(t, want, cidrsOf(partsOf(t, objs, n.Namespace, n.Name)))
	}
	t.Run("a reference alone cannot veto another namespace's default", func(t *testing.T) {
		check(t, false, spoke, subnet)
		refused := subnet.DeepCopy()
		netapi.Refuse(&refused.Status.Status, 1, netv1.ReasonNotPermitted, "")
		check(t, false, spoke, refused)
		check(t, false, shared, subnet, apps)
	})
	t.Run("current permissions override stale acceptance", func(t *testing.T) {
		accepted := subnet.DeepCopy()
		accepted.Status.OVNName = record.Name
		netapi.Accept(&accepted.Status.Status, 1)
		check(t, false, spoke, accepted, record)
		check(t, false, shared, accepted, record) // selector cannot resolve the namespace
		check(t, true, shared, accepted, record, apps)
	})
	t.Run("a working switch survives missing status and a refused edit", func(t *testing.T) {
		check(t, true, shared, subnet, record, apps)
		edited := subnet.DeepCopy()
		edited.Status.OVNName = record.Name
		netapi.Refuse(&edited.Status.Status, 2, netv1.ReasonCIDRReserved, "")
		check(t, true, shared, edited, record, apps)
	})
	t.Run("a stale name cannot claim another switch or router", func(t *testing.T) {
		stale := subnet.DeepCopy()
		stale.Status.OVNName = record.Name
		other := record.DeepCopy()
		other.Labels[netv1.LabelOwnerNamespace] = "other"
		check(t, false, shared, stale, other, apps)
		moved := record.DeepCopy()
		moved.Spec.Vpc = "other"
		check(t, false, shared, stale, moved, apps)
	})
	t.Run("a second Network naming the same Vpc cannot veto the owner", func(t *testing.T) {
		alias := private("apps", spoke.Name, "10.4.0.0/16")
		alias.Status.OVNName = spoke.Status.OVNName
		local := subnet.DeepCopy()
		local.Spec.NetworkRef.Namespace = ""
		check(t, false, spoke, local, alias)
	})
	for _, kind := range []string{netv1.WorkloadPod, netv1.WorkloadVirtualMachine} {
		t.Run("a retained "+kind+" IP needs permission to use its switch", func(t *testing.T) {
			original := eip.Spec
			defer func() { eip.Spec = original }()
			target := netv1.WorkloadRef{Kind: kind, Name: "vm"}
			owned := netapitest.Subnet("owner", "web", spoke.Name, "10.4.0.0/24")
			switchRecord := record.DeepCopy()
			switchRecord.Name = netv1.RecordName(owned.Namespace, owned.Name)
			switchRecord.Labels[netv1.LabelOwnerNamespace] = owned.Namespace
			ip := &fabricv1.IP{Spec: fabricv1.IPSpec{Namespace: "apps", PodName: target.Name, Subnet: switchRecord.Name}}
			ip.Name = "vm.apps"
			permitted := owned.DeepCopy()
			permitted.Spec.AllowedNamespaces.From = netv1.NamespacesFromAll
			for _, spec := range []netv1.ElasticIPSpec{
				{Target: &target},
				{PortForwards: []netv1.PortForward{{Port: 80, Target: target}}},
			} {
				eip.Spec = spec
				check(t, true, spoke, permitted, switchRecord, ip)
				check(t, false, spoke, owned, switchRecord, ip)
				check(t, false, spoke, permitted, ip)
				other := switchRecord.DeepCopy()
				other.Labels = nil
				check(t, false, spoke, permitted, other, ip)
				moved := switchRecord.DeepCopy()
				moved.Spec.Vpc = "another-router"
				check(t, false, spoke, permitted, moved, ip)
				flat := switchRecord.DeepCopy()
				flat.Spec.Vlan = "bare"
				check(t, false, spoke, permitted, flat, ip)
				stale := permitted.DeepCopy()
				stale.Status.OVNName = "another-switch"
				check(t, false, spoke, stale, switchRecord, ip)
				foreign := ip.DeepCopy()
				foreign.Spec.Namespace = "owner"
				check(t, false, spoke, permitted, switchRecord, foreign)
				check(t, false, spoke, subnet, record, ip)
			}
		})
	}
}
