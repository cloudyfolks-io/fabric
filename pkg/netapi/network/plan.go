package network

import (
	"net/netip"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/api/equality"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
)

const (
	defaultRouteV4 = "0.0.0.0/0"
	defaultRouteV6 = "::/0"
	// The record of the default external switch of the engine. A Vpc record may be on it
	// without naming it.
	engineExternalSubnet = "external"
)

// carrier is the external switch that the router needs for one ExternalNetwork.
type carrier struct {
	record   string
	gateways []string
	bgp      bool
}

type routerInput struct {
	spec netv1.NetworkSpec
	// current is the spec of the record, the zero value without a record.
	current fabricv1.VpcSpec
	// wanted is ordered: the first carrier has the default route.
	wanted []carrier
	// detach are attached switches that externalNetworkRefs no longer names.
	detach map[string]bool
	// switches are the ranges of the Subnet records that exist.
	switches map[string]string
	parts    []netapi.RouterParts
	vrf      uint32
}

// planRouter returns the fields of the Vpc record that the Network owns. An attachment
// that the record has stays, so that no live address moves.
func planRouter(in routerInput) fabricv1.VpcSpec {
	cur := in.current
	var subnets []string
	add := func(name string) {
		if !slices.Contains(subnets, name) {
			subnets = append(subnets, name)
		}
	}
	if cur.EnableExternal {
		for _, name := range cur.ExtraExternalSubnets {
			// The switch of dynamic routing carries the BGP sessions, so it is never detached.
			routed := cur.DynamicRouting.IsEnabled() && name == cur.DynamicRouting.ExternalSubnet
			if _, exists := in.switches[name]; exists && (!in.detach[name] || routed) {
				add(name)
			}
		}
	}
	for _, c := range in.wanted {
		add(c.record)
	}
	for _, part := range in.parts {
		for _, name := range part.ExternalSubnets {
			add(name)
		}
	}
	implicit := cur.EnableExternal && len(cur.ExtraExternalSubnets) == 0 && !in.detach[engineExternalSubnet]
	if implicit && slices.ContainsFunc(subnets, func(s string) bool { return s != engineExternalSubnet }) {
		// The list has to name the switch the router is on, or the engine disconnects it.
		implicit = false
		if _, exists := in.switches[engineExternalSubnet]; exists {
			rest := slices.DeleteFunc(subnets, func(s string) bool { return s == engineExternalSubnet })
			subnets = slices.Insert(rest, 0, engineExternalSubnet)
		}
	}

	out := fabricv1.VpcSpec{EnableExternal: implicit || len(subnets) != 0}
	if !implicit {
		out.ExtraExternalSubnets = subnets
	}

	bgp := slices.IndexFunc(in.wanted, func(c carrier) bool { return c.bgp })
	switch dr := cur.DynamicRouting; {
	case bgp >= 0:
		out.EnableBfd = true
		// What the Network does not decide, such as the VRF name, stays as the record has it.
		routing := &fabricv1.VpcDynamicRouting{}
		if dr != nil {
			routing = dr.DeepCopy()
		}
		routing.Enabled = true
		routing.VrfID = in.vrf
		routing.ExternalSubnet = in.wanted[bgp].record
		routing.Redistribute = []fabricv1.RedistributeType{fabricv1.RedistributeNAT, fabricv1.RedistributeLB}
		routing.LocalOnly = true
		out.DynamicRouting = routing
	case dr.IsEnabled() && slices.Contains(subnets, dr.ExternalSubnet):
		out.EnableBfd = cur.EnableBfd
		out.DynamicRouting = dr.DeepCopy()
	default:
		for _, part := range in.parts {
			if part.DynamicRouting != nil && out.EnableExternal {
				out.DynamicRouting = part.DynamicRouting.DeepCopy()
				break
			}
		}
	}

	routes := newMerge(func(r *fabricv1.StaticRoute) string {
		return r.RouteTable + "|" + string(r.Policy) + "|" + r.CIDR
	})
	if out.EnableExternal {
		for _, route := range defaultRoutes(in, subnets, implicit, bgp) {
			if !throughPeering(in.parts, route.CIDR) {
				routes.add(route)
			}
		}
	}
	for _, route := range in.spec.StaticRoutes {
		routes.add(&fabricv1.StaticRoute{Policy: fabricv1.PolicyDst, CIDR: route.CIDR, NextHopIP: route.NextHop})
	}
	policies := newMerge(func(r *fabricv1.PolicyRoute) [2]any { return [2]any{r.Priority, r.Match} })
	peerings := newMerge(func(p *fabricv1.VpcPeering) string { return p.RemoteVpc })
	for _, part := range in.parts {
		// Shared egress also reroutes IPv4 by policy. Keeping only the
		// peering's static default would still send traffic to the gateway.
		if part.Egress == netv1.EgressShared && throughPeering(in.parts, defaultRouteV4) {
			continue
		}
		for _, route := range part.StaticRoutes {
			if route.Policy == "" {
				route.Policy = fabricv1.PolicyDst
			}
			routes.add(&route)
		}
		for _, route := range part.PolicyRoutes {
			policies.add(&route)
		}
		for _, peering := range part.Peerings {
			peerings.add(&peering)
		}
	}
	out.StaticRoutes, out.PolicyRoutes, out.VpcPeerings = routes.items, policies.items, peerings.items
	return out
}

// throughPeering says whether the Network leaves for the range through a peering, which is
// then its way out.
func throughPeering(parts []netapi.RouterParts, cidr string) bool {
	return slices.ContainsFunc(parts, func(p netapi.RouterParts) bool {
		return len(p.Peerings) != 0 && slices.ContainsFunc(p.StaticRoutes, func(r fabricv1.StaticRoute) bool {
			return r.CIDR == cidr && r.RouteTable == "" && r.Policy != fabricv1.PolicySrc
		})
	})
}

