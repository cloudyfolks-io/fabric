package secgroup

import (
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

// ErrInvalidRule says that a rule cannot be compiled.
var ErrInvalidRule = errors.New("invalid security group rule")

const (
	defaultRulePriority = 500
	maxRulePriority     = 1000
)

type aclSpec struct {
	direction string
	priority  int
	match     string
	action    string
}

type compiled struct {
	acls []aclSpec
	// Port groups that the rules name.
	remotes []string
}

// rule is an ingress or an egress rule with its direction.
type rule struct {
	netv1.RuleMatch
	peer      netv1.Peer
	direction string
	name      string
}

func rulesOf(spec netv1.SecurityGroupSpec) []rule {
	rules := make([]rule, 0, len(spec.Ingress)+len(spec.Egress))
	for i, r := range spec.Ingress {
		rules = append(rules, rule{r.RuleMatch, r.From, ovnnb.ACLDirectionToLport, fmt.Sprintf("ingress[%d]", i)})
	}
	for i, r := range spec.Egress {
		rules = append(rules, rule{r.RuleMatch, r.To, ovnnb.ACLDirectionFromLport, fmt.Sprintf("egress[%d]", i)})
	}
	return rules
}

// compile returns every ACL of the group. With a MissingGroupsError it returns the ACLs of
// the other rules.
func compile(portGroup string, spec netv1.SecurityGroupSpec, remote Remote) (compiled, error) {
	result := compiled{acls: defaults(portGroup)}
	missing := &MissingGroupsError{Applied: true}
	for _, r := range rulesOf(spec) {
		action, priority, err := r.verdict()
		if err != nil {
			return compiled{}, fmt.Errorf("%w: %s: %w", ErrInvalidRule, r.name, err)
		}
		protocols, err := r.protocols()
		if err != nil {
			return compiled{}, fmt.Errorf("%w: %s: %w", ErrInvalidRule, r.name, err)
		}

		var peers []peer
		switch ref := r.peer.SecurityGroupRef; {
		case ref != nil && r.peer.CIDR == "":
			group, found := remote(ref.Name)
			if !found {
				missing.Groups = append(missing.Groups, ref.Name)
				missing.Applied = missing.Applied && r.Action != netv1.RuleDeny
				continue
			}
			result.remotes = append(result.remotes, group)
			v4, v6 := AddressSetNames(group)
			peers = []peer{{"ip4", "$" + v4}, {"ip6", "$" + v6}}
		case ref == nil:
			p, err := cidrPeer(r.peer.CIDR)
			if err != nil {
				return compiled{}, fmt.Errorf("%w: %s: %w", ErrInvalidRule, r.name, err)
			}
			peers = []peer{p}
		default:
			return compiled{}, fmt.Errorf("%w: %s: cidr and securityGroupRef are both set", ErrInvalidRule, r.name)
		}

		port, side := "outport", ".src"
		if r.direction == ovnnb.ACLDirectionFromLport {
			port, side = "inport", ".dst"
		}
		for _, p := range peers {
			parts := []string{port + " == @" + portGroup, p.family, p.family + side + " == " + p.address}
			if protocol := protocols[p.family]; protocol != "" {
				parts = append(parts, protocol)
			}
			result.acls = append(result.acls, aclSpec{r.direction, priority, strings.Join(parts, " && "), action})
		}
	}
	result.acls = unique(result.acls)
	if len(missing.Groups) != 0 {
		slices.Sort(missing.Groups)
		missing.Groups = slices.Compact(missing.Groups)
		return result, missing
	}
	return result, nil
}

func unique(acls []aclSpec) []aclSpec {
	seen := make(map[aclSpec]bool, len(acls))
	return slices.DeleteFunc(acls, func(a aclSpec) bool {
		defer func() { seen[a] = true }()
		return seen[a]
	})
}

func (r rule) verdict() (action string, priority int, err error) {
	p := r.Priority
	if p == 0 {
		p = defaultRulePriority
	}
	if p < 1 || p > maxRulePriority {
		return "", 0, fmt.Errorf("priority %d is not in 1 to %d", p, maxRulePriority)
	}
	switch r.Action {
	case "", netv1.RuleAllow:
		return ovnnb.ACLActionAllowRelated, netapi.SecurityGroupRulePriority(p, false), nil
	case netv1.RuleDeny:
		return ovnnb.ACLActionDrop, netapi.SecurityGroupRulePriority(p, true), nil
	}
	return "", 0, fmt.Errorf("unknown action %q", r.Action)
}

// protocols is the protocol clause of the match for each address family.
func (r rule) protocols() (map[string]string, error) {
	both := func(clause string) map[string]string { return map[string]string{"ip4": clause, "ip6": clause} }
	name := strings.ToLower(string(r.Protocol))
	switch r.Protocol {
	case netv1.RuleProtocolTCP, netv1.RuleProtocolUDP, netv1.RuleProtocolSCTP:
		if r.Ports == "" {
			return both(name), nil
		}
		low, high, err := portRange(r.Ports)
		if err != nil {
			return nil, err
		}
		return both(fmt.Sprintf("%d <= %s.dst <= %d", low, name, high)), nil
	}
	if r.Ports != "" {
		return nil, errors.New("ports need protocol TCP, UDP or SCTP")
	}
	switch r.Protocol {
	case "", netv1.RuleProtocolAll:
		return both(""), nil
	case netv1.RuleProtocolICMP:
		return map[string]string{"ip4": "icmp4", "ip6": "icmp6"}, nil
	}
	return nil, fmt.Errorf("unknown protocol %q", r.Protocol)
}

func portRange(ports string) (low, high uint64, err error) {
	first, last, ranged := strings.Cut(ports, "-")
	if !ranged {
		last = first
	}
	low, errLow := strconv.ParseUint(first, 10, 16)
	high, errHigh := strconv.ParseUint(last, 10, 16)
	if errLow != nil || errHigh != nil || low == 0 || low > high {
		return 0, 0, fmt.Errorf("ports %q are not a port or a range of 1 to 65535, the lower one first", ports)
	}
	return low, high, nil
}

type peer struct{ family, address string }

func cidrPeer(cidr string) (peer, error) {
	prefix, err := netip.ParsePrefix(cidr)
	if err != nil {
		return peer{}, fmt.Errorf("cidr %q: %w", cidr, err)
	}
	family := "ip4"
	if !prefix.Addr().Is4() {
		family = "ip6"
	}
	return peer{family, prefix.Masked().String()}, nil
}

// defaults are the ACLs of every group: ARP, ND, DHCP and VRRP pass, all other IP traffic
// that no rule allows is dropped.
func defaults(portGroup string) []aclSpec {
	var acls []aclSpec
	// The matches are the ones of an earlier release, so a group that is taken over keeps them.
	for _, d := range []struct{ direction, port, icmpv6, dhcpv4, dhcpv6 string }{
		{
			ovnnb.ACLDirectionToLport, "outport", "{130, 134, 135, 136}",
			"udp.src == 67 && udp.dst == 68", "udp.src == 547 && udp.dst == 546",
		},
		{
			ovnnb.ACLDirectionFromLport, "inport", "{130, 133, 135, 136}",
			"udp.src == 68 && udp.dst == 67", "udp.src == 546 && udp.dst == 547",
		},
	} {
		add := func(priority int, action, match string) {
			acls = append(acls, aclSpec{d.direction, priority, d.port + " == @" + portGroup + " && " + match, action})
		}
		for _, match := range []string{
			"arp",
			"icmp6.type == " + d.icmpv6 + " && icmp6.code == 0 && ip.ttl == 255",
			d.dhcpv4 + " && ip4",
			d.dhcpv6 + " && ip6",
		} {
			add(netapi.ACLPrioritySecurityGroupBase, ovnnb.ACLActionAllowRelated, match)
		}
		// A deny rule may drop VRRP, which the default drop must not.
		add(vrrpPriority, ovnnb.ACLActionAllowRelated, "ip.proto == 112")
		add(netapi.ACLPrioritySecurityGroupDrop, ovnnb.ACLActionDrop, "ip")
	}
	return acls
}

var vrrpPriority, _ = strconv.Atoi(util.SecurityGroupLowBasePriority)
