package netconvert

import (
	"maps"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/feature/rangepolicy"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/networkpeering"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

// maxCIDRs is the number of ranges a Network takes.
const maxCIDRs = 8

type snatRule struct {
	*oldSnat
	source  netip.Prefix
	problem string
}

// Several steps read the same rules. Only internetGateways reports problems,
// so it can withhold the entire gateway if any of its tuples is uncertain.
func (c *converter) snatRules() ([]snatRule, error) {
	records, err := decode[oldSnat](c.dump, fabricv1.SchemeGroupVersion.Group, "OvnSnatRule")
	if err != nil {
		return nil, err
	}
	rules := make([]snatRule, len(records))
	for i := range records {
		source, problem := c.snatSource(&records[i])
		rules[i] = snatRule{oldSnat: &records[i], source: source, problem: problem}
	}
	return rules, nil
}

// The old controller consulted the Subnet (including its Vpc) only in the
// absence of an explicit IPv4 source. Keep a Subnet name only in that case.
func (c *converter) snatSource(rule *oldSnat) (netip.Prefix, string) {
	spec, status := &rule.Spec, rule.Status
	eip := c.eips[spec.OvnEip]
	if eip == nil {
		return netip.Prefix{}, "its OvnEip is not in the dump"
	}
	if spec.IPName != "" && spec.VpcSubnet != "" {
		return netip.Prefix{}, "spec.ipName and spec.vpcSubnet cannot both be set"
	}
	// Only a complete saved tuple can supply a missing router or source.
	observed := status.Vpc != "" && status.V4IpCidr != "" && status.V4Eip != ""
	if status.Ready && !observed {
		return netip.Prefix{}, "the Ready SNAT has an incomplete IPv4 status"
	}
	var subnetV6 string
	switch {
	case spec.V4IpCidr != "":
		spec.VpcSubnet, spec.IPName = "", ""
	case spec.IPName != "":
		return netip.Prefix{}, "SNAT of one workload cannot be expressed"
	case spec.VpcSubnet != "":
		subnet := c.subnets[spec.VpcSubnet]
		if subnet == nil || subnet.Spec.Vpc == "" || spec.Vpc != "" && spec.Vpc != subnet.Spec.Vpc {
			return netip.Prefix{}, "the SNAT Subnet " + spec.VpcSubnet + " is missing or belongs to another Vpc"
		}
		spec.Vpc = subnet.Spec.Vpc
		spec.V4IpCidr, subnetV6 = util.SplitStringIP(subnet.Spec.CIDRBlock)
	case observed:
		spec.V4IpCidr = status.V4IpCidr
	}
	if observed && spec.Vpc == "" {
		spec.Vpc = status.Vpc
	}
	hasV6Address := eip.Spec.V6Ip != "" || eip.Status.V6Ip != "" || status.V6Eip != ""
	if spec.V6IpCidr != "" || (subnetV6 != "" || status.V6IpCidr != "") && hasV6Address {
		return netip.Prefix{}, "SNAT of IPv6 cannot be expressed"
	}
	if spec.Vpc == "" || spec.V4IpCidr == "" {
		return netip.Prefix{}, "the SNAT router or IPv4 source is missing and its status is incomplete"
	}
	if status.Vpc != "" && status.Vpc != spec.Vpc {
		return netip.Prefix{}, "status.vpc " + status.Vpc + " disagrees with the SNAT router " + spec.Vpc
	}
	// The controller recorded the tuple before creating the row, even when
	// it never became Ready. Do not mask host bits or discard malformed parts.
	source, err := netip.ParsePrefix(spec.V4IpCidr)
	if err != nil || !source.Addr().Is4() || source != source.Masked() {
		return netip.Prefix{}, "the SNAT source must be one IPv4 CIDR with no host bits"
	}
	if status.V4IpCidr != "" && status.V4IpCidr != source.String() {
		return netip.Prefix{}, "status.v4IpCidr " + status.V4IpCidr + " disagrees with the SNAT source " + source.String()
	}
	if address, err := netip.ParseAddr(eip.Spec.V4Ip); err != nil || !address.Is4() ||
		eip.Status.V4Ip != "" && eip.Status.V4Ip != eip.Spec.V4Ip {
		return netip.Prefix{}, "the OvnEip IPv4 address is missing or disagrees with its status"
	}
	if status.V4Eip != "" && status.V4Eip != eip.Spec.V4Ip {
		return netip.Prefix{}, "status.v4Eip " + status.V4Eip + " disagrees with the OvnEip address " + eip.Spec.V4Ip
	}
	return source, ""
}

func (c *converter) isShared(subnet string) bool {
	external := c.external[subnet]
	return external != nil && external.Spec.Purpose == netv1.PurposeSharedServices
}

// identities reads the address that each Vpc has on a shared services network.
func (c *converter) identities() error {
	rules, err := c.snatRules()
	if err != nil {
		return err
	}
	for _, rule := range rules {
		eip := c.eips[rule.Spec.OvnEip]
		if rule.problem != "" || !c.isShared(eip.Spec.ExternalSubnet) {
			continue
		}
		vpc, external := rule.Spec.Vpc, eip.Spec.ExternalSubnet
		if c.identity[vpc] == nil {
			c.identity[vpc] = map[string]string{}
		}
		if have := c.identity[vpc][external]; have != "" && have != eip.Spec.V4Ip {
			c.block(ref("Vpc", vpc), "it has two identities on %s", external)
			continue
		}
		c.identity[vpc][external] = eip.Spec.V4Ip
	}
	return nil
}

// subnetsOf are the Subnet records of a Vpc, by name.
func (c *converter) subnetsOf(vpc string) []*fabricv1.Subnet {
	var out []*fabricv1.Subnet
	for _, name := range slices.Sorted(maps.Keys(c.subnets)) {
		if c.subnets[name].Spec.Vpc == vpc {
			out = append(out, c.subnets[name])
		}
	}
	return out
}

func (c *converter) peers(vpc *fabricv1.Vpc) map[string]*fabricv1.VpcPeering {
	out := map[string]*fabricv1.VpcPeering{}
	for _, peering := range vpc.Spec.VpcPeerings {
		out[peering.RemoteVpc] = peering
	}
	return out
}

// destination is the range of a static route, which may be a single address.
func destination(cidr string) (netip.Prefix, bool) {
	if a, err := netip.ParseAddr(cidr); err == nil {
		return netip.PrefixFrom(a, a.BitLen()), true
	}
	if p := prefixes(cidr); len(p) == 1 {
		return p[0], true
	}
	return netip.Prefix{}, false
}

// linkPeer names the peer that a static route goes to.
func (c *converter) linkPeer(vpc *fabricv1.Vpc, route *fabricv1.StaticRoute) (string, bool) {
	hop, err := netip.ParseAddr(route.NextHopIP)
	if err != nil || route.RouteTable != "" || route.Policy == fabricv1.PolicySrc {
		return "", false
	}
	for name, peering := range c.peers(vpc) {
		if slices.ContainsFunc(prefixes(peering.LocalConnectIP), func(p netip.Prefix) bool { return p.Contains(hop) }) {
			return name, true
		}
	}
	return "", false
}

// peerRoute says whether a static route goes through a peering, and whether it is to a
// range of that peer.
func (c *converter) peerRoute(vpc *fabricv1.Vpc, route *fabricv1.StaticRoute) (link, toPeer bool) {
	name, link := c.linkPeer(vpc, route)
	if !link {
		return false, false
	}
	to, ok := destination(route.CIDR)
	return true, ok && slices.ContainsFunc(c.subnetsOf(name), func(s *fabricv1.Subnet) bool {
		return slices.ContainsFunc(prefixes(s.Spec.CIDRBlock), func(p netip.Prefix) bool { return contains(p, to) })
	})
}

// passes says whether the peer gives the Vpc the range beyond its own ones: it leaves for
// it by itself. A default route leaves not through a peering. Another range goes through
// a peering of the peer to a router that routes back the same way.
func (c *converter) passes(vpc, peer string, to netip.Prefix) bool {
	through := c.vpcs[peer]
	return to.Addr().Is4() && through != nil && slices.ContainsFunc(through.Spec.StaticRoutes, func(route *fabricv1.StaticRoute) bool {
		have, ok := destination(route.CIDR)
		if !ok || route.RouteTable != "" || route.Policy == fabricv1.PolicySrc || !contains(have, to) {
			return false
		}
		link, toPeer := c.peerRoute(through, route)
		if to.Bits() == 0 {
			return !link
		}
		third, _ := c.linkPeer(through, route)
		return link && toPeer && c.routesBack(third, peer, vpc)
	})
}

// routesBack uses the same coverage rule as the hub's transit drop policies.
// Network objects may still be under construction, so use the source records.
func (c *converter) routesBack(from, hub, to string) bool {
	vpc := c.vpcs[from]
	if vpc == nil {
		return false
	}
	var sources, routes []string
	for _, s := range c.subnetsOf(to) {
		sources = append(sources, ipv4(cidrsOf(s))...)
	}
	for _, route := range vpc.Spec.StaticRoutes {
		if via, link := c.linkPeer(vpc, route); link && via == hub {
			if p, ok := destination(route.CIDR); ok {
				routes = append(routes, p.String())
			}
		}
	}
	return len(sources) != 0 && len(networkpeering.UnroutedSources(sources, routes)) == 0
}

func (c *converter) defaultThrough(name, hub string) bool {
	peer := c.vpcs[name]
	return peer != nil && slices.ContainsFunc(peer.Spec.StaticRoutes, func(route *fabricv1.StaticRoute) bool {
		via, link := c.linkPeer(peer, route)
		return route.CIDR == "0.0.0.0/0" && link && via == hub
	})
}

// takers are the ranges of the peers whose default route goes through the Vpc.
func (c *converter) takers(vpc string) []netip.Prefix {
	var out []netip.Prefix
	for name := range c.peers(c.vpcs[vpc]) {
		if !c.defaultThrough(name, vpc) {
			continue
		}
		for _, s := range c.subnetsOf(name) {
			out = append(out, prefixes(s.Spec.CIDRBlock)...)
		}
	}
	return out
}

// staticRoutes returns the routes that a Network states itself. The default route through
// a transit network and the routes of peerings come from other objects.
func (c *converter) staticRoutes(vpc *fabricv1.Vpc, cidrs []string) []netv1.StaticRoute {
	var out []netv1.StaticRoute
	// The Network controller writes the default route through a transit network, and through
	// an external network that the router is on itself.
	gateways := map[string]bool{}
	for record, external := range c.external {
		if external.Spec.Purpose == netv1.PurposeTransit || slices.Contains(vpc.Spec.ExtraExternalSubnets, record) {
			for _, gateway := range external.Spec.Gateways {
				gateways[gateway] = true
			}
		}
	}
	for i, route := range vpc.Spec.StaticRoutes {
		object := ref("Vpc", vpc.Name) + " staticRoutes[" + strconv.Itoa(i) + "]"
		if route.RouteTable != "" || route.BfdID != "" || route.ECMPMode != "" || route.Policy == fabricv1.PolicySrc {
			c.block(object, "a source, table, BFD or ECMP route cannot be expressed")
			continue
		}
		isDefault := route.CIDR == "0.0.0.0/0" || route.CIDR == "::/0"
		hop, hopErr := netip.ParseAddr(route.NextHopIP)
		inside := hopErr == nil && slices.ContainsFunc(prefixes(cidrs...), func(p netip.Prefix) bool { return p.Contains(hop) })
		link, toPeer := c.peerRoute(vpc, route)
		switch {
		case isDefault && gateways[route.NextHopIP]:
		case link && toPeer:
		case link:
			name, _ := c.linkPeer(vpc, route)
			if to, ok := destination(route.CIDR); !ok || !c.passes(vpc.Name, name, to) {
				c.block(object, "the route to %s goes through a peering to a range that the peer does not reach itself, or that does not route back through it (transit)", route.CIDR)
			}
		case !isDefault && inside && len(prefixes(route.CIDR)) == 1:
			out = append(out, netv1.StaticRoute{CIDR: prefixes(route.CIDR)[0].String(), NextHop: route.NextHopIP})
		default:
			c.block(object, "the next hop %s is outside the ranges of the Network", route.NextHopIP)
		}
	}
	return out
}

// A source outside the local Subnets needs the whole Network. Keep exact
// Subnet rules separate if another address translates part of this Network.
func (c *converter) whole(vpc string, sources []netip.Prefix, multiple bool) bool {
	subnets := c.subnetsOf(vpc)
	exact := func(p netip.Prefix) bool {
		return slices.ContainsFunc(subnets, func(s *fabricv1.Subnet) bool {
			return slices.Contains(prefixes(s.Spec.CIDRBlock), p)
		})
	}
	if slices.ContainsFunc(sources, func(p netip.Prefix) bool { return !exact(p) }) {
		return true
	}
	if multiple {
		return false
	}
	return !slices.ContainsFunc(subnets, func(s *fabricv1.Subnet) bool {
		return len(c.usage.subnets[s.Name]) != 0 && !slices.ContainsFunc(prefixes(s.Spec.CIDRBlock), func(p netip.Prefix) bool {
			return slices.Contains(sources, p)
		})
	})
}

// sources are the ranges that the public SNAT rules of a Vpc translate.
func (c *converter) sources(rules []snatRule, vpc string) []netip.Prefix {
	var out []netip.Prefix
	for _, rule := range rules {
		eip := c.eips[rule.Spec.OvnEip]
		if rule.problem != "" || rule.Spec.Vpc != vpc || c.isShared(eip.Spec.ExternalSubnet) || rule.Spec.VpcSubnet != "" {
			continue
		}
		out = append(out, rule.source)
	}
	return out
}

// A shared services gateway translates private ranges independently of the
// Network's CIDRs. On a router with no Subnets, those rules are only candidates
// for the required initial range. Never reserve a platform plane with one.
func (c *converter) emptyRanges(name string, rules []snatRule, policy rangepolicy.Policy) []netip.Prefix {
	var shared []netip.Prefix
	for _, rule := range rules {
		if rule.problem != "" || rule.Spec.Vpc != name {
			continue
		}
		eip := c.eips[rule.Spec.OvnEip]
		if !c.isShared(eip.Spec.ExternalSubnet) {
			continue
		}
		shared = append(shared, rule.source)
	}
	if public := c.sources(rules, name); len(public) != 0 {
		return public
	}
	return slices.DeleteFunc(shared, func(p netip.Prefix) bool {
		return rangepolicy.Check(p, policy, nil) != nil
	})
}

func (c *converter) networkObjects() error {
	rules, err := c.snatRules()
	if err != nil {
		return err
	}
	for _, name := range slices.Sorted(maps.Keys(c.vpcs)) {
		vpc := c.vpcs[name]
		object := ref("Vpc", name)
		if clusterVpc(name) {
			for _, route := range vpc.Spec.PolicyRoutes {
				c.skip(object, "the policy route of priority %d stays on the cluster router; no object owns it", route.Priority)
			}
			continue
		}
		if !c.named(object, name) || !c.checkFields("Vpc", name, "defaultSubnet", "namespaces", "staticRoutes", "vpcPeerings",
			"enableExternal", "extraExternalSubnets", "enableBfd", "dynamicRouting") {
			continue
		}
		subnets := c.subnetsOf(name)
		users := map[string]bool{}
		var ranges []netip.Prefix
		for _, subnet := range subnets {
			maps.Copy(users, c.usage.subnets[subnet.Name])
			for _, ns := range subnet.Spec.Namespaces {
				users[ns] = true
			}
			ranges = append(ranges, prefixes(subnet.Spec.CIDRBlock)...)
		}
		namespace, ok := c.namespaceOf("Vpc", vpc, vpc.Spec.Namespaces, users)
		if !ok {
			c.block(object, "no namespace: name one in the overrides")
			continue
		}
		policy := rangepolicy.ForNamespace(c.cfg, namespace)
		live := ranges
		if len(live) == 0 {
			// A router with no live switch has no foreign range to
			// grandfather, even when a public SNAT supplies the range.
			empty := policy
			empty.Reserved = slices.Concat(policy.Reserved, prefixes(c.cfg.PlatformCIDRs...))
			for _, ext := range slices.Sorted(maps.Keys(c.external)) {
				empty.Reserved = append(empty.Reserved, prefixes(c.external[ext].Spec.CIDRs...)...)
			}
			ranges = c.emptyRanges(name, rules, empty)
			if !slices.Contains(c.cfg.PlatformNamespaces, namespace) {
				policy = empty
			}
			if len(ranges) == 0 {
				c.block(object, "it has no Subnet and no usable SNAT range for the Network")
				continue
			}
			c.skip(object, "it has no Subnet. The Network takes %s from its SNAT rules", strings.Join(cover(ranges), ", "))
		}

		// A range of a Network is never removed again, and a wider one than the Subnets would
		// overlap every peer. So what SNAT translates beyond the Subnets stays out.
		// The gateway of the Network also translates the ranges of those that leave through it.
		given := append(slices.Clone(ranges), c.takers(name)...)
		for _, source := range c.sources(rules, name) {
			if len(subnets) != 0 && !slices.ContainsFunc(given, func(p netip.Prefix) bool { return contains(p, source) }) {
				c.skip(object, "SNAT translates %s, which is not inside a range of a Subnet; the Network does not get it", source)
			}
		}
		cidrs := cover(ranges)
		if len(cidrs) > maxCIDRs {
			c.block(object, "it has %d ranges and a Network takes %d", len(cidrs), maxCIDRs)
			continue
		}
		accepted := true
		for _, prefix := range prefixes(cidrs...) {
			if refusal := rangepolicy.Check(prefix, policy, nil); refusal != nil && !rangepolicy.MayRetain(c.cfg, prefix, live) {
				c.block(object, "%s", refusal.Message)
				accepted = false
			}
		}

		// A shared EgressGateway would give a way out to a router that has none today.
		spec := netv1.NetworkSpec{CIDRs: cidrs, StaticRoutes: c.staticRoutes(vpc, cidrs), InternetAccess: netv1.InternetAccessPrivate}
		var status netv1.NetworkStatus
		status.OVNName = name
		// During the dry run the router controller cannot publish live status.
		// Seed only the validated initial ranges, never a refused addition.
		if accepted {
			status.AcceptedCIDRs = slices.Clone(cidrs)
		}
		if d := vpc.Spec.DynamicRouting; d != nil && d.Enabled {
			status.VRFID = int32(d.VrfID) // #nosec G115 -- a routing table id
		}
		if vpc.Spec.EnableExternal && len(vpc.Spec.ExtraExternalSubnets) == 0 {
			c.block(object, "enableExternal without extraExternalSubnets uses a default that no object names")
		}
		for _, subnet := range vpc.Spec.ExtraExternalSubnets {
			external := c.external[subnet]
			if external == nil {
				c.block(object, "the external network %s is not converted", subnet)
				continue
			}
			// The controller refuses other purposes here and keeps the ports of the router.
			if external.Spec.Purpose == netv1.PurposeAddresses {
				spec.ExternalNetworkRefs = append(spec.ExternalNetworkRefs, netv1.LocalRef{Name: external.Name})
			}
			port := c.eips[name+"-"+subnet]
			if port == nil {
				c.block(object, "the address of its router port on %s (OvnEip %s-%s) is not in the dump", subnet, name, subnet)
				continue
			}
			status.ExternalAddresses = append(status.ExternalAddresses, netv1.ExternalAddress{
				ExternalNetwork: external.Name, Address: port.Spec.V4Ip, MAC: port.Spec.MacAddress,
			})
		}
		for _, subnet := range slices.Sorted(maps.Keys(c.external)) {
			if c.isShared(subnet) && c.identity[name][subnet] == "" {
				c.skip(object, "it has no identity on the shared services network %s today and gets one", subnet)
			}
		}
		for _, external := range slices.Sorted(maps.Keys(c.identity[name])) {
			status.SharedServices = append(status.SharedServices, netv1.SharedServicesAttachment{ExternalNetwork: external, Identity: c.identity[name][external]})
		}

		out := &netv1.Network{ObjectMeta: publicMeta(namespace, name, vpc), Spec: spec, Status: status}
		adopts(&out.ObjectMeta, name)
		c.networks[name] = out
		c.emit("Network", out)
	}
	return nil
}

// dhcp reads the options of the engine. Nil means that they cannot be expressed.
func dhcp(s *fabricv1.Subnet) (*netv1.DHCP, string) {
	out := &netv1.DHCP{Enabled: s.Spec.EnableDHCP, MTU: int32(s.Spec.Mtu)} // #nosec G115 -- an MTU
	options := s.Spec.DHCPv4Options
	for options != "" {
		key, rest, _ := strings.Cut(options, "=")
		value := rest
		options = ""
		if strings.HasPrefix(rest, "{") {
			inside, after, _ := strings.Cut(rest[1:], "}")
			value, options = inside, strings.TrimPrefix(strings.TrimSpace(after), ",")
		} else if before, after, found := strings.Cut(rest, ","); found {
			value, options = before, after
		}
		switch strings.TrimSpace(key) {
		case "router":
			if value != s.Spec.Gateway {
				return nil, "the DHCP router is not the gateway"
			}
		case "lease_time":
		case "mtu":
			mtu, err := strconv.ParseInt(value, 10, 32)
			if err != nil {
				return nil, "the DHCP mtu is not a number"
			}
			out.MTU = int32(mtu)
		case "dns_server":
			for _, server := range strings.FieldsFunc(value, func(r rune) bool { return r == ';' || r == ',' || r == ' ' }) {
				if _, err := netip.ParseAddr(server); err != nil {
					return nil, "a DHCP DNS server is not an address"
				}
				out.DNSServers = append(out.DNSServers, server)
			}
		default:
			return nil, "the DHCP option " + strings.TrimSpace(key) + " cannot be expressed"
		}
	}
	if out.MTU != 0 && (out.MTU < 576 || out.MTU > 9000) {
		return nil, "the MTU is out of range"
	}
	return out, ""
}

func (c *converter) subnetObjects() error {
	for _, name := range slices.Sorted(maps.Keys(c.subnets)) {
		record := c.subnets[name]
		object := ref("Subnet", name)
		if c.external[name] != nil {
			continue
		}
		if clusterVpc(record.Spec.Vpc) {
			if name != util.DefaultSubnet && name != "join" {
				c.skip(object, "a subnet of the cluster router stays a record; no Network owns it")
			}
			continue
		}
		network := c.networks[record.Spec.Vpc]
		if network == nil {
			c.block(object, "its Vpc %s is not converted", record.Spec.Vpc)
			continue
		}
		if !c.named(object, name) || !c.checkFields("Subnet", name, "default", "vpc", "protocol", "namespaces", "cidrBlock", "gateway",
			"excludeIps", "provider", "gatewayType", "mtu", "private", "allowSubnets", "enableDHCP", "dhcpV4Options", "enableLb",
			"disableGatewayCheck", "disableInterConnection") {
			continue
		}
		if t := record.Spec.GatewayType; t != "" && t != fabricv1.GWDistributedType {
			c.block(object, "a centralized gateway cannot be expressed")
			continue
		}
		if record.Spec.Private {
			c.block(object, "private lets the ports of the Subnet reach each other, which an isolated Subnet does not")
			continue
		}
		options, problem := dhcp(record)
		if options == nil {
			c.block(object, "%s", problem)
			continue
		}
		spec := netv1.SubnetSpec{
			NetworkRef: netv1.ObjectRef{Name: network.Name}, CIDRs: cidrsOf(record), Gateway: record.Spec.Gateway,
			DHCP: options,
		}
		for _, entry := range record.Spec.ExcludeIps {
			if !slices.Contains(strings.Split(record.Spec.Gateway, ","), entry) {
				spec.ExcludeIPs = append(spec.ExcludeIPs, entry)
			}
		}
		var others []string
		for _, users := range []map[string]bool{c.usage.subnets[name], c.boundNamespaces(name)} {
			for ns := range users {
				if ns != network.Namespace && !slices.Contains(others, ns) {
					others = append(others, ns)
				}
			}
		}
		if len(others) != 0 {
			// A selector permits only what it matches, the own namespace of the Subnet too.
			others = append(others, network.Namespace)
			slices.Sort(others)
			spec.AllowedNamespaces = namespaceSelector(others)
		}
		out := &netv1.Subnet{ObjectMeta: publicMeta(network.Namespace, name, record), Spec: spec}
		adopts(&out.ObjectMeta, name)
		out.Status.OVNName = name
		c.subnetObjectsBy[name] = out
		c.emit("Subnet", out)
	}
	c.defaultSubnets()
	return nil
}

// Include namespace bindings without a workload or an explicit Subnet entry.
func (c *converter) boundNamespaces(name string) map[string]bool {
	record := c.subnets[name]
	bound := setOf(record.Spec.Namespaces)
	if vpc := c.vpcs[record.Spec.Vpc]; vpc != nil && vpc.Spec.DefaultSubnet == name {
		for _, ns := range vpc.Spec.Namespaces {
			if ns != metav1.NamespaceSystem {
				bound[ns] = true
			}
		}
	}
	return bound
}

// A Vpc can bind its default Subnet without listing the namespace on the Subnet.
// The legacy controller ignores this binding for kube-system.
func (c *converter) vpcDefault(name, namespace string) bool {
	vpc := c.vpcs[c.subnets[name].Spec.Vpc]
	return namespace != metav1.NamespaceSystem && vpc != nil && vpc.Spec.DefaultSubnet == name &&
		slices.Contains(vpc.Spec.Namespaces, namespace)
}

// Prefer the default of the Vpc, then a binding with workloads, then the first name.
func (c *converter) defaultSubnets() {
	rank := func(name, namespace string) int {
		if c.vpcDefault(name, namespace) {
			return 0
		}
		if c.usage.subnets[name][namespace] {
			return 1
		}
		return 2
	}
	bound := map[string][]string{}
	for _, name := range slices.Sorted(maps.Keys(c.subnetObjectsBy)) {
		namespace := c.subnetObjectsBy[name].Namespace
		if c.vpcDefault(name, namespace) || slices.Contains(c.subnets[name].Spec.Namespaces, namespace) {
			bound[namespace] = append(bound[namespace], name)
		}
	}
	for _, namespace := range slices.Sorted(maps.Keys(bound)) {
		names := bound[namespace]
		slices.SortStableFunc(names, func(a, b string) int { return rank(a, namespace) - rank(b, namespace) })
		c.subnetObjectsBy[names[0]].Spec.Default = true
		for _, other := range names[1:] {
			c.skip(ref("Subnet", other), "it binds the namespace %s, whose default is the Subnet %s; the record keeps its binding", namespace, names[0])
		}
	}
}

func setOf(values []string) map[string]bool {
	out := map[string]bool{}
	for _, v := range values {
		out[v] = true
	}
	return out
}

func (c *converter) ipPools() error {
	for _, pool := range c.pools {
		object := ref("IPPool", pool.Name)
		subnet := c.subnetObjectsBy[pool.Spec.Subnet]
		if subnet == nil {
			c.skip(object, "its Subnet %s is not converted; the record stays", pool.Spec.Subnet)
			continue
		}
		if !c.named(object, pool.Name) {
			continue
		}
		if pool.Spec.EnableAddressSet || slices.ContainsFunc(pool.Spec.Namespaces, func(ns string) bool { return ns != subnet.Namespace }) {
			c.block(object, "enableAddressSet and namespaces other than that of the Subnet cannot be expressed")
			continue
		}
		out := &netv1.IPPool{ObjectMeta: publicMeta(subnet.Namespace, pool.Name, &pool), Spec: netv1.IPPoolSpec{
			SubnetRef: netv1.LocalRef{Name: subnet.Name}, IPs: pool.Spec.IPs,
		}}
		adopts(&out.ObjectMeta, pool.Name)
		c.emit("IPPool", out)
	}
	return nil
}
