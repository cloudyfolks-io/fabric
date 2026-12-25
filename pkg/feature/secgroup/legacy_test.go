package secgroup_test

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/feature/secgroup"
)

func legacy(name string, spec fabricv1.SecurityGroupSpec) secgroup.LegacyGroup {
	return secgroup.LegacyGroup{Name: name, Spec: spec}
}

func legacyRule(priority int, remote string) fabricv1.SecurityGroupRule {
	return fabricv1.SecurityGroupRule{
		IPVersion: "ipv4", Priority: priority, RemoteType: fabricv1.SgRemoteTypeAddress,
		RemoteAddress: remote, Policy: fabricv1.SgPolicyAllow,
	}
}

func TestConvertLegacy(t *testing.T) {
	tcp := legacyRule(1, "192.168.1.7")
	tcp.Protocol, tcp.PortRangeMin, tcp.PortRangeMax = fabricv1.SgProtocolTCP, 80, 90
	udp := legacyRule(1000, "10.1.2.3/16")
	udp.Protocol, udp.PortRangeMin, udp.PortRangeMax, udp.Policy = fabricv1.SgProtocolUDP, 53, 53, fabricv1.SgPolicyDrop
	every := legacyRule(10, "2001:db8::1")
	every.IPVersion, every.Protocol, every.PortRangeMin, every.PortRangeMax = "ipv6", fabricv1.SgProtocolTCP, 1, 65535
	ref := fabricv1.SecurityGroupRule{IPVersion: "ipv4", Protocol: fabricv1.SgProtocolICMP, Priority: 2, RemoteType: fabricv1.SgRemoteTypeSg, RemoteSecurityGroup: "db", Policy: fabricv1.SgPolicyAllow}
	ref6 := ref
	ref6.IPVersion = "ipv6"

	specs, problems, err := secgroup.ConvertLegacy([]secgroup.LegacyGroup{
		legacy("web", fabricv1.SecurityGroupSpec{IngressRules: []fabricv1.SecurityGroupRule{tcp, udp, every}, EgressRules: []fabricv1.SecurityGroupRule{ref, ref6}, AllowSameGroupTraffic: true}),
		legacy("db", fabricv1.SecurityGroupSpec{}),
	})
	require.NoError(t, err)
	require.Empty(t, problems)
	self := netv1.RuleMatch{Action: netv1.RuleAllow, Priority: 1000, Protocol: netv1.RuleProtocolAll}
	require.Equal(t, map[string]netv1.SecurityGroupSpec{
		"web": {
			Ingress: []netv1.IngressRule{
				ingress(match(netv1.RuleAllow, 1, netv1.RuleProtocolTCP, "80-90"), "192.168.1.7/32"),
				ingress(match(netv1.RuleDeny, 1000, netv1.RuleProtocolUDP, "53"), "10.1.0.0/16"),
				ingress(match(netv1.RuleAllow, 10, netv1.RuleProtocolTCP, ""), "2001:db8::1/128"),
				{RuleMatch: self, From: group("web")},
			},
			Egress: []netv1.EgressRule{
				{RuleMatch: match(netv1.RuleAllow, 2, netv1.RuleProtocolICMP, ""), To: group("db")},
				{RuleMatch: self, To: group("web")},
			},
		},
		"db": {},
	}, specs)
}

func TestConvertLegacyRanksPriorities(t *testing.T) {
	priorities := func(spec netv1.SecurityGroupSpec) []int32 {
		var got []int32
		for _, rule := range spec.Ingress {
			got = append(got, rule.Priority)
		}
		return got
	}
	specs, problems, err := secgroup.ConvertLegacy([]secgroup.LegacyGroup{
		legacy("a", fabricv1.SecurityGroupSpec{IngressRules: []fabricv1.SecurityGroupRule{legacyRule(16384, "10.0.0.1"), legacyRule(5, "10.0.0.2")}}),
		legacy("b", fabricv1.SecurityGroupSpec{IngressRules: []fabricv1.SecurityGroupRule{legacyRule(900, "10.0.0.3")}}),
	})
	require.NoError(t, err)
	require.Empty(t, problems)
	require.Equal(t, []int32{3, 1}, priorities(specs["a"]))
	require.Equal(t, []int32{2}, priorities(specs["b"]))

	// 1001 distinct priorities do not fit into 1 to 1000.
	groups := []secgroup.LegacyGroup{}
	for i := range 11 {
		rules := []fabricv1.SecurityGroupRule{}
		for j := range 91 {
			rules = append(rules, legacyRule(i*91+j+1, "10.0.0.1"))
		}
		groups = append(groups, legacy(string(rune('a'+i)), fabricv1.SecurityGroupSpec{IngressRules: rules}))
	}
	_, _, err = secgroup.ConvertLegacy(groups)
	require.ErrorContains(t, err, "priorities")
}

