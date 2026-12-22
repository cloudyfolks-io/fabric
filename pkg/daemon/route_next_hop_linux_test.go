package daemon

import (
	"net"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/vishvananda/netlink"

	"github.com/cloudyfolks-io/fabric/pkg/request"
)

func TestPodNicRoutesInstallsOnLinkRoutesFirst(t *testing.T) {
	routes := podNicRoutes([]request.Route{
		{Destination: "10.2.0.0/16", Gateway: "10.1.0.1"},
		{Destination: "10.3.0.0/16", Gateway: "10.1.0.1"},
		{Destination: "10.1.0.1/32"},
	}, 7)

	require.Len(t, routes, 3)
	require.Equal(t, "10.1.0.1/32", routes[0].Dst.String())
	require.Equal(t, netlink.SCOPE_LINK, routes[0].Scope)
	require.Equal(t, "10.2.0.0/16", routes[1].Dst.String())
	require.Equal(t, "10.3.0.0/16", routes[2].Dst.String())
}

func TestRouteDiffReplacesARouteWithAStaleNextHop(t *testing.T) {
	_, dst, err := net.ParseCIDR("10.200.0.0/16")
	require.NoError(t, err)
	src := net.ParseIP("10.0.0.5")
	cidrs := []string{dst.String()}

	for _, stale := range []net.IP{nil, net.ParseIP("100.64.0.254")} {
		route := netlink.Route{LinkIndex: 3, Dst: dst, Src: src, Gw: stale}
		toAdd, toDel := routeDiff([]netlink.Route{route}, []netlink.Route{route}, cidrs, nil, "", "", "100.64.0.1", src, nil)
		require.Empty(t, toDel)
		require.Len(t, toAdd, 1)
		require.Equal(t, "100.64.0.1", toAdd[0].Gw.String())
	}

	route := netlink.Route{LinkIndex: 3, Dst: dst, Src: src, Gw: net.ParseIP("100.64.0.1")}
	toAdd, toDel := routeDiff([]netlink.Route{route}, []netlink.Route{route}, cidrs, nil, "", "", "100.64.0.1", src, nil)
	require.Empty(t, toAdd)
	require.Empty(t, toDel)

	// without a gateway there is nothing to route through
	toAdd, _ = routeDiff(nil, nil, cidrs, nil, "", "", "", src, nil)
	require.Empty(t, toAdd)
}