// peeringHop checks both generations. A replacement can reuse a connection
// range even when the previous peer has already left the record.
func peeringHop(in routerInput, hop string) bool {
	for _, peer := range in.current.VpcPeerings {
		if peer != nil && inside(hop, peer.LocalConnectIP) {
			return true
		}
	}
	for _, part := range in.parts {
		for _, peer := range part.Peerings {
			if inside(hop, peer.LocalConnectIP) {
				return true
			}
		}
	}
	return false
}

// defaultRoutes keeps the next hop of the record while it is on an attached switch.
func defaultRoutes(in routerInput, subnets []string, implicit bool, bgp int) []*fabricv1.StaticRoute {
	if implicit {
		subnets = []string{engineExternalSubnet}
	}
	var gateways []string
	switch {
	case bgp >= 0:
		gateways = in.wanted[bgp].gateways
	case len(in.wanted) != 0:
		gateways = in.wanted[0].gateways
	}
	var out []*fabricv1.StaticRoute
	for _, cidr := range []string{defaultRouteV4, defaultRouteV6} {
		v6 := cidr == defaultRouteV6
		if v6 && !slices.ContainsFunc(in.spec.CIDRs, isIPv6) {
			continue
		}
		var hop string
		for _, r := range in.current.StaticRoutes {
			if bgp < 0 && r.CIDR == cidr && r.RouteTable == "" && r.Policy != fabricv1.PolicySrc && !peeringHop(in, r.NextHopIP) &&
				(implicit || slices.ContainsFunc(subnets, func(s string) bool { return inside(r.NextHopIP, in.switches[s]) })) {
				hop = r.NextHopIP
				break
			}
		}
		if i := slices.IndexFunc(gateways, func(g string) bool { return isIPv6(g) == v6 }); hop == "" && i >= 0 {
			hop = gateways[i]
		}
		if hop != "" {
			out = append(out, &fabricv1.StaticRoute{Policy: fabricv1.PolicyDst, CIDR: cidr, NextHopIP: hop})
		}
	}
	return out
}

// inside says whether the address is in one of the ranges, separated by commas.
func inside(address, ranges string) bool {
	ip, err := netip.ParseAddr(address)
	if err != nil {
		return false
	}
	return slices.ContainsFunc(splitList(ranges), func(r string) bool {
		prefix, err := netip.ParsePrefix(r)
		return err == nil && prefix.Contains(ip)
	})
}

func isIPv6(value string) bool {
	if prefix, err := netip.ParsePrefix(value); err == nil {
		return prefix.Addr().Is6()
	}
	ip, err := netip.ParseAddr(value)
	return err == nil && ip.Is6()
}

func splitList(value string) []string {
	var out []string
	for v := range strings.SplitSeq(value, ",") {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}

type merge[T any, K comparable] struct {
	key   func(T) K
	seen  map[K]bool
	items []T
}

func newMerge[T any, K comparable](key func(T) K) *merge[T, K] {
	return &merge[T, K]{key: key, seen: map[K]bool{}}
}

// add keeps the first item of a key.
func (m *merge[T, K]) add(item T) {
	if k := m.key(item); !m.seen[k] {
		m.seen[k] = true
		m.items = append(m.items, item)
	}
}

// egressMode is the value of NetworkStatus.Egress.
func egressMode(spec netv1.NetworkSpec, parts []netapi.RouterParts) string {
	has := func(mode string) bool {
		return slices.ContainsFunc(parts, func(p netapi.RouterParts) bool { return p.Egress == mode })
	}
	switch {
	case has(netv1.EgressDedicated):
		return netv1.EgressDedicated
	case spec.InternetAccess == netv1.InternetAccessPrivate:
		return netv1.EgressPrivate
	case has(netv1.EgressShared) && !throughPeering(parts, defaultRouteV4):
		return netv1.EgressShared
	default:
		return netv1.EgressNone
	}
}

// ownedField is a part of the spec of a Vpc record that only the Network controller writes.
type ownedField struct {
	name  string
	value func(fabricv1.VpcSpec) any
}

var ownedFields = []ownedField{
	{"staticRoutes", func(s fabricv1.VpcSpec) any {
		out := make([]fabricv1.StaticRoute, len(s.StaticRoutes))
		for i, r := range s.StaticRoutes {
			out[i] = *r
			if out[i].Policy == "" {
				out[i].Policy = fabricv1.PolicyDst
			}
		}
		return out
	}},
	{"policyRoutes", func(s fabricv1.VpcSpec) any { return s.PolicyRoutes }},
	{"vpcPeerings", func(s fabricv1.VpcSpec) any { return s.VpcPeerings }},
	{"enableExternal", func(s fabricv1.VpcSpec) any { return s.EnableExternal }},
	{"extraExternalSubnets", func(s fabricv1.VpcSpec) any { return s.ExtraExternalSubnets }},
	{"enableBfd", func(s fabricv1.VpcSpec) any { return s.EnableBfd }},
	{"dynamicRouting", func(s fabricv1.VpcSpec) any {
		if !s.DynamicRouting.IsEnabled() {
			return (*fabricv1.VpcDynamicRouting)(nil)
		}
		return s.DynamicRouting
	}},
}

// changedFields are the owned fields in which the record differs from the wanted one.
func changedFields(current, wanted fabricv1.VpcSpec) []string {
	var out []string
	for _, f := range ownedFields {
		if !equality.Semantic.DeepEqual(f.value(current), f.value(wanted)) {
			out = append(out, f.name)
		}
	}
	return out
}
