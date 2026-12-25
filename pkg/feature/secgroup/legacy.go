package secgroup

import (
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strconv"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
)

// maxRules is the MaxItems of the rule lists of a SecurityGroup.
const maxRules = 100

// LegacyGroup is a security group record of an earlier release.
type LegacyGroup struct {
	Name string
	Spec fabricv1.SecurityGroupSpec
}

// LegacyProblem is what a legacy group says that a SecurityGroup cannot.
type LegacyProblem struct {
	Group   string
	Message string
}

// ConvertLegacy returns the specs of the groups, by the name of the legacy group. A group
// reference in them names a legacy group too. groups are all groups of the cluster, because
// the rules of the groups of a port are ordered together. A rule that cannot be expressed
// is left out or made stricter, never wider, and is a problem. The exception: a rule with a
// group peer holds for both address families, also when the legacy rule named only one.
func ConvertLegacy(groups []LegacyGroup) (map[string]netv1.SecurityGroupSpec, []LegacyProblem, error) {
	priority, err := priorities(groups)
	if err != nil {
		return nil, nil, err
	}
	names := map[string]bool{}
	for _, g := range groups {
		names[g.Name] = true
	}

	specs := make(map[string]netv1.SecurityGroupSpec, len(groups))
	var problems []LegacyProblem
	for _, g := range groups {
		report := func(format string, args ...any) {
			problems = append(problems, LegacyProblem{Group: g.Name, Message: fmt.Sprintf(format, args...)})
		}
		// The default drop of the first tier comes before every later tier, so a rule of a
		// later tier only sees what a pass rule sends there.
		later := g.Spec.Tier != 0
		if later {
			report("tier %d is gone: its allow rules are left out, and its deny rules, ordered by priority with those of all groups, can deny more", g.Spec.Tier)
		}

		convert := func(direction string, rules []fabricv1.SecurityGroupRule) []netv1.EgressRule {
			var out []netv1.EgressRule
			seen := map[netv1.RuleMatch]map[string]bool{}
			add := func(m netv1.RuleMatch, p netv1.Peer) {
				// An IPv4 and an IPv6 rule for a group are one rule for both families.
				key := p.CIDR
				if p.SecurityGroupRef != nil {
					key = "group " + p.SecurityGroupRef.Name
				}
				if seen[m][key] {
					return
				}
				if seen[m] == nil {
					seen[m] = map[string]bool{}
				}
				seen[m][key] = true
				out = append(out, netv1.EgressRule{RuleMatch: m, To: p})
			}
			for i, r := range rules {
				m, p, err := convertRule(r, report, fmt.Sprintf("%s rule %d", direction, i))
				if err != nil {
					report("%s rule %d is left out: %v", direction, i, err)
					continue
				}
				if m == nil {
					continue
				}
				if later && m.Action == netv1.RuleAllow {
					report("%s rule %d is left out: it allows only what a pass rule sends to tier %d", direction, i, g.Spec.Tier)
					continue
				}
				m.Priority = priority[r.Priority]
				if ref := p.SecurityGroupRef; ref != nil && !names[ref.Name] {
					report("%s rule %d names the group %s, which does not exist", direction, i, ref.Name)
				}
				add(*m, p)
			}
			switch {
			case !g.Spec.AllowSameGroupTraffic:
			case later:
				report("allowSameGroupTraffic is left out for %s: it allows only what a pass rule sends to tier %d", direction, g.Spec.Tier)
			default:
				// The lowest priority: every rule of the group comes first, and at a tie
				// a deny wins.
				add(netv1.RuleMatch{Action: netv1.RuleAllow, Priority: maxRulePriority, Protocol: netv1.RuleProtocolAll},
					netv1.Peer{SecurityGroupRef: &netv1.LocalRef{Name: g.Name}})
			}
			if len(out) > maxRules {
				report("%d %s rules are more than the %d that a SecurityGroup holds", len(out), direction, maxRules)
			}
			return out
		}

		var spec netv1.SecurityGroupSpec
		for _, r := range convert("ingress", g.Spec.IngressRules) {
			spec.Ingress = append(spec.Ingress, netv1.IngressRule{RuleMatch: r.RuleMatch, From: r.To})
		}
		spec.Egress = convert("egress", g.Spec.EgressRules)
		specs[g.Name] = spec
	}
	return specs, problems, nil
}

