package network

import (
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/handoff/route"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/netapitest"
	"github.com/cloudyfolks-io/fabric/pkg/netconvert"
)

// Convert the legacy, still BGP-attached records first, as in the regional
// upgrade. Only the subsequent handoff should select a different carrier.
func TestHandoffAfterConversion(t *testing.T) {
	dump, err := netconvert.ReadDump("../../netconvert/testdata/dump")
	require.NoError(t, err)
	plan, err := netconvert.Convert(dump, netconvert.Options{})
	require.NoError(t, err)
	externals := map[string]*netv1.ExternalNetwork{}
	var n *netv1.Network
	var address *netv1.ElasticIP
	var gateway *netv1.InternetGateway
	for _, obj := range plan.Objects {
		switch v := obj.(type) {
		case *netv1.ExternalNetwork:
			externals[v.Name] = v
		case *netv1.Network:
			if v.Name == "t-aaaaaaaaaa-main" {
				n = v
			}
		case *netv1.ElasticIP:
			if v.Name == "out-ip" {
				address = v
			}
		case *netv1.InternetGateway:
			if v.Name == "out-ip" {
				gateway = v
			}
		}
	}
	require.NotNil(t, n)
	require.NotNil(t, address)
	require.NotNil(t, gateway)
	require.Equal(t, n.Name, gateway.Spec.NetworkRef.Name)
	require.Equal(t, address.Name, gateway.Spec.ElasticIPRef.Name)
	require.Equal(t, "203.0.113.21", gateway.Status.Address)
	require.Equal(t, n.Name, n.Status.OVNName)
	t.Setenv("FABRIC_HANDOFF_ROUTERS", n.Status.OVNName)
	t.Setenv("FABRIC_HANDOFF_TRANSIT_SWITCH", "isolated")
	t.Setenv("FABRIC_HANDOFF_PREVIOUS_SWITCH", "transit")
	t.Setenv("FABRIC_HANDOFF_NEXT_HOP", "100.70.0.1")
	target, ok := route.For(n.Status.OVNName)
	require.True(t, ok)
	old, refusal, err := new(reconciler).carrier(t.Context(), n, externals, address.Spec.ExternalNetworkRef.Name)
	require.NoError(t, err)
	require.Nil(t, refusal)
	require.True(t, old.bgp)
	require.Equal(t, target.Previous, old.record)
	in := routerInput{spec: n.Spec, wanted: []carrier{old}, switches: map[string]string{}}
	for _, link := range n.Status.ExternalAddresses {
		name := link.ExternalNetwork
		in.current.ExtraExternalSubnets = append(in.current.ExtraExternalSubnets, name)
		in.switches[name] = externals[name].Spec.CIDRs[0]
	}
	in.current.EnableExternal = true
	in.current.DynamicRouting = &fabricv1.VpcDynamicRouting{Enabled: true, ExternalSubnet: old.record}
	leg := &fabricv1.Subnet{Spec: fabricv1.SubnetSpec{CIDRBlock: "100.70.0.0/16", Gateway: target.NextHop, Vlan: "inside"}}
	in.handoff(target, leg, &externalPlan{})
	got := planRouter(in)
	require.Nil(t, got.DynamicRouting)
	require.Equal(t, []string{"services", "isolated"}, got.ExtraExternalSubnets)
	require.Equal(t, []*fabricv1.StaticRoute{dst(defaultRouteV4, target.NextHop)}, got.StaticRoutes)
	require.Equal(t, []string{"203.0.113.21"}, address.Status.Addresses)
}

