package subnet

import (
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"sort"
	"strconv"
	"strings"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
)

func networkKey(s *netv1.Subnet) types.NamespacedName {
	namespace := s.Spec.NetworkRef.Namespace
	if namespace == "" {
		namespace = s.Namespace
	}
	return types.NamespacedName{Namespace: namespace, Name: s.Spec.NetworkRef.Name}
}

func parsePrefixes(values []string) []netip.Prefix {
	out := make([]netip.Prefix, 0, len(values))
	for _, v := range values {
		if p, err := netip.ParsePrefix(v); err == nil {
			out = append(out, p)
		}
	}
	return out
}

// ranges are the ranges of the Subnet, IPv4 first, with the delegated public one.
func ranges(s *netv1.Subnet) []netip.Prefix {
	out := parsePrefixes(s.Spec.CIDRs)
	if s.Status.PublicCIDR != "" {
		out = append(out, parsePrefixes([]string{s.Status.PublicCIDR})...)
	}
	slices.SortStableFunc(out, func(a, b netip.Prefix) int { return a.Addr().BitLen() - b.Addr().BitLen() })
	return out
}

// gateways has one address per range: the one of the Subnet, else the first of the range.
func gateways(s *netv1.Subnet, prefixes []netip.Prefix) []netip.Addr {
	out := make([]netip.Addr, 0, len(prefixes))
	for _, prefix := range prefixes {
		gateway := prefix.Masked().Addr().Next()
		for _, wanted := range []string{s.Spec.Gateway, s.Status.PublicGateway} {
			if addr, err := netip.ParseAddr(wanted); err == nil && prefix.Contains(addr) {
				gateway = addr
				break
			}
		}
		out = append(out, gateway)
	}
	return out
}

func outside(s *netv1.Subnet, network *netv1.Network) string {
	// A converted router may not have published its first status yet. Once
	// it has, wait for the router to admit any additional range.
	cidrs := network.Status.AcceptedCIDRs
	if len(cidrs) == 0 {
		cidrs = network.Spec.CIDRs
	}
	outer := parsePrefixes(cidrs)
	for _, cidr := range parsePrefixes(s.Spec.CIDRs) {
		if !slices.ContainsFunc(outer, func(o netip.Prefix) bool { return o.Bits() <= cidr.Bits() && o.Contains(cidr.Addr()) }) {
			return cidr.String()
		}
	}
	return ""
}

// holds says whether other keeps its ranges from s. A programmed Subnet wins over one
// that is not, else the older one, unless it is refused itself.
func holds(other, s *netv1.Subnet) bool {
	programmed := other.Status.OVNName != ""
	if programmed != (s.Status.OVNName != "") {
		return programmed
	}
	if !netapi.Older(other, s) {
		return false
	}
	return programmed || !meta.IsStatusConditionFalse(other.Status.Conditions, netv1.ConditionAccepted)
}

type addressRange struct{ first, last netip.Addr }

func (r addressRange) String() string {
	if r.first == r.last {
		return r.first.String()
	}
	return r.first.String() + ".." + r.last.String()
}

func (r addressRange) contains(a netip.Addr) bool {
	return r.first.Compare(a) <= 0 && a.Compare(r.last) <= 0
}

// excludeIPs writes the excluded addresses and the gateways in the form that the engine
// stores, so that it does not rewrite the record: overlapping entries merged, adjacent
// ones apart, sorted as text.
func excludeIPs(entries []string, prefixes []netip.Prefix, gateways []netip.Addr) ([]string, error) {
	parsed := make([]addressRange, 0, len(entries))
	for _, entry := range entries {
		r, ok := parseRange(entry)
		if !ok || !slices.ContainsFunc(prefixes, func(p netip.Prefix) bool { return p.Contains(r.first) && p.Contains(r.last) }) {
			return nil, fmt.Errorf("excludeIPs entry %q must be an address or an ascending range inside cidrs", entry)
		}
		parsed = append(parsed, r)
	}
	slices.SortFunc(parsed, func(a, b addressRange) int { return a.first.Compare(b.first) })
	var merged []addressRange
	for _, r := range parsed {
		if n := len(merged); n != 0 && !merged[n-1].last.Less(r.first) {
			if merged[n-1].last.Less(r.last) {
				merged[n-1].last = r.last
			}
			continue
		}
		merged = append(merged, r)
	}
	out := make([]string, 0, len(merged)+len(gateways))
	for _, r := range merged {
		out = append(out, r.String())
	}
	for _, gateway := range gateways {
		if !slices.ContainsFunc(merged, func(r addressRange) bool { return r.contains(gateway) }) {
			out = append(out, gateway.String())
		}
	}
	sort.Strings(out)
	return out, nil
}

