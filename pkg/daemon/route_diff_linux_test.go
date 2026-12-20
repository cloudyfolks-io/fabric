package daemon

import (
	"net"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/vishvananda/netlink"
)

func mustCIDR(t *testing.T, s string) *net.IPNet {
	t.Helper()
	_, n, err := net.ParseCIDR(s)
	require.NoError(t, err)
	return n
}

// A host VLAN interface in a provider subnet (the BGP transit leg br-public.30 with 100.65.0.11/24)
// has the connected route of that subnet. Fabric must not replace it with a route through ovn0, or
// the host loses the subnet of its own interface (the BGP sessions to the ToRs then go out of the
// management interface with the wrong source and never come up).
func TestRouteDiffKeepsTheConnectedRouteOfAHostInterface(t *testing.T) {
	const ovn0, leg = 30, 111
	connected := netlink.Route{LinkIndex: leg, Dst: mustCIDR(t, "100.65.0.0/24"), Src: net.ParseIP("100.65.0.11"), Scope: netlink.SCOPE_LINK}
	joinRoute := netlink.Route{LinkIndex: ovn0, Dst: mustCIDR(t, "100.96.0.0/16"), Src: net.ParseIP("100.96.0.2"), Scope: netlink.SCOPE_LINK}
	all := []netlink.Route{connected, joinRoute}
	nodeNic := []netlink.Route{joinRoute}

	toAdd, toDel := routeDiff(nodeNic, all, []string{"10.200.0.0/16", "100.65.0.0/24", "100.96.0.0/16"}, []string{"100.96.0.0/16"},
		"100.96.0.2", "", "100.96.0.1", net.ParseIP("172.31.10.11"), nil)

	require.Empty(t, toDel)
	require.Len(t, toAdd, 1, "only the pod CIDR gets a route through ovn0: %v", toAdd)
	require.Equal(t, "10.200.0.0/16", toAdd[0].Dst.String())
}

// A route of Fabric through ovn0 to a CIDR that the host also routes through another interface is
// deleted (the host route wins), and a CIDR without a host route still gets its route.
func TestRouteDiffDeletesItsOwnRouteThatConflictsWithAHostRoute(t *testing.T) {
	const ovn0, leg = 30, 111
	connected := netlink.Route{LinkIndex: leg, Dst: mustCIDR(t, "100.65.0.0/24"), Src: net.ParseIP("100.65.0.11"), Scope: netlink.SCOPE_LINK}
	own := netlink.Route{LinkIndex: ovn0, Dst: mustCIDR(t, "100.65.0.0/24"), Src: net.ParseIP("172.31.10.11"), Gw: net.ParseIP("100.96.0.1")}
	toAdd, toDel := routeDiff([]netlink.Route{own}, []netlink.Route{connected, own}, []string{"100.65.0.0/24", "192.0.2.0/24"}, nil,
		"100.96.0.2", "", "100.96.0.1", net.ParseIP("172.31.10.11"), nil)

	require.Len(t, toDel, 1)
	require.Equal(t, ovn0, toDel[0].LinkIndex)
	require.Len(t, toAdd, 1)
	require.Equal(t, "192.0.2.0/24", toAdd[0].Dst.String())
}