func TestConvertLegacyProblems(t *testing.T) {
	pass := legacyRule(1, "10.0.0.1")
	pass.Policy = fabricv1.SgPolicyPass
	localAllow := legacyRule(2, "10.0.0.2")
	localAllow.LocalAddress = "10.9.0.1"
	localDeny := legacyRule(3, "10.0.0.3")
	localDeny.LocalAddress, localDeny.Policy = "10.9.0.1", fabricv1.SgPolicyDrop
	bad := legacyRule(4, "nonsense")
	wrongFamily := legacyRule(5, "2001:db8::1")
	unknown := fabricv1.SecurityGroupRule{IPVersion: "ipv4", Priority: 6, RemoteType: fabricv1.SgRemoteTypeSg, RemoteSecurityGroup: "gone", Policy: fabricv1.SgPolicyAllow}
	many := []fabricv1.SecurityGroupRule{}
	for i := range 101 {
		many = append(many, legacyRule(1, fmt.Sprintf("10.0.0.%d", i)))
	}

	passed := legacyRule(7, "0.0.0.0/0")
	laterDeny := legacyRule(8, "10.0.0.8")
	laterDeny.Policy = fabricv1.SgPolicyDrop

	specs, problems, err := secgroup.ConvertLegacy([]secgroup.LegacyGroup{
		legacy("a", fabricv1.SecurityGroupSpec{IngressRules: []fabricv1.SecurityGroupRule{pass, localAllow, localDeny, bad, wrongFamily, unknown, passed}}),
		legacy("b", fabricv1.SecurityGroupSpec{EgressRules: many}),
		legacy("c", fabricv1.SecurityGroupSpec{IngressRules: []fabricv1.SecurityGroupRule{passed, laterDeny}, Tier: 1, AllowSameGroupTraffic: true}),
	})
	require.NoError(t, err)
	require.Equal(t, []netv1.IngressRule{
		ingress(match(netv1.RuleDeny, 1, netv1.RuleProtocolAll, ""), "10.0.0.1/32"),
		ingress(match(netv1.RuleDeny, 3, netv1.RuleProtocolAll, ""), "10.0.0.3/32"),
		{RuleMatch: netv1.RuleMatch{Action: netv1.RuleAllow, Priority: 6, Protocol: netv1.RuleProtocolAll}, From: group("gone")},
		ingress(match(netv1.RuleAllow, 7, netv1.RuleProtocolAll, ""), "0.0.0.0/0"),
	}, specs["a"].Ingress, "a rule that cannot be expressed never allows more")
	require.Equal(t, netv1.SecurityGroupSpec{
		Ingress: []netv1.IngressRule{ingress(match(netv1.RuleDeny, 8, netv1.RuleProtocolAll, ""), "10.0.0.8/32")},
	}, specs["c"], "an allow of a later tier allows nothing today")

	messages := map[string][]string{}
	for _, p := range problems {
		messages[p.Group] = append(messages[p.Group], p.Message)
	}
	contains := func(group string, wants ...string) {
		require.Len(t, messages[group], len(wants))
		for i, want := range wants {
			require.Contains(t, messages[group][i], want)
		}
	}
	contains("a", "stricter: policy pass", "local address", "local address", "remote address", "remote address", "gone")
	contains("c", "tier 1 is gone", "ingress rule 0 is left out", "for ingress", "for egress")
	require.Len(t, messages["b"], 1)
	require.Contains(t, messages["b"][0], "100")
}
