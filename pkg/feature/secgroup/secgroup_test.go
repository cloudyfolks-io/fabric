package secgroup_test

import (
	"cmp"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/feature/secgroup"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/netapitest"
	"github.com/cloudyfolks-io/fabric/pkg/ovs"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

const pg = "ovn.sg.sg.0001"

var owner = netapi.Owner{Kind: "SecurityGroup", Namespace: "ns", Name: "web", UID: "u1"}

type acl struct {
	direction string
	priority  int
	match     string
	action    string
}

func aclsOf(t *testing.T, nb *ovs.OVNNbClient, portGroup string) []ovnnb.ACL {
	t.Helper()
	rows, err := nb.ListAcls("", map[string]string{"parent": portGroup})
	require.NoError(t, err)
	return rows
}

func ruleACLs(t *testing.T, nb *ovs.OVNNbClient) []acl {
	t.Helper()
	var got []acl
	for _, row := range aclsOf(t, nb, pg) {
		require.Equal(t, util.NetpolACLTier, row.Tier)
		if row.Priority >= netapi.ACLPrioritySecurityGroupRuleFirst && row.Priority <= netapi.ACLPrioritySecurityGroupRuleLast {
			got = append(got, acl{row.Direction, row.Priority, row.Match, row.Action})
		}
	}
	slices.SortFunc(got, func(a, b acl) int { return cmp.Or(cmp.Compare(b.priority, a.priority), cmp.Compare(a.match, b.match)) })
	return got
}

func noRemote(string) (string, bool) { return "", false }

func match(action netv1.RuleAction, priority int32, protocol netv1.RuleProtocol, ports string) netv1.RuleMatch {
	return netv1.RuleMatch{Action: action, Priority: priority, Protocol: protocol, Ports: ports}
}

func ingress(m netv1.RuleMatch, cidr string) netv1.IngressRule {
	return netv1.IngressRule{RuleMatch: m, From: netv1.Peer{CIDR: cidr}}
}

func group(name string) netv1.Peer {
	return netv1.Peer{SecurityGroupRef: &netv1.LocalRef{Name: name}}
}

func TestSyncMatchesAndPriorities(t *testing.T) {
	nb := netapitest.NewNB(t)
	remote := func(name string) (string, bool) { return "ovn.sg.sg." + name, name == "db" }
	spec := netv1.SecurityGroupSpec{
		Ingress: []netv1.IngressRule{
			ingress(match("", 0, "", ""), "10.0.0.7/24"),
			ingress(match(netv1.RuleDeny, 1, netv1.RuleProtocolTCP, "80"), "10.0.0.9/32"),
			ingress(match(netv1.RuleAllow, 1000, netv1.RuleProtocolUDP, "1000-2000"), "2001:db8::5/64"),
			ingress(match(netv1.RuleAllow, 500, netv1.RuleProtocolICMP, ""), "::/0"),
		},
		Egress: []netv1.EgressRule{
			{RuleMatch: match(netv1.RuleAllow, 500, netv1.RuleProtocolICMP, ""), To: netv1.Peer{CIDR: "0.0.0.0/0"}},
			{RuleMatch: match(netv1.RuleDeny, 500, netv1.RuleProtocolSCTP, ""), To: group("db")},
		},
	}
	require.NoError(t, secgroup.Sync(nb, owner, pg, spec, remote))

	require.Equal(t, []acl{
		{"to-lport", 4099, "outport == @ovn.sg.sg.0001 && ip4 && ip4.src == 10.0.0.9/32 && 80 <= tcp.dst <= 80", "drop"},
		{"from-lport", 3101, "inport == @ovn.sg.sg.0001 && ip4 && ip4.dst == $ovn.sg.sg.db.associated.v4 && sctp", "drop"},
		{"from-lport", 3101, "inport == @ovn.sg.sg.0001 && ip6 && ip6.dst == $ovn.sg.sg.db.associated.v6 && sctp", "drop"},
		{"from-lport", 3100, "inport == @ovn.sg.sg.0001 && ip4 && ip4.dst == 0.0.0.0/0 && icmp4", "allow-related"},
		{"to-lport", 3100, "outport == @ovn.sg.sg.0001 && ip4 && ip4.src == 10.0.0.0/24", "allow-related"},
		{"to-lport", 3100, "outport == @ovn.sg.sg.0001 && ip6 && ip6.src == ::/0 && icmp6", "allow-related"},
		{"to-lport", 2100, "outport == @ovn.sg.sg.0001 && ip6 && ip6.src == 2001:db8::/64 && 1000 <= udp.dst <= 2000", "allow-related"},
	}, ruleACLs(t, nb))

	var drops, base, vrrp int
	for _, row := range aclsOf(t, nb, pg) {
		require.Equal(t, owner.Value(netapi.WriterSecurityGroup), row.ExternalIDs[netapi.OwnerKey])
		switch row.Priority {
		case netapi.ACLPrioritySecurityGroupDrop:
			require.Equal(t, "drop", row.Action)
			drops++
		case netapi.ACLPrioritySecurityGroupBase:
			base++
		case 2005:
			vrrp++
		}
	}
	require.Equal(t, 2, drops, "one default drop for each direction")
	require.Equal(t, 8, base, "ARP, ND, DHCPv4 and DHCPv6 for each direction")
	require.Equal(t, 2, vrrp)

	group, err := nb.GetPortGroup(pg, false)
	require.NoError(t, err)
	require.Len(t, group.ACLs, len(aclsOf(t, nb, pg)))
	require.Equal(t, owner.Value(netapi.WriterSecurityGroup), group.ExternalIDs[netapi.OwnerKey])
	v4, v6 := secgroup.AddressSetNames(pg)
	remoteV4, remoteV6 := secgroup.AddressSetNames("ovn.sg.sg.db")
	for _, name := range []string{v4, v6, remoteV4, remoteV6} {
		set, err := nb.GetAddressSet(name, false)
		require.NoError(t, err)
		if name == v4 || name == v6 {
			require.Equal(t, owner.Value(netapi.WriterSecurityGroup), set.ExternalIDs[netapi.OwnerKey])
		} else {
			require.NotContains(t, set.ExternalIDs, netapi.OwnerKey, "the other group stamps its own sets")
		}
	}
}

func uuids(rows []ovnnb.ACL) []string {
	ids := make([]string, 0, len(rows))
	for _, row := range rows {
		ids = append(ids, row.UUID)
	}
	slices.Sort(ids)
	return ids
}

func TestSyncChangesOnlyWhenNeeded(t *testing.T) {
	nb := netapitest.NewNB(t)
	spec := netv1.SecurityGroupSpec{Ingress: []netv1.IngressRule{
		ingress(match("", 500, netv1.RuleProtocolTCP, "80"), "0.0.0.0/0"),
		ingress(match("", 500, netv1.RuleProtocolTCP, "80"), "0.0.0.0/0"),
	}}
	require.NoError(t, secgroup.Sync(nb, owner, pg, spec, noRemote))
	before := uuids(aclsOf(t, nb, pg))
	require.Len(t, ruleACLs(t, nb), 1, "equal rules make one ACL")

	require.NoError(t, secgroup.Sync(nb, owner, pg, spec, noRemote))
	require.Equal(t, before, uuids(aclsOf(t, nb, pg)))

	spec.Ingress = spec.Ingress[:1]
	spec.Ingress[0].Ports = "443"
	require.NoError(t, secgroup.Sync(nb, owner, pg, spec, noRemote))
	require.Equal(t, []acl{{"to-lport", 3100, "outport == @" + pg + " && ip4 && ip4.src == 0.0.0.0/0 && 443 <= tcp.dst <= 443", "allow-related"}}, ruleACLs(t, nb))
}

// A group of an earlier release keeps its port group, its members and its address sets.
func TestSyncTakesOverAGroup(t *testing.T) {
	nb := netapitest.NewNB(t)
	legacyIDs := map[string]string{"type": "security_group", "sg": "sg-0001"}
	require.NoError(t, nb.CreatePortGroup(pg, legacyIDs))
	v4, v6 := secgroup.AddressSetNames(pg)
	for _, name := range []string{v4, v6} {
		require.NoError(t, nb.CreateAddressSet(name, map[string]string{"sg": "sg-0001"}))
	}
	require.NoError(t, nb.AddressSetUpdateAddress(v4, "10.0.0.5"))
	require.NoError(t, nb.CreateSgBaseACL("sg-0001", ovnnb.ACLDirectionToLport))
	var legacyMatches []string
	for _, row := range aclsOf(t, nb, pg) {
		legacyMatches = append(legacyMatches, row.Match)
	}
	require.NotEmpty(t, legacyMatches)

	require.NoError(t, secgroup.Sync(nb, owner, pg, netv1.SecurityGroupSpec{}, noRemote))
	var matches []string
	for _, row := range aclsOf(t, nb, pg) {
		matches = append(matches, row.Match)
	}
	require.Subset(t, matches, legacyMatches, "no base allow changes its match")

	for _, row := range aclsOf(t, nb, pg) {
		require.Equal(t, owner.Value(netapi.WriterSecurityGroup), row.ExternalIDs[netapi.OwnerKey])
		require.Equal(t, util.NetpolACLTier, row.Tier)
	}
	require.Len(t, aclsOf(t, nb, pg), 12)
	group, err := nb.GetPortGroup(pg, false)
	require.NoError(t, err)
	require.Len(t, group.ACLs, 12)
	require.Equal(t, "sg-0001", group.ExternalIDs["sg"])
	set, err := nb.GetAddressSet(v4, false)
	require.NoError(t, err)
	require.Equal(t, []string{"10.0.0.5"}, set.Addresses)
	require.Equal(t, owner.Value(netapi.WriterSecurityGroup), set.ExternalIDs[netapi.OwnerKey])

	// The same object after a restore has another UID, and its rows are still its own.
	restored := owner
	restored.UID = "u2"
	require.NoError(t, secgroup.Sync(nb, restored, pg, netv1.SecurityGroupSpec{}, noRemote))
	require.Len(t, aclsOf(t, nb, pg), 12)
}

func TestSyncKeepsRowsOfOtherWriters(t *testing.T) {
	nb := netapitest.NewNB(t)
	require.NoError(t, secgroup.Sync(nb, owner, pg, netv1.SecurityGroupSpec{}, noRemote))
	foreign := &ovnnb.ACL{
		UUID: "foreign", Direction: "to-lport", Priority: netapi.ACLPriorityPlatformAllow, Match: "ip4", Action: "allow-related",
		ExternalIDs: map[string]string{"parent": pg, netapi.OwnerKey: owner.Value(netapi.WriterGateway)},
	}
	ops, err := nb.CreateAclsOps(pg, "pg", foreign)
	require.NoError(t, err)
	require.NoError(t, nb.Transact("foreign", ops))

	spec := netv1.SecurityGroupSpec{Ingress: []netv1.IngressRule{ingress(match("", 0, "", ""), "0.0.0.0/0")}}
	require.NoError(t, secgroup.Sync(nb, owner, pg, spec, noRemote))
	require.Len(t, aclsOf(t, nb, pg), 14)
}

func TestSyncMissingGroup(t *testing.T) {
	nb := netapitest.NewNB(t)
	allow := netv1.IngressRule{From: group("gone")}
	other := ingress(match("", 0, "", ""), "10.0.0.0/8")
	spec := netv1.SecurityGroupSpec{Ingress: []netv1.IngressRule{allow, other}}

	err := secgroup.Sync(nb, owner, pg, spec, noRemote)
	var missing *secgroup.MissingGroupsError
	require.ErrorAs(t, err, &missing)
	require.Equal(t, []string{"gone"}, missing.Groups)
	require.True(t, missing.Applied)
	require.ErrorContains(t, err, "gone")
	require.Len(t, ruleACLs(t, nb), 1, "the rest is programmed")
	before := uuids(aclsOf(t, nb, pg))

	spec.Ingress[0].Action = netv1.RuleDeny
	spec.Ingress[1].From.CIDR = "192.168.0.0/16"
	err = secgroup.Sync(nb, owner, pg, spec, noRemote)
	require.ErrorAs(t, err, &missing)
	require.False(t, missing.Applied)
	require.Equal(t, before, uuids(aclsOf(t, nb, pg)), "a deny rule that cannot be programmed keeps the old ACLs")
}

func TestSyncInvalidRule(t *testing.T) {
	cidr := "10.0.0.0/8"
	for name, rule := range map[string]netv1.IngressRule{
		"cidr":             ingress(match("", 0, "", ""), "10.0.0.1"),
		"ports order":      ingress(match("", 0, netv1.RuleProtocolTCP, "90-80"), cidr),
		"port zero":        ingress(match("", 0, netv1.RuleProtocolTCP, "0"), cidr),
		"port too high":    ingress(match("", 0, netv1.RuleProtocolTCP, "70000"), cidr),
		"ports text":       ingress(match("", 0, netv1.RuleProtocolTCP, "80 || ip"), cidr),
		"ports for icmp":   ingress(match("", 0, netv1.RuleProtocolICMP, "80"), cidr),
		"protocol":         ingress(match("", 0, "GRE", ""), cidr),
		"action":           ingress(match("Log", 0, "", ""), cidr),
		"priority":         ingress(match("", 1001, "", ""), cidr),
		"no peer":          {},
		"two peers":        {From: netv1.Peer{CIDR: cidr, SecurityGroupRef: &netv1.LocalRef{Name: "x"}}},
		"priority below 1": ingress(match("", -1, "", ""), cidr),
	} {
		t.Run(name, func(t *testing.T) {
			nb := netapitest.NewNB(t)
			good := netv1.SecurityGroupSpec{Ingress: []netv1.IngressRule{ingress(match("", 0, "", ""), cidr)}}
			require.NoError(t, secgroup.Sync(nb, owner, pg, good, noRemote))
			before := uuids(aclsOf(t, nb, pg))

			err := secgroup.Sync(nb, owner, pg, netv1.SecurityGroupSpec{Ingress: []netv1.IngressRule{rule}}, noRemote)
			require.ErrorIs(t, err, secgroup.ErrInvalidRule)
			require.Equal(t, before, uuids(aclsOf(t, nb, pg)))
		})
	}
}

// A group without ACLs has nothing to keep. Its ports must not be open meanwhile.
func TestSyncNewGroupThatFailsDropsEverything(t *testing.T) {
	nb := netapitest.NewNB(t)
	spec := netv1.SecurityGroupSpec{Ingress: []netv1.IngressRule{
		{RuleMatch: netv1.RuleMatch{Action: netv1.RuleDeny}, From: group("gone")},
		ingress(match("", 0, "", ""), "0.0.0.0/0"),
	}}
	require.Error(t, secgroup.Sync(nb, owner, pg, spec, noRemote))
	require.Empty(t, ruleACLs(t, nb))
	require.Len(t, aclsOf(t, nb, pg), 12)
}

func TestSyncRefusesANameThatOVNCannotMatch(t *testing.T) {
	nb := netapitest.NewNB(t)
	require.Error(t, secgroup.Sync(nb, owner, "sg-0001", netv1.SecurityGroupSpec{}, noRemote))
	groups, err := nb.ListPortGroups(nil)
	require.NoError(t, err)
	require.Empty(t, groups)
}

func TestDelete(t *testing.T) {
	nb := netapitest.NewNB(t)
	require.NoError(t, secgroup.Delete(nb, pg), "nothing to delete")
	spec := netv1.SecurityGroupSpec{Ingress: []netv1.IngressRule{ingress(match("", 0, "", ""), "0.0.0.0/0")}}
	require.NoError(t, secgroup.Sync(nb, owner, pg, spec, noRemote))
	other := "ovn.sg.sg.0002"
	require.NoError(t, secgroup.Sync(nb, netapi.Owner{Kind: "SecurityGroup", Namespace: "ns", Name: "other"}, other, spec, noRemote))

	require.NoError(t, secgroup.Delete(nb, pg))
	require.Empty(t, aclsOf(t, nb, pg))
	exists, err := nb.PortGroupExists(pg)
	require.NoError(t, err)
	require.False(t, exists)
	v4, v6 := secgroup.AddressSetNames(pg)
	sets, err := nb.ListAddressSets(nil)
	require.NoError(t, err)
	for _, set := range sets {
		require.NotContains(t, []string{v4, v6}, set.Name)
	}
	require.Len(t, sets, 2)
	require.Len(t, aclsOf(t, nb, other), 13)
}
