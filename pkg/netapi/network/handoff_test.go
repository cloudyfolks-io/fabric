package network

import (
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/netapitest"
	"github.com/cloudyfolks-io/fabric/pkg/netconvert"
)

// Convert the legacy, still BGP-attached records first, as in the regional
// upgrade. The live transit, gateway and VRF must survive unchanged.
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
	t.Setenv("FABRIC_HANDOFF_PROVIDER", "provider")
	t.Setenv("FABRIC_HANDOFF_TRANSIT_VLAN", "30")
	t.Setenv("FABRIC_HANDOFF_TRANSIT_SWITCH", "transit")
	t.Setenv("FABRIC_HANDOFF_NEXT_HOP", "192.168.77.1")
	leg, refusal, err := new(reconciler).carrier(t.Context(), n, externals, address.Spec.ExternalNetworkRef.Name)
	require.NoError(t, err)
	require.Nil(t, refusal)
	require.True(t, leg.bgp)
	require.Equal(t, "transit", leg.record)
	in := routerInput{spec: n.Spec, wanted: []carrier{leg, leg}, switches: map[string]string{}, vrf: uint32(n.Status.VRFID)}
	for _, link := range n.Status.ExternalAddresses {
		name := link.ExternalNetwork
		in.current.ExtraExternalSubnets = append(in.current.ExtraExternalSubnets, name)
		in.switches[name] = externals[name].Spec.CIDRs[0]
	}
	in.current.EnableExternal = true
	in.current.DynamicRouting = &fabricv1.VpcDynamicRouting{Enabled: true, ExternalSubnet: leg.record, VrfID: in.vrf, VrfName: "ovnvrf1001"}
	got := planRouter(in)
	require.True(t, got.EnableExternal)
	require.True(t, got.EnableBfd)
	require.True(t, got.DynamicRouting.IsEnabled())
	require.True(t, got.DynamicRouting.LocalOnly)
	require.Equal(t, uint32(1001), got.DynamicRouting.VrfID)
	require.Equal(t, "ovnvrf1001", got.DynamicRouting.VrfName)
	require.Equal(t, []fabricv1.RedistributeType{fabricv1.RedistributeNAT, fabricv1.RedistributeLB}, got.DynamicRouting.Redistribute)
	require.Equal(t, []string{"transit", "services"}, got.ExtraExternalSubnets)
	require.Equal(t, []*fabricv1.StaticRoute{dst(defaultRouteV4, "192.168.77.1")}, got.StaticRoutes)
	require.Equal(t, []string{"203.0.113.21"}, address.Status.Addresses)
	in.current = got
	require.Equal(t, got, planRouter(in))
	in.parts = []netapi.RouterParts{{
		Peerings:     []fabricv1.VpcPeering{{RemoteVpc: "b", LocalConnectIP: "100.96.0.1/30"}},
		StaticRoutes: []fabricv1.StaticRoute{*dst(defaultRouteV4, "100.96.0.2")},
	}}
	peer := planRouter(in)
	require.Equal(t, got.DynamicRouting, peer.DynamicRouting)
	require.Equal(t, []*fabricv1.StaticRoute{dst(defaultRouteV4, "100.96.0.2")}, peer.StaticRoutes)
}

func TestHandoffRejectsIngressRouter(t *testing.T) {
	t.Setenv("FABRIC_HANDOFF_EDGE_ROUTER", "public-edge")
	h := start(t)
	n := netapitest.Network(h.ns, "n", "10.0.0.0/16")
	n.Annotations = map[string]string{netv1.AnnotationRecordName: "public-edge-ingress"}
	h.api.Create(t, n)
	h.waitReason(t, n, netv1.ConditionAccepted, netv1.ReasonConflict)
	require.Empty(t, n.Status.OVNName)
}

func TestHandoffNetwork(t *testing.T) {
	h := start(t)
	n := netapitest.Network(h.ns, "n", "10.0.0.0/16")
	pool := h.externalNetwork(t, "public", "203.0.113.0/24", "203.0.113.1")
	n.Spec.ExternalNetworkRefs = []netv1.LocalRef{{Name: pool.Name}}
	leg := h.api.Handoff(t, pool.Name)
	h.api.Create(t, &fabricv1.Subnet{
		ObjectMeta: metav1.ObjectMeta{Name: leg},
		Spec:       fabricv1.SubnetSpec{CIDRBlock: "100.65.0.0/16", Gateway: "100.65.0.1", Vlan: "vlan30"},
	}, n)
	vpc := h.record(t, n)
	h.api.Eventually(t, vpc, func() bool { return vpc.Spec.EnableExternal })
	require.Equal(t, []string{leg}, vpc.Spec.ExtraExternalSubnets)
	require.True(t, vpc.Spec.EnableBfd)
	require.True(t, vpc.Spec.DynamicRouting.IsEnabled())
	require.NotZero(t, vpc.Spec.DynamicRouting.VrfID)
	require.Equal(t, leg, vpc.Spec.DynamicRouting.ExternalSubnet)
	require.Len(t, vpc.Spec.StaticRoutes, 1)
	require.Equal(t, "100.65.0.1", vpc.Spec.StaticRoutes[0].NextHopIP)
	h.program(t, vpc, map[string]string{leg: "100.65.1.11/16"})
	h.waitReason(t, n, netv1.ConditionReady, netv1.ReasonReady)
}