// covered says whether every address of the entries of excludeIPs stays excluded by by.
// The ranges of by may be adjacent.
func covered(entries, by []string) bool {
	ranges := make([]addressRange, 0, len(by))
	for _, entry := range by {
		if r, ok := parseRange(entry); ok {
			ranges = append(ranges, r)
		}
	}
	slices.SortFunc(ranges, func(a, b addressRange) int { return a.first.Compare(b.first) })
	for _, entry := range entries {
		want, ok := parseRange(entry)
		if !ok {
			return false
		}
		next := want.first
		for _, r := range ranges {
			if next.IsValid() && r.contains(next) {
				next = r.last.Next()
			}
		}
		if next.IsValid() && !want.last.Less(next) {
			return false
		}
	}
	return true
}

func parseRange(entry string) (addressRange, bool) {
	from, to, isRange := strings.Cut(entry, "..")
	if !isRange {
		to = from
	}
	first, firstErr := netip.ParseAddr(from)
	last, lastErr := netip.ParseAddr(to)
	return addressRange{first, last}, firstErr == nil && lastErr == nil && !last.Less(first)
}

type dhcpSettings struct {
	enabled bool
	v4, v6  string
	mtu     uint32
}

func dhcpOf(s *netv1.Subnet, cfg netapi.Config, prefixes []netip.Prefix) dhcpSettings {
	spec := netv1.DHCP{}
	if s.Spec.DHCP != nil {
		spec = *s.Spec.DHCP
	}
	mtu := spec.MTU
	if mtu == 0 {
		mtu = cfg.DefaultSubnetMTU
	}
	out := dhcpSettings{enabled: spec.Enabled, mtu: uint32(max(mtu, 0))} // #nosec G115 -- not negative
	if !spec.Enabled {
		return out
	}
	servers := spec.DNSServers
	if len(servers) == 0 {
		servers = cfg.DefaultDNSServers
	}
	for _, prefix := range prefixes {
		var family []string
		for _, server := range servers {
			if addr, err := netip.ParseAddr(server); err == nil && addr.Is4() == prefix.Addr().Is4() {
				family = append(family, server)
			}
		}
		var options []string
		if prefix.Addr().Is4() && out.mtu != 0 {
			options = append(options, "mtu="+strconv.FormatUint(uint64(out.mtu), 10))
		}
		if len(family) != 0 {
			options = append(options, "dns_server="+strings.Join(family, ";"))
		}
		if prefix.Addr().Is4() {
			out.v4 = strings.Join(options, ",")
		} else {
			out.v6 = strings.Join(options, ",")
		}
	}
	return out
}

// keepDHCPOptions keeps the original option strings when they say what the Subnet wants.
func keepDHCPOptions(have, want *fabricv1.SubnetSpec, adopted bool) {
	recorded := dhcpOptions(have.DHCPv4Options, want.Gateway)
	wanted := dhcpOptions(want.DHCPv4Options, want.Gateway)
	if adopted && have.EnableDHCP && want.EnableDHCP {
		// Conversion takes an explicit DHCP MTU first. While it matches, keep
		// the independent interface MTU (zero lets the daemon choose it).
		// Without an override the engine advertises the interface MTU itself.
		switch {
		case recorded["mtu"] != "" && recorded["mtu"] == wanted["mtu"]:
			want.Mtu = have.Mtu
		case recorded["mtu"] == "" && have.Mtu == want.Mtu:
			delete(wanted, "mtu")
		}
	}
	if maps.Equal(recorded, wanted) {
		want.DHCPv4Options = have.DHCPv4Options
	}
	if maps.Equal(dhcpOptions(have.DHCPv6Options, want.Gateway), dhcpOptions(want.DHCPv6Options, want.Gateway)) {
		want.DHCPv6Options = have.DHCPv6Options
	}
}

// dhcpOptions are the options that a Subnet states, by name. A list is in braces or
// separated by semicolons.
func dhcpOptions(options, gateway string) map[string]string {
	out := map[string]string{}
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
		switch key = strings.TrimSpace(key); {
		case key == "lease_time" || key == "router" && slices.Contains(strings.Split(gateway, ","), value):
		case key == "dns_server":
			out[key] = strings.Join(strings.FieldsFunc(value, func(r rune) bool { return r == ';' || r == ',' || r == ' ' }), ";")
		default:
			out[key] = value
		}
	}
	return out
}
