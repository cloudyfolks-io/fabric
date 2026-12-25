package netconvert

import (
	"slices"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
)

// hubAndSpokes is a hub with three spokes in one namespace. Two spokes leave by themselves
// and reach the third through the hub. The default route of the third goes through the
// hub, which translates its range with a rule of its own.
func hubAndSpokes(more ...obj) []obj {
	route := func(cidr, hop string) obj {
		return obj{"cidr": cidr, "nextHopIP": hop, "policy": "policyDst"}
	}
	peer := func(remote, address string) obj { return obj{"remoteVpc": remote, "localConnectIP": address} }
	vpc := func(name string, routes, peerings []any) obj {
		return engine("Vpc", name, obj{"staticRoutes": routes, "vpcPeerings": peerings})
	}
	subnet := func(vpc string, n int) obj {
		cidr := "10.5" + strconv.Itoa(n) + ".0."
		return engine("Subnet", vpc+"-subnet", obj{"vpc": vpc, "cidrBlock": cidr + "0/24", "gateway": cidr + "1", "namespaces": []any{"platform"}})
	}
	out := []obj{
		vpc("hub", []any{route("10.51.0.0/24", "169.254.1.2"), route("10.52.0.0/24", "169.254.2.2"), route("10.53.0.0/24", "169.254.3.2"), route("0.0.0.0/0", "192.168.77.1")},
			[]any{peer("spoke-a", "169.254.1.1/30"), peer("spoke-b", "169.254.2.1/30"), peer("spoke-c", "169.254.3.1/30")}),
		vpc("spoke-a", []any{route("10.50.0.0/24", "169.254.1.1"), route("10.53.0.0/24", "169.254.1.1")}, []any{peer("hub", "169.254.1.2/30")}),
		vpc("spoke-b", []any{route("10.50.0.0/24", "169.254.2.1"), route("10.53.0.0/24", "169.254.2.1")}, []any{peer("hub", "169.254.2.2/30")}),
		vpc("spoke-c", []any{route("0.0.0.0/0", "169.254.3.1"), route("10.50.0.0/24", "169.254.3.1"), route("10.51.0.0/24", "169.254.3.1"), route("10.52.0.0/24", "169.254.3.1")},
			[]any{peer("hub", "169.254.3.2/30")}),
		subnet("hub", 0), subnet("spoke-a", 1), subnet("spoke-b", 2), subnet("spoke-c", 3),
		engine("OvnEip", "hub-ip", obj{"externalSubnet": "public", "v4Ip": "203.0.113.40", "type": "nat"}),
		engine("OvnSnatRule", "hub-own", obj{"ovnEip": "hub-ip", "vpc": "hub", "vpcSubnet": "hub-subnet"}),
		engine("OvnSnatRule", "hub-spoke-c", obj{"ovnEip": "hub-ip", "vpc": "hub", "v4IpCidr": "10.53.0.0/24"}),
	}
	return append(out, more...)
}

func peeringsOf(p *Plan, network, peer string) []*netv1.NetworkPeering {
	var out []*netv1.NetworkPeering
	for _, o := range p.Objects {
		if peering, ok := o.(*netv1.NetworkPeering); ok && peering.Spec.NetworkRef.Name == network && peering.Spec.PeerRef.Name == peer {
			out = append(out, peering)
		}
	}
	return out
}

func TestTransitThroughAHub(t *testing.T) {
	p := convert(t, Options{}, hubAndSpokes()...)
	for _, f := range p.Report.Blocked {
		require.NotContains(t, f.Object, "hub", f.Reason)
		require.NotContains(t, f.Object, "spoke", f.Reason)
	}
	for _, side := range []struct {
		network, peer           string
		routes, exports, status []string
	}{
		{"spoke-a", "hub", []string{"10.50.0.0/24", "10.53.0.0/24"}, nil, []string{"10.50.0.0/24", "10.53.0.0/24"}},
		{"spoke-b", "hub", []string{"10.50.0.0/24", "10.53.0.0/24"}, nil, []string{"10.50.0.0/24", "10.53.0.0/24"}},
		{"spoke-c", "hub", []string{"0.0.0.0/0", "10.50.0.0/24", "10.51.0.0/24", "10.52.0.0/24"}, nil, []string{"0.0.0.0/0", "10.50.0.0/24", "10.51.0.0/24", "10.52.0.0/24"}},
		{"hub", "spoke-a", nil, []string{"10.53.0.0/24"}, []string{"10.51.0.0/24"}},
		{"hub", "spoke-b", nil, []string{"10.53.0.0/24"}, []string{"10.52.0.0/24"}},
		{"hub", "spoke-c", nil, []string{"0.0.0.0/0", "10.51.0.0/24", "10.52.0.0/24"}, []string{"10.53.0.0/24"}},
	} {
		got := peeringsOf(p, side.network, side.peer)
		require.Len(t, got, 1, "%s %s", side.network, side.peer)
		require.Equal(t, side.routes, got[0].Spec.Routes, "%s %s", side.network, side.peer)
		require.Equal(t, side.exports, got[0].Spec.Exports, "%s %s", side.network, side.peer)
		require.Equal(t, side.status, got[0].Status.Routes, "%s %s", side.network, side.peer)
	}
	require.Empty(t, find[*netv1.InternetGateway](t, p, "hub-ip").Spec.SubnetRefs, "the gateway of the whole Network also translates its takers")
	for _, f := range p.Report.Skipped {
		require.NotContains(t, f.Object, "hub-ip", f.Reason)
	}
}

