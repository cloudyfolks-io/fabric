package egress_test

import (
	"fmt"
	"net/netip"
	"testing"

	"github.com/stretchr/testify/require"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/feature/egress"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/netapitest"
	"github.com/cloudyfolks-io/fabric/pkg/ovs"
)

// The table of Bedrock: a Network keeps its source address only with these blocks.
func TestBlocks(t *testing.T) {
	a, b := netip.MustParseAddr("203.0.113.10"), netip.MustParseAddr("203.0.113.11")
	blocks, err := egress.Blocks(netip.MustParsePrefix("100.67.0.0/17"), 26, []netip.Addr{a, b})
	require.NoError(t, err)
	require.Len(t, blocks, 512)
	for index, want := range map[int]egress.Block{
		0:   {CIDR: netip.MustParsePrefix("100.67.0.0/26"), Address: a},
		1:   {CIDR: netip.MustParsePrefix("100.67.0.64/26"), Address: b},
		2:   {CIDR: netip.MustParsePrefix("100.67.0.128/26"), Address: a},
		511: {CIDR: netip.MustParsePrefix("100.67.127.192/26"), Address: b},
	} {
		require.Equal(t, want, blocks[index])
	}
}

func TestBlocksInvalid(t *testing.T) {
	a := []netip.Addr{netip.MustParseAddr("203.0.113.10")}
	for name, tc := range map[string]struct {
		identities string
		prefix     int
		addresses  []netip.Addr
	}{
		"block larger than the range": {"100.67.0.0/17", 16, a},
		"more than 4096 blocks":       {"100.64.0.0/10", 26, a},
		"no address":                  {"100.67.0.0/17", 26, nil},
		"IPv6 identities":             {"fd00::/64", 26, a},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := egress.Blocks(netip.MustParsePrefix(tc.identities), tc.prefix, tc.addresses)
			require.Error(t, err)
		})
	}
}

func TestSources(t *testing.T) {
	cidrs := []string{"10.0.0.0/16", "192.168.1.0/24", "203.0.113.0/24", "fd00::/64"}
	require.Equal(t, []string{"10.0.0.0/16", "192.168.1.0/24"}, egress.Sources(cidrs, nil))
	require.Equal(t, []string{"10.0.0.0/16"}, egress.Sources(cidrs, []string{"192.168.0.0/16", "10.0.1.0/24"}))
	require.Empty(t, egress.Sources(cidrs, []string{"10.0.0.0/8", "192.168.1.0/24"}))
}

func TestPolicyRoutes(t *testing.T) {
	require.Equal(t, []fabricv1.PolicyRoute{
		{Priority: 30000, Action: fabricv1.PolicyRouteActionAllow, Match: "ip4.src == {10.0.1.0/24, 10.0.2.5}"},
		{Priority: 20000, Action: fabricv1.PolicyRouteActionReroute, NextHopIP: "100.66.0.2", Match: "ip4.src == {10.0.0.0/16} && ip4.dst != {10.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16, 100.64.0.0/10}"},
	}, egress.PolicyRoutes([]string{"10.0.0.0/16"}, []string{"10.0.2.5", "10.0.1.0/24", "fd00::1"}, netip.MustParseAddr("100.66.0.2")))
}

func TestSyncRouter(t *testing.T) {
	nb := netapitest.NewNB(t)
	require.NoError(t, nb.CreateLogicalRouter("egw.a"))
	ids := map[string]string{"network.cloudyfolks.io/owner": "egress/EgressGateway//a/uid"}
	cfg := egress.Router{Name: "egw.a", NextHop: netip.MustParseAddr("192.0.2.1"), Identities: netip.MustParsePrefix("100.67.0.0/17"), BlockedPorts: []int32{587, 25}}

	require.NoError(t, egress.SyncRouter(nb, ids, cfg))
	require.NoError(t, egress.SyncRouter(nb, ids, cfg))
	requireRoutes(t, nb, ids, "0.0.0.0/0 via 192.0.2.1")
	requirePolicies(t, nb, "31000 drop ip4.src == 100.67.0.0/17 && tcp.dst == {25, 587}")

	cfg.NextHop, cfg.BlockedPorts = netip.MustParseAddr("192.0.2.9"), []int32{25}
	require.NoError(t, egress.SyncRouter(nb, ids, cfg))
	requireRoutes(t, nb, ids, "0.0.0.0/0 via 192.0.2.9")
	requirePolicies(t, nb, "31000 drop ip4.src == 100.67.0.0/17 && tcp.dst == {25}")

	cfg.BlockedPorts = nil
	require.NoError(t, egress.SyncRouter(nb, ids, cfg))
	requirePolicies(t, nb)
}

func requireRoutes(t *testing.T, nb *ovs.OVNNbClient, ids map[string]string, want ...string) {
	t.Helper()
	routes, err := nb.ListLogicalRouterStaticRoutes("egw.a", nil, nil, "", ids)
	require.NoError(t, err)
	var got []string
	for _, r := range routes {
		got = append(got, r.IPPrefix+" via "+r.Nexthop)
	}
	require.ElementsMatch(t, want, got)
}

func requirePolicies(t *testing.T, nb *ovs.OVNNbClient, want ...string) {
	t.Helper()
	policies, err := nb.ListLogicalRouterPolicies("egw.a", -1, nil, false)
	require.NoError(t, err)
	var got []string
	for _, p := range policies {
		got = append(got, fmt.Sprintf("%d %s %s", p.Priority, p.Action, p.Match))
	}
	require.ElementsMatch(t, want, got)
}
