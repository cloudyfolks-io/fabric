package network

import (
	"testing"

	"github.com/stretchr/testify/require"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
)

var (
	public  = carrier{record: "provider-public", gateways: []string{"203.0.113.1"}}
	backup  = carrier{record: "provider-backup", gateways: []string{"198.51.100.1"}}
	transit = carrier{record: "provider-transit", gateways: []string{"100.65.0.1"}, bgp: true}

	switches = map[string]string{
		"provider-public": "203.0.113.0/24", "provider-backup": "198.51.100.0/24",
		"provider-transit": "100.65.0.0/24", "provider-services": "100.66.0.0/16", "external": "192.0.2.0/24",
	}
)

func dst(cidr, hop string) *fabricv1.StaticRoute {
	return &fabricv1.StaticRoute{Policy: fabricv1.PolicyDst, CIDR: cidr, NextHopIP: hop}
}

func TestPlanRouterWithoutExternalNetwork(t *testing.T) {
	got := planRouter(routerInput{spec: netv1.NetworkSpec{
		CIDRs:        []string{"10.0.0.0/16"},
		StaticRoutes: []netv1.StaticRoute{{CIDR: "192.168.0.0/24", NextHop: "10.0.0.5"}},
	}})
	require.Equal(t, fabricv1.VpcSpec{StaticRoutes: []*fabricv1.StaticRoute{dst("192.168.0.0/24", "10.0.0.5")}}, got)
}

func TestPlanRouterL2(t *testing.T) {
	got := planRouter(routerInput{spec: netv1.NetworkSpec{CIDRs: []string{"10.0.0.0/16"}}, wanted: []carrier{public, backup}, switches: switches})
	require.Equal(t, fabricv1.VpcSpec{
		EnableExternal:       true,
		ExtraExternalSubnets: []string{"provider-public", "provider-backup"},
		StaticRoutes:         []*fabricv1.StaticRoute{dst("0.0.0.0/0", "203.0.113.1")},
	}, got)
}

func TestPlanRouterKeepsTheAttachmentsOfTheRecord(t *testing.T) {
	current := fabricv1.VpcSpec{
		EnableExternal:       true,
		ExtraExternalSubnets: []string{"provider-backup", "provider-services", "provider-gone"},
		StaticRoutes:         []*fabricv1.StaticRoute{{CIDR: "0.0.0.0/0", NextHopIP: "198.51.100.1", Policy: fabricv1.PolicyDst}},
	}
	in := routerInput{current: current, wanted: []carrier{public}, switches: switches}
	got := planRouter(in)
	require.Equal(t, []string{"provider-backup", "provider-services", "provider-public"}, got.ExtraExternalSubnets)
	require.Equal(t, []*fabricv1.StaticRoute{dst("0.0.0.0/0", "198.51.100.1")}, got.StaticRoutes, "the next hop of the record stays")

	in.detach = map[string]bool{"provider-backup": true}
	got = planRouter(in)
	require.Equal(t, []string{"provider-services", "provider-public"}, got.ExtraExternalSubnets)
	require.Equal(t, []*fabricv1.StaticRoute{dst("0.0.0.0/0", "203.0.113.1")}, got.StaticRoutes)
}

func TestPlanRouterKeepsARecordOnTheDefaultExternalSwitch(t *testing.T) {
	current := fabricv1.VpcSpec{EnableExternal: true, StaticRoutes: []*fabricv1.StaticRoute{dst("0.0.0.0/0", "192.0.2.1")}}
	got := planRouter(routerInput{current: current, switches: switches})
	require.Equal(t, current, got)

	got = planRouter(routerInput{current: current, wanted: []carrier{{record: "external", gateways: []string{"192.0.2.254"}}}, switches: switches})
	require.Equal(t, current, got)
}

