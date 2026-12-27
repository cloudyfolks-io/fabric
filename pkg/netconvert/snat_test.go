package netconvert

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
)

func TestSNATExplicitSourcePrecedesSubnet(t *testing.T) {
	// This router has no Subnet. An ignored selector must neither change its
	// router nor hide the public range from the Network conversion.
	const (
		vpc    = "t-bbbbbbbbbb-empty"
		source = "10.8.0.0/16"
	)
	rule := engine("OvnSnatRule", "out", obj{"ovnEip": "hold-ip", "vpc": vpc, "v4IpCidr": source, "vpcSubnet": web})
	p := convert(t, Options{}, rule)
	require.Empty(t, blocked(p, ref("OvnEip", "hold-ip")+" snat"))
	require.Equal(t, []string{source}, find[*netv1.Network](t, p, vpc).Spec.CIDRs)
	g := find[*netv1.InternetGateway](t, p, "hold-ip")
	require.Empty(t, g.Spec.SubnetRefs)
	require.Equal(t, &netv1.LegacySNAT{Router: vpc, Sources: []string{source}}, g.Status.LegacySNAT)

	// A mismatched tuple must not seed a permanent Network range.
	rule["status"] = obj{"vpc": vpc, "v4IpCidr": source, "v4Eip": "203.0.113.49"}
	p = convert(t, Options{}, rule)
	require.Contains(t, blocked(p, ref("OvnEip", "hold-ip")+" snat"), "status.v4Eip")
	require.NotContains(t, find[*netv1.Network](t, p, vpc).Spec.CIDRs, source)
}

func TestSNATMatchingAndStatusOnlyTuplesKeepTheOriginalGateway(t *testing.T) {
	want := convert(t, Options{})
	for name, spec := range map[string]obj{
		"explicit":          {"vpc": mainVpc, "v4IpCidr": "10.0.0.0/8"},
		"also names subnet": {"vpc": mainVpc, "v4IpCidr": "10.0.0.0/8", "vpcSubnet": web},
		"also names IP":     {"vpc": mainVpc, "v4IpCidr": "10.0.0.0/8", "ipName": "web-1"},
		"observed router":   {"v4IpCidr": "10.0.0.0/8"},
		"status only":       {},
	} {
		t.Run(name, func(t *testing.T) {
			spec["ovnEip"] = "out-ip"
			rule := engine("OvnSnatRule", "out-0", spec)
			rule["status"] = obj{"ready": true, "vpc": mainVpc, "v4IpCidr": "10.0.0.0/8", "v4Eip": "203.0.113.21"}
			p := convert(t, Options{}, rule)
			require.Equal(t, want.Report, p.Report)
			require.Equal(t, find[*netv1.InternetGateway](t, want, "out-ip"), find[*netv1.InternetGateway](t, p, "out-ip"))
		})
	}
}

func TestSNATObservedSubnetRemainsNarrow(t *testing.T) {
	var rules []obj
	for _, name := range []string{"out-0", "out-1", "out-2"} {
		rule := engine("OvnSnatRule", name, obj{"ovnEip": "out-ip", "vpcSubnet": web})
		rule["status"] = obj{"ready": true, "vpc": mainVpc, "v4IpCidr": "10.1.0.0/24", "v4Eip": "203.0.113.21"}
		rules = append(rules, rule)
	}
	p := convert(t, Options{}, rules...)
	g := find[*netv1.InternetGateway](t, p, "out-ip")
	require.Equal(t, []netv1.LocalRef{{Name: web}}, g.Spec.SubnetRefs)
	require.Equal(t, &netv1.LegacySNAT{Router: mainVpc, Sources: []string{"10.1.0.0/24"}}, g.Status.LegacySNAT)
	require.Equal(t, "203.0.113.21", g.Status.Address)
	require.Contains(t, g.Finalizers, netv1.Finalizer)
}

