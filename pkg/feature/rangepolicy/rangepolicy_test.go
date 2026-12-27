package rangepolicy

import (
	"net/netip"
	"testing"

	"github.com/stretchr/testify/require"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
)

func prefixes(s ...string) []netip.Prefix {
	out := make([]netip.Prefix, len(s))
	for i, v := range s {
		out[i] = netip.MustParsePrefix(v)
	}
	return out
}

func named(name, cidr string) Named {
	return Named{Name: name, CIDR: netip.MustParsePrefix(cidr)}
}

func TestCheck(t *testing.T) {
	policy := Policy{Reserved: prefixes("10.96.0.0/12", "100.112.0.0/16"), Allowed: prefixes("10.0.0.0/8", "fd00::/8")}
	others := []Named{named("Subnet a/one", "10.1.0.0/24"), named("Subnet a/two", "fd00:1::/64")}

	for name, c := range map[string]struct {
		cidr    string
		policy  Policy
		reason  string
		message string
	}{
		"free":                         {cidr: "10.2.0.0/24", policy: policy},
		"free IPv6":                    {cidr: "fd00:2::/64", policy: policy},
		"no limits":                    {cidr: "203.0.113.0/24"},
		"reserved":                     {cidr: "10.100.0.0/16", policy: policy, reason: netv1.ReasonCIDRReserved, message: "10.96.0.0/12"},
		"holds a reserved range":       {cidr: "100.64.0.0/10", policy: policy, reason: netv1.ReasonCIDRReserved, message: "100.112.0.0/16"},
		"outside of the allowed":       {cidr: "192.168.0.0/24", policy: policy, reason: netv1.ReasonCIDROutsideAllowed, message: "10.0.0.0/8, fd00::/8"},
		"larger than an allowed":       {cidr: "8.0.0.0/6", policy: Policy{Allowed: prefixes("10.0.0.0/8")}, reason: netv1.ReasonCIDROutsideAllowed},
		"family without allowed range": {cidr: "fd00::/64", policy: Policy{Allowed: prefixes("10.0.0.0/8")}, reason: netv1.ReasonCIDROutsideAllowed},
		"overlap":                      {cidr: "10.1.0.128/25", policy: policy, reason: netv1.ReasonCIDROverlap, message: "10.1.0.0/24 of Subnet a/one"},
		"holds a used range":           {cidr: "fd00::/16", policy: policy, reason: netv1.ReasonCIDROverlap, message: "Subnet a/two"},
	} {
		t.Run(name, func(t *testing.T) {
			refusal := Check(netip.MustParsePrefix(c.cidr), c.policy, others)
			if c.reason == "" {
				require.Nil(t, refusal)
				return
			}
			require.NotNil(t, refusal)
			require.Equal(t, c.reason, refusal.Reason)
			require.Contains(t, refusal.Message, c.message)
		})
	}
}

func TestRoute(t *testing.T) {
	routes := []Named{named("Network a/one", "10.1.0.0/16")}

	refusal := Route(netip.MustParsePrefix("10.1.0.0/16"), routes)
	require.NotNil(t, refusal)
	require.Equal(t, netv1.ReasonCIDROverlap, refusal.Reason)
	require.Contains(t, refusal.Message, "Network a/one")

	// A nested route works by longest prefix.
	require.Nil(t, Route(netip.MustParsePrefix("10.1.1.0/24"), routes))
	require.Nil(t, Route(netip.MustParsePrefix("10.0.0.0/8"), routes))
}