func TestTransitThatCannotBeExpressedIsBlocked(t *testing.T) {
	route := func(cidr, hop string) obj { return obj{"cidr": cidr, "nextHopIP": hop, "policy": "policyDst"} }
	spoke := func(extra ...obj) obj {
		routes := []any{route("10.50.0.0/24", "169.254.1.1")}
		for _, r := range extra {
			routes = append(routes, r)
		}
		return engine("Vpc", "spoke-a", obj{"staticRoutes": routes, "vpcPeerings": []any{obj{"remoteVpc": "hub", "localConnectIP": "169.254.1.2/30"}}})
	}
	p := convert(t, Options{}, hubAndSpokes(spoke(route("198.51.100.0/24", "169.254.1.1")))...)
	require.Contains(t, blocked(p, "fabric.cloudyfolks.io/Vpc spoke-a staticRoutes[1]"), "transit", "the hub does not reach the range through a peer")

	// spoke-b does not take spoke-a, so what spoke-a sends to it gets no answer.
	p = convert(t, Options{}, hubAndSpokes(spoke(route("10.52.0.0/24", "169.254.1.1")))...)
	require.Contains(t, blocked(p, "fabric.cloudyfolks.io/Vpc spoke-a staticRoutes[1]"), "transit")

	own := engine("OvnSnatRule", "own", obj{"ovnEip": "own-ip", "vpc": "spoke-c", "vpcSubnet": "spoke-c-subnet"})
	ownIP := engine("OvnEip", "own-ip", obj{"externalSubnet": "public", "v4Ip": "203.0.113.41", "type": "nat"})
	p = convert(t, Options{}, hubAndSpokes(own, ownIP)...)
	require.Contains(t, blocked(p, "fabric.cloudyfolks.io/Vpc spoke-c peering hub"), "way out")

	// A floating address of the spoke that leaves through the hub would lose its NAT.
	floating := engine("OvnFip", "c-fip", obj{"ovnEip": "c-ip", "vpc": "spoke-c", "v4Ip": "10.53.0.9"})
	floatingIP := engine("OvnEip", "c-ip", obj{"externalSubnet": "public", "v4Ip": "203.0.113.42", "type": "nat"})
	p = convert(t, Options{}, hubAndSpokes(floating, floatingIP)...)
	require.Contains(t, blocked(p, "fabric.cloudyfolks.io/Vpc spoke-c peering hub"), "way out")

	// A hub of another namespace gives a range only when it is of the platform.
	mapping := Overrides{Namespaces: map[string]string{"Vpc/hub": "kube-system"}}
	p = convert(t, Options{Overrides: mapping}, hubAndSpokes()...)
	require.Empty(t, blocked(p, "fabric.cloudyfolks.io/Vpc spoke-c peering hub"))
	mapping.Namespaces["Vpc/hub"] = "t-aaaaaaaaaa"
	p = convert(t, Options{Overrides: mapping}, hubAndSpokes()...)
	require.Contains(t, blocked(p, "fabric.cloudyfolks.io/Vpc spoke-c peering hub"), "platform-namespaces")
}

// Pods of a namespace that name no Subnet land where the record binds the namespace.
func TestTheBindingOfTheOwnNamespaceBecomesTheDefault(t *testing.T) {
	p := convert(t, Options{}, hubAndSpokes()...)
	var defaults []string
	for _, o := range p.Objects {
		if s, ok := o.(*netv1.Subnet); ok && s.Spec.Default && s.Namespace == "platform" {
			defaults = append(defaults, s.Name)
		}
	}
	require.Len(t, defaults, 1, "a namespace has one default")
	require.True(t, find[*netv1.Subnet](t, p, "t-aaaaaaaaaa-web").Spec.Default)
	require.True(t, slices.ContainsFunc(p.Report.Skipped, func(f Finding) bool { return f.Object == "fabric.cloudyfolks.io/Subnet spoke-c-subnet" }))
}

// A shared EgressGateway would give a way out to a router that has none today.
func TestEveryNetworkIsPrivate(t *testing.T) {
	p := convert(t, Options{}, hubAndSpokes()...)
	for _, o := range p.Objects {
		if network, ok := o.(*netv1.Network); ok {
			require.Equal(t, netv1.InternetAccessPrivate, network.Spec.InternetAccess, network.Name)
		}
	}
}