// convertRule returns no match for a rule that is left out with a report, and an error for
// one that did nothing before either or cannot be read.
func convertRule(r fabricv1.SecurityGroupRule, report func(string, ...any), name string) (*netv1.RuleMatch, netv1.Peer, error) {
	var none netv1.Peer
	m := &netv1.RuleMatch{Protocol: netv1.RuleProtocolAll}
	switch r.Policy {
	case fabricv1.SgPolicyAllow:
		m.Action = netv1.RuleAllow
	case fabricv1.SgPolicyDrop:
		m.Action = netv1.RuleDeny
	case fabricv1.SgPolicyPass:
		// Left out, a later allow of the group would accept what it passes on.
		m.Action = netv1.RuleDeny
		report("%s is stricter: policy pass is gone, so it denies what it passed on", name)
	default:
		return nil, none, fmt.Errorf("unknown policy %q", r.Policy)
	}

	if r.LocalAddress != "" {
		// The source port range only counts together with a local address.
		if m.Action == netv1.RuleAllow {
			report("%s is left out: local address %s and its source ports cannot be expressed", name, r.LocalAddress)
			return nil, none, nil
		}
		report("%s denies every local address: local address %s and its source ports cannot be expressed", name, r.LocalAddress)
	}

	switch r.Protocol {
	case "", fabricv1.SgProtocolALL:
	case fabricv1.SgProtocolICMP:
		m.Protocol = netv1.RuleProtocolICMP
	case fabricv1.SgProtocolTCP, fabricv1.SgProtocolUDP:
		m.Protocol = netv1.RuleProtocolTCP
		if r.Protocol == fabricv1.SgProtocolUDP {
			m.Protocol = netv1.RuleProtocolUDP
		}
		low, high := r.PortRangeMin, r.PortRangeMax
		switch {
		case low < 1 || high > 65535 || low > high:
			return nil, none, fmt.Errorf("invalid port range %d to %d", low, high)
		case low == 1 && high == 65535:
		case low == high:
			m.Ports = strconv.Itoa(low)
		default:
			m.Ports = fmt.Sprintf("%d-%d", low, high)
		}
	default:
		return nil, none, fmt.Errorf("unknown protocol %q", r.Protocol)
	}

	switch r.RemoteType {
	case fabricv1.SgRemoteTypeSg:
		return m, netv1.Peer{SecurityGroupRef: &netv1.LocalRef{Name: r.RemoteSecurityGroup}}, nil
	case fabricv1.SgRemoteTypeAddress:
		prefix, err := legacyPrefix(r.RemoteAddress)
		if err != nil || prefix.Addr().Is4() != (r.IPVersion == "ipv4") {
			return nil, none, fmt.Errorf("remote address %q is not an %s address or range", r.RemoteAddress, r.IPVersion)
		}
		return m, netv1.Peer{CIDR: prefix.String()}, nil
	}
	return nil, none, fmt.Errorf("unknown remote type %q", r.RemoteType)
}

func legacyPrefix(address string) (netip.Prefix, error) {
	if addr, err := netip.ParseAddr(address); err == nil {
		return netip.PrefixFrom(addr, addr.BitLen()), nil
	}
	prefix, err := netip.ParsePrefix(address)
	return prefix.Masked(), err
}

// priorities maps each legacy priority to one of 1 to 1000 in the same order. It keeps the
// numbers when all of them fit.
func priorities(groups []LegacyGroup) (map[int]int32, error) {
	used := map[int]bool{}
	for _, g := range groups {
		for _, r := range slices.Concat(g.Spec.IngressRules, g.Spec.EgressRules) {
			used[r.Priority] = true
		}
	}
	sorted := slices.Sorted(maps.Keys(used))
	keep := len(sorted) == 0 || (sorted[0] >= 1 && sorted[len(sorted)-1] <= maxRulePriority)
	if !keep && len(sorted) > maxRulePriority {
		return nil, fmt.Errorf("%d distinct rule priorities do not fit into 1 to %d", len(sorted), maxRulePriority)
	}
	result := make(map[int]int32, len(sorted))
	for i, p := range sorted {
		result[p] = int32(i + 1)
		if keep {
			result[p] = int32(p) // #nosec G115 -- at most maxRulePriority
		}
	}
	return result, nil
}