func TestPlanRouterNamesTheDefaultExternalSwitchOfAnImplicitRecord(t *testing.T) {
	current := fabricv1.VpcSpec{EnableExternal: true, StaticRoutes: []*fabricv1.StaticRoute{dst("0.0.0.0/0", "192.0.2.1")}}
	got := planRouter(routerInput{current: current, wanted: []carrier{backup}, switches: switches})
	require.Equal(t, []string{"external", "provider-backup"}, got.ExtraExternalSubnets)
	require.Equal(t, []*fabricv1.StaticRoute{dst("0.0.0.0/0", "192.0.2.1")}, got.StaticRoutes)
	require.Equal(t, got, planRouter(routerInput{current: got, wanted: []carrier{backup}, switches: switches}))

	got = planRouter(routerInput{current: current, wanted: []carrier{backup}, switches: switches, detach: map[string]bool{"external": true}})
	require.Equal(t, []string{"provider-backup"}, got.ExtraExternalSubnets)
}

func TestPlanRouterBGP(t *testing.T) {
	got := planRouter(routerInput{wanted: []carrier{transit}, switches: switches, vrf: 1000})
	require.Equal(t, fabricv1.VpcSpec{
		EnableExternal:       true,
		EnableBfd:            true,
		ExtraExternalSubnets: []string{"provider-transit"},
		StaticRoutes:         []*fabricv1.StaticRoute{dst("0.0.0.0/0", "100.65.0.1")},
		DynamicRouting: &fabricv1.VpcDynamicRouting{
			Enabled: true, VrfID: 1000, ExternalSubnet: "provider-transit", LocalOnly: true,
			Redistribute: []fabricv1.RedistributeType{fabricv1.RedistributeNAT, fabricv1.RedistributeLB},
		},
	}, got)

	// Without a consumer the routing of the record stays.
	require.Equal(t, got, planRouter(routerInput{current: got, switches: switches, vrf: 1000}))
}

// An adopted record has settings that no Network states. The engine drops them from the
// live router when the record loses them.
func TestPlanRouterBGPKeepsTheRoutingOfTheRecord(t *testing.T) {
	current := planRouter(routerInput{wanted: []carrier{transit}, switches: switches, vrf: 1000})
	current.DynamicRouting.VrfName, current.DynamicRouting.MaintainVrf = "vrf1000", true
	got := planRouter(routerInput{current: current, wanted: []carrier{transit}, switches: switches, vrf: 1000})
	require.Equal(t, current.DynamicRouting, got.DynamicRouting)
}

// externalNetworkRefs of an L2 pool does not name the transit network, which the router
// still needs for BGP.
func TestPlanRouterNeverDetachesTheSwitchOfDynamicRouting(t *testing.T) {
	current := planRouter(routerInput{wanted: []carrier{transit}, switches: switches, vrf: 1000})
	got := planRouter(routerInput{
		current: current, wanted: []carrier{public}, switches: switches, vrf: 1000,
		detach: map[string]bool{"provider-transit": true},
	})
	require.Equal(t, []string{"provider-transit", "provider-public"}, got.ExtraExternalSubnets)
	require.Equal(t, current.DynamicRouting, got.DynamicRouting)
	require.Equal(t, current.StaticRoutes, got.StaticRoutes)
}

func TestPlanRouterDefaultRouteOfIPv6(t *testing.T) {
	dual := carrier{record: "provider-public", gateways: []string{"203.0.113.1", "2001:db8::1"}}
	got := planRouter(routerInput{spec: netv1.NetworkSpec{CIDRs: []string{"10.0.0.0/16", "fd00::/64"}}, wanted: []carrier{dual}, switches: switches})
	require.Equal(t, []*fabricv1.StaticRoute{dst("0.0.0.0/0", "203.0.113.1"), dst("::/0", "2001:db8::1")}, got.StaticRoutes)
}