func TestSNATUncertainTupleBlocksTheEntireGateway(t *testing.T) {
	explicit := obj{"vpc": mainVpc, "v4IpCidr": "10.0.0.0/8", "vpcSubnet": web}
	for _, tc := range []struct {
		name   string
		spec   obj
		status obj
		reason string
	}{
		{"explicit part of Subnet", obj{"vpc": mainVpc, "vpcSubnet": web, "v4IpCidr": "10.1.0.0/25"}, nil, "part of a subnet"},
		{"explicit source needs router", obj{"vpcSubnet": web, "v4IpCidr": "10.0.0.0/8"}, nil, "router"},
		{"incompatible selectors", obj{"vpcSubnet": web, "ipName": "web-1"}, nil, "cannot both be set"},
		{"malformed explicit source", obj{"vpc": mainVpc, "vpcSubnet": web, "v4IpCidr": "bad,10.0.0.0/8"}, nil, "one IPv4 CIDR"},
		{"host bits", obj{"vpc": mainVpc, "v4IpCidr": "10.1.0.1/8"}, nil, "host bits"},
		{"observed router", explicit, obj{"vpc": "blue"}, "status.vpc"},
		{"observed source", explicit, obj{"v4IpCidr": "10.1.0.0/24"}, "status.v4IpCidr"},
		{"observed Subnet source", obj{"vpcSubnet": web}, obj{"v4IpCidr": "10.0.0.0/8"}, "status.v4IpCidr"},
		{"malformed observed source", explicit, obj{"v4IpCidr": "10.0.0.0/8,bad"}, "status.v4IpCidr"},
		{"observed external IP", explicit, obj{"ready": false, "v4Eip": "203.0.113.20"}, "status.v4Eip"},
		{"malformed external IP", explicit, obj{"v4Eip": "bad"}, "status.v4Eip"},
		{"incomplete Ready rule", explicit, obj{"ready": true, "vpc": mainVpc, "v4Eip": "203.0.113.21"}, "incomplete"},
		{"incomplete status only", obj{}, obj{"vpc": mainVpc, "v4IpCidr": "10.0.0.0/8"}, "incomplete"},
		{"malformed status only", obj{}, obj{"vpc": mainVpc, "v4Eip": "203.0.113.21", "v4IpCidr": "bad"}, "one IPv4 CIDR"},
		{"observed IPv6 row", explicit, obj{"v6IpCidr": "fd00::/64", "v6Eip": "2001:db8::1"}, "IPv6"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.spec["ovnEip"] = "out-ip"
			rule := engine("OvnSnatRule", "out-0", tc.spec)
			if tc.status != nil {
				rule["status"] = tc.status
			}
			// out-1 and out-2 are valid. They cannot take over a partial set.
			p := convert(t, Options{}, rule)
			require.Contains(t, blocked(p, ref("OvnEip", "out-ip")+" snat"), tc.reason)
			require.NotContains(t, names(t, p), "InternetGateway "+tenantA+"/out-ip")
		})
	}
}

func TestSNATChecksTheAddressRecordedOnTheEIP(t *testing.T) {
	eip := engine("OvnEip", "out-ip", obj{"externalSubnet": "public", "v4Ip": "203.0.113.21", "type": "nat"})
	eip["status"] = obj{"v4Ip": "203.0.113.49"}
	p := convert(t, Options{}, eip)
	require.Contains(t, blocked(p, ref("OvnEip", "out-ip")), "OvnEip IPv4 address")
	require.NotContains(t, names(t, p), "ElasticIP "+tenantA+"/out-ip")
	require.Contains(t, blocked(p, ref("OvnEip", "out-ip")+" snat"), "OvnEip IPv4 address")
	require.NotContains(t, names(t, p), "InternetGateway "+tenantA+"/out-ip")

	eip["status"] = obj{"v4Ip": "203.0.113.21"}
	p = convert(t, Options{}, eip)
	require.Equal(t, "203.0.113.21", find[*netv1.InternetGateway](t, p, "out-ip").Status.Address)
}

func TestSNATSubnetConflictWithholdsPartialGateway(t *testing.T) {
	const lb = mainVpc + "-lb"
	rule := func(name, eip, subnet string) obj {
		return engine("OvnSnatRule", name, obj{"ovnEip": eip, "vpcSubnet": subnet})
	}
	p := convert(t, Options{},
		engine("OvnEip", "first", obj{"externalSubnet": "public", "v4Ip": "203.0.113.49", "type": "nat"}),
		engine("OvnEip", "third", obj{"externalSubnet": "public", "v4Ip": "203.0.113.50", "type": "nat"}),
		rule("first", "first", web), rule("third", "third", lb),
		rule("out-0", "out-ip", lb), rule("out-1", "out-ip", web), rule("out-2", "out-ip", web))
	require.Contains(t, blocked(p, ref("OvnEip", "out-ip")+" snat"), "already has the gateway first")
	require.NotContains(t, names(t, p), "InternetGateway "+tenantA+"/out-ip")
	require.Equal(t, []netv1.LocalRef{{Name: web}}, find[*netv1.InternetGateway](t, p, "first").Spec.SubnetRefs)
	require.Equal(t, []netv1.LocalRef{{Name: lb}}, find[*netv1.InternetGateway](t, p, "third").Spec.SubnetRefs)
}

func TestSNATRollbackUsesTheSavedPlan(t *testing.T) {
	_, rollback, found := strings.Cut(Runbook(Report{}), "## Rollback")
	require.True(t, found)
	rollback = strings.Join(strings.Fields(rollback), " ")
	for _, gate := range []string{
		"Until step 10", "priority 31400", "Never remove the drops while transit routes remain",
		"status.legacySNAT.router", "status.legacySNAT.sources", "status.address",
		"Restore only missing SNAT rows", "all other NAT rows alone", "verify egress", "After step 10",
	} {
		require.Contains(t, rollback, gate)
	}
}
