package subnet

import (
	"net/netip"
	"testing"

	"github.com/stretchr/testify/require"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
)

func TestDualStack(t *testing.T) {
	s := &netv1.Subnet{
		Spec:   netv1.SubnetSpec{CIDRs: []string{"fd00:1::/64", "10.0.0.0/24"}, DHCP: &netv1.DHCP{Enabled: true, MTU: 1400, DNSServers: []string{"1.1.1.1", "fd00::53"}}},
		Status: netv1.SubnetStatus{},
	}
	prefixes := ranges(s)
	require.Equal(t, []netip.Prefix{netip.MustParsePrefix("10.0.0.0/24"), netip.MustParsePrefix("fd00:1::/64")}, prefixes)
	require.Equal(t, []netip.Addr{netip.MustParseAddr("10.0.0.1"), netip.MustParseAddr("fd00:1::1")}, gateways(s, prefixes))
	dhcp := dhcpOf(s, netapi.DefaultConfig(), prefixes)
	require.Equal(t, "mtu=1400,dns_server=1.1.1.1", dhcp.v4)
	require.Equal(t, "dns_server=fd00::53", dhcp.v6)

	// A delegated public range is the IPv6 range of the Subnet.
	s.Spec.CIDRs = []string{"10.0.0.0/24"}
	s.Status.PublicCIDR, s.Status.PublicGateway = "2001:db8::/64", "2001:db8::fe"
	prefixes = ranges(s)
	require.Len(t, prefixes, 2)
	require.Equal(t, netip.MustParseAddr("2001:db8::fe"), gateways(s, prefixes)[1])
}