func TestPlanRouterMergesContributors(t *testing.T) {
	got := planRouter(routerInput{
		spec: netv1.NetworkSpec{StaticRoutes: []netv1.StaticRoute{{CIDR: "10.1.0.0/16", NextHop: "10.0.0.5"}}},
		parts: []netapi.RouterParts{
			{
				StaticRoutes:    []fabricv1.StaticRoute{{CIDR: "10.1.0.0/16", NextHopIP: "100.96.0.2"}, {CIDR: "10.2.0.0/16", NextHopIP: "100.96.0.2"}},
				Peerings:        []fabricv1.VpcPeering{{RemoteVpc: "b", LocalConnectIP: "100.96.0.1/30"}},
				ExternalSubnets: []string{"provider-public"},
			},
			{
				PolicyRoutes: []fabricv1.PolicyRoute{{Priority: 30000, Match: "ip4.src == 10.0.0.9", Action: fabricv1.PolicyRouteActionAllow}},
				Peerings:     []fabricv1.VpcPeering{{RemoteVpc: "b", LocalConnectIP: "100.96.0.9/30"}},
			},
		},
	})
	require.Equal(t, fabricv1.VpcSpec{
		EnableExternal:       true,
		ExtraExternalSubnets: []string{"provider-public"},
		StaticRoutes:         []*fabricv1.StaticRoute{dst("10.1.0.0/16", "10.0.0.5"), dst("10.2.0.0/16", "100.96.0.2")},
		PolicyRoutes:         []*fabricv1.PolicyRoute{{Priority: 30000, Match: "ip4.src == 10.0.0.9", Action: fabricv1.PolicyRouteActionAllow}},
		VpcPeerings:          []*fabricv1.VpcPeering{{RemoteVpc: "b", LocalConnectIP: "100.96.0.1/30"}},
	}, got)
}

func TestEgressMode(t *testing.T) {
	shared, dedicated := netapi.RouterParts{Egress: netv1.EgressShared}, netapi.RouterParts{Egress: netv1.EgressDedicated}
	private := netv1.NetworkSpec{InternetAccess: netv1.InternetAccessPrivate}
	require.Equal(t, netv1.EgressNone, egressMode(netv1.NetworkSpec{}, nil))
	require.Equal(t, netv1.EgressShared, egressMode(netv1.NetworkSpec{}, []netapi.RouterParts{shared}))
	require.Equal(t, netv1.EgressDedicated, egressMode(netv1.NetworkSpec{}, []netapi.RouterParts{shared, dedicated}))
	require.Equal(t, netv1.EgressPrivate, egressMode(private, []netapi.RouterParts{shared}))
	require.Equal(t, netv1.EgressDedicated, egressMode(private, []netapi.RouterParts{dedicated}))
}

func TestChangedFieldsIgnoresTheFormOfTheWriter(t *testing.T) {
	record := fabricv1.VpcSpec{
		Namespaces:     []string{"a"},
		StaticRoutes:   []*fabricv1.StaticRoute{{CIDR: "0.0.0.0/0", NextHopIP: "192.0.2.1"}},
		VpcPeerings:    []*fabricv1.VpcPeering{},
		DynamicRouting: &fabricv1.VpcDynamicRouting{},
	}
	wanted := fabricv1.VpcSpec{StaticRoutes: []*fabricv1.StaticRoute{dst("0.0.0.0/0", "192.0.2.1")}}
	require.Empty(t, changedFields(record, wanted))
	wanted.EnableBfd = true
	require.Equal(t, []string{"enableBfd"}, changedFields(record, wanted))
}

func TestPlanRouterLeavesByTheDefaultRouteOfAContributor(t *testing.T) {
	// The router is on the transit network and also has a public address in use; it still
	// leaves through the peering.
	current := fabricv1.VpcSpec{
		EnableExternal: true, EnableBfd: true, ExtraExternalSubnets: []string{"provider-transit"},
		StaticRoutes: []*fabricv1.StaticRoute{dst("0.0.0.0/0", "169.254.0.1")},
	}
	in := routerInput{
		current: current, wanted: []carrier{public}, switches: switches,
		parts: []netapi.RouterParts{{
			Peerings:     []fabricv1.VpcPeering{{RemoteVpc: "hub", LocalConnectIP: "169.254.0.2/30"}},
			StaticRoutes: []fabricv1.StaticRoute{{CIDR: "0.0.0.0/0", NextHopIP: "169.254.0.1"}},
		}},
	}
	require.Equal(t, []*fabricv1.StaticRoute{dst("0.0.0.0/0", "169.254.0.1")}, planRouter(in).StaticRoutes)
}