func TestHandoffPlan(t *testing.T) {
	target := route.Target{Transit: "isolated", Previous: transit.record, NextHop: "100.70.0.1"}
	leg := &fabricv1.Subnet{Spec: fabricv1.SubnetSpec{CIDRBlock: "100.70.0.0/16", Gateway: target.NextHop, Vlan: "transit-vlan"}}
	current := planRouter(routerInput{wanted: []carrier{transit}, switches: switches, vrf: 77})
	current.ExtraExternalSubnets = append(current.ExtraExternalSubnets, "provider-services")
	input := routerInput{
		current: current, wanted: []carrier{transit, transit}, switches: switches,
		spec: netv1.NetworkSpec{StaticRoutes: []netv1.StaticRoute{{CIDR: "10.1.0.0/16", NextHop: "10.0.0.3"}}},
		parts: []netapi.RouterParts{{
			Peerings:     []fabricv1.VpcPeering{{RemoteVpc: "b", LocalConnectIP: "100.96.0.1/30"}},
			StaticRoutes: []fabricv1.StaticRoute{*dst("10.2.0.0/16", "100.96.0.2")},
		}},
	}
	move := func(in routerInput, sub *fabricv1.Subnet) fabricv1.VpcSpec {
		in.handoff(target, sub, &externalPlan{})
		return planRouter(in)
	}
	got := move(input, leg)
	require.True(t, got.EnableExternal)
	require.False(t, got.EnableBfd)
	require.Nil(t, got.DynamicRouting)
	require.Equal(t, []string{"provider-services", "isolated"}, got.ExtraExternalSubnets)
	require.Equal(t, []*fabricv1.StaticRoute{
		dst(defaultRouteV4, target.NextHop), dst("10.1.0.0/16", "10.0.0.3"), dst("10.2.0.0/16", "100.96.0.2"),
	}, got.StaticRoutes)
	require.Len(t, got.VpcPeerings, 1)
	require.Equal(t, transit.record, current.ExtraExternalSubnets[0])
	input.current = got
	require.Equal(t, got, move(input, leg), "an adopted port and its route must survive reconciliation")

	// Loss of transit or a conflicting carrier cannot reinstate the old
	// default. Specific customer routes and services stay available.
	closed := move(input, nil)
	require.Equal(t, []string{"provider-services"}, closed.ExtraExternalSubnets)
	require.Equal(t, got.StaticRoutes[1:], closed.StaticRoutes)
	input.spec.CIDRs = []string{"100.70.0.128/25"}
	require.Equal(t, closed, move(input, leg), "a partial overlap is unsafe even when the next hop is outside it")
	input.spec.CIDRs = nil
	input.wanted = []carrier{transit, public}
	require.Equal(t, closed, move(input, leg))
	input.wanted = nil
	require.Equal(t, closed, move(input, leg))
	input.wanted = []carrier{transit}
	input.parts = append(input.parts, netapi.RouterParts{
		Egress: netv1.EgressShared, StaticRoutes: []fabricv1.StaticRoute{*dst(defaultRouteV4, "100.66.0.2")},
		PolicyRoutes: []fabricv1.PolicyRoute{{Action: fabricv1.PolicyRouteActionReroute, NextHopIP: "100.66.0.2"}},
	})
	require.Equal(t, closed, move(input, leg))

	input.parts = []netapi.RouterParts{{
		Peerings:     []fabricv1.VpcPeering{{RemoteVpc: "b", LocalConnectIP: "100.96.0.1/30"}},
		StaticRoutes: []fabricv1.StaticRoute{*dst(defaultRouteV4, "100.96.0.2")},
	}}
	got = move(input, leg)
	require.Equal(t, []string{"provider-services"}, got.ExtraExternalSubnets)
	require.Equal(t, []*fabricv1.StaticRoute{dst("10.1.0.0/16", "10.0.0.3"), dst(defaultRouteV4, "100.96.0.2")}, got.StaticRoutes)

	input.current = fabricv1.VpcSpec{EnableExternal: true, StaticRoutes: []*fabricv1.StaticRoute{dst(defaultRouteV4, "192.0.2.1")}}
	input.parts = nil
	require.Equal(t, []string{"isolated"}, move(input, leg).ExtraExternalSubnets)
	require.False(t, move(input, nil).EnableExternal)
	leg.Spec.Gateway = "100.70.0.2"
	require.False(t, move(input, leg).EnableExternal)
}

func TestHandoffNetwork(t *testing.T) {
	h := start(t)
	n := netapitest.Network(h.ns, "n", "10.0.0.0/16")
	pool := h.externalNetwork(t, "public", "203.0.113.0/24", "203.0.113.1")
	n.Spec.ExternalNetworkRefs = []netv1.LocalRef{{Name: pool.Name}}
	router := netv1.NetworkRecordName(n.Namespace, n.Name)
	h.api.Handoff(t, router, pool.Name)
	leg := "isolated-" + h.ns
	t.Setenv("FABRIC_HANDOFF_TRANSIT_SWITCH", leg)
	h.api.Create(t, &fabricv1.Subnet{ObjectMeta: metav1.ObjectMeta{Name: leg},
		Spec: fabricv1.SubnetSpec{CIDRBlock: "100.70.0.0/16", Gateway: "100.70.0.1", Vlan: "vlan31"}}, n)
	vpc := h.record(t, n)
	h.api.Eventually(t, vpc, func() bool { return vpc.Spec.EnableExternal })
	require.Equal(t, []string{leg}, vpc.Spec.ExtraExternalSubnets)
	require.False(t, vpc.Spec.EnableBfd)
	require.Nil(t, vpc.Spec.DynamicRouting)
	require.Len(t, vpc.Spec.StaticRoutes, 1)
	require.Equal(t, "100.70.0.1", vpc.Spec.StaticRoutes[0].NextHopIP)
	h.program(t, vpc, map[string]string{leg: "100.70.1.11/16"})
	h.waitReason(t, n, netv1.ConditionReady, netv1.ReasonReady)
}
