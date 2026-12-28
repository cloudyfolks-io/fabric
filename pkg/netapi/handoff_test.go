package netapi_test

import (
	"net/netip"
	"testing"

	"github.com/stretchr/testify/require"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/feature/portforward"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/netapitest"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/program"
	"github.com/cloudyfolks-io/fabric/pkg/ovs"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
)

func TestHandoffPublicCarrier(t *testing.T) {
	nb := netapitest.NewNB(t)
	t.Setenv("FABRIC_HANDOFF_PROVIDER", "pn")
	t.Setenv("FABRIC_HANDOFF_TRANSIT_VLAN", "30")
	t.Setenv("FABRIC_HANDOFF_TRANSIT_SWITCH", "transit")
	t.Setenv("FABRIC_HANDOFF_NEXT_HOP", "100.65.0.1")
	pool := netapitest.ExternalNetwork("public", "pn", "192.0.2.0/24", "192.0.2.1")
	carrier := netapitest.ExternalNetwork("carrier", "pn", "100.65.0.0/16", "100.65.0.1")
	carrier.Spec.Purpose, carrier.Spec.VlanID, carrier.Status.OVNName = netv1.PurposeTransit, 30, "transit"
	pool.Spec.Announce, pool.Spec.BGPTransitRef = netv1.AnnounceBGP, &netv1.LocalRef{Name: carrier.Name}
	resolve := func() error { _, err := netapi.PublicHandoff(nb, "r", pool, carrier); return err }
	require.Error(t, resolve())
	require.NoError(t, nb.CreateLogicalRouter("r"))
	require.NoError(t, nb.CreateLogicalRouterPort("r", "r-transit", "00:00:5e:00:53:01", []string{"100.65.1.11/16"}))
	require.Error(t, resolve(), "an LRP alone is not a dynamic gateway")
	netapitest.DynamicRouter(t, nb, "r")
	leg, err := netapi.PublicHandoff(nb, "r", pool, carrier)
	require.NoError(t, err)
	require.Equal(t, "transit", leg)
	carrier.Spec.VlanID = 31
	require.Error(t, resolve())
	carrier.Spec.VlanID = 30
	t.Setenv("FABRIC_HANDOFF_NEXT_HOP", "100.65.0.2")
	require.Error(t, resolve())
	t.Setenv("FABRIC_HANDOFF_NEXT_HOP", "100.65.0.1")
	pool.Spec.BGPTransitRef = nil
	require.Error(t, resolve())
	t.Setenv("FABRIC_HANDOFF_TRANSIT_SWITCH", "")
	leg, err = netapi.PublicHandoff(nb, "r", pool, carrier)
	require.NoError(t, err)
	require.Empty(t, leg)
}

func TestHandoffManagedPortForwardSharesGateway(t *testing.T) {
	t.Setenv("FABRIC_HANDOFF_TRANSIT_SWITCH", "transit")
	const address = "192.0.2.10"
	nb := netapitest.NewNB(t)
	require.NoError(t, nb.CreateLogicalRouter("r"))
	require.NoError(t, nb.CreateLogicalRouterPort("r", "r-transit", "00:00:5e:00:53:01", []string{"100.65.1.11/16"}))
	lrp, err := nb.GetLogicalRouterPort("r-transit", false)
	require.NoError(t, err)
	eip := netapi.Owner{Kind: "ElasticIP", Namespace: "ns", Name: "eip", UID: "eip-id"}
	gw := netapi.Owner{Kind: "InternetGateway", Namespace: "ns", Name: "egress", UID: "gw-id"}
	rules := []portforward.Rule{{Port: 2222, TargetPort: 22, Backend: netip.MustParseAddr("10.0.1.5")}}
	require.NoError(t, portforward.SyncRouted(nb, eip, "r", netip.MustParseAddr(address), rules, nil))
	require.NoError(t, netapi.CheckHandoffSNAT(t.Context(), nb, "r", address))
	writer := program.New(nb, netapi.DefaultConfig, program.WithGatewayPort(func(string, string) (string, error) { return lrp.UUID, nil }))
	require.NoError(t, writer.Apply(t.Context(), gw, []netapi.NAT{{Router: "r", ExternalNetwork: "transit", Type: "snat", ExternalIP: address, LogicalIP: "10.0.0.0/16"}}, nil))
	require.NoError(t, netapi.CheckHandoffListener(t.Context(), nb, "r", "transit", address, eip))
	nats, err := nb.ListNats("r", "", "", nil)
	require.NoError(t, err)
	require.Len(t, nats, 1)
	nats[0].ExternalIDs = eip.ExternalIDs(netapi.WriterProgram)
	require.NoError(t, nb.UpdateNat(nats[0], &nats[0].ExternalIDs))
	require.Error(t, netapi.CheckHandoffListener(t.Context(), nb, "r", "transit", address, eip))
}

func TestHandoffRejectsSharedLegacyListener(t *testing.T) {
	const address = "192.0.2.10"
	const vip = address + ":443"
	for _, owner := range []string{"Service", "switch", "group"} {
		t.Run(owner, func(t *testing.T) {
			nb := netapitest.NewNB(t)
			require.NoError(t, nb.CreateLogicalRouter("r"))
			require.NoError(t, nb.CreateLoadBalancer("legacy", "tcp"))
			require.NoError(t, nb.LoadBalancerAddVip("legacy", vip, "10.1.0.5:443"))
			require.NoError(t, nb.LogicalRouterUpdateLoadBalancers("r", "insert", "legacy"))
			lb, err := nb.GetLoadBalancer("legacy", false)
			require.NoError(t, err)
			check := func() error { return netapi.CheckHandoffSNAT(t.Context(), nb, "r", address) }
			require.NoError(t, check())
			switch owner {
			case "Service":
				lb.ExternalIDs = map[string]string{ovs.LoadBalancerVipOwnerKeyPrefix + vip + "/ns/svc": "uid||10.1.0.5:443"}
				ops, err := nb.Where(lb).Update(lb, &lb.ExternalIDs)
				require.NoError(t, err)
				require.NoError(t, nb.Transact("service-owner", ops))
			case "switch":
				require.NoError(t, nb.CreateBareLogicalSwitch("shared"))
				require.NoError(t, nb.LogicalSwitchUpdateLoadBalancers("shared", "insert", "legacy"))
			case "group":
				ops, err := nb.Create(&ovnnb.LoadBalancerGroup{Name: "shared", LoadBalancer: []string{lb.UUID}})
				require.NoError(t, err)
				require.NoError(t, nb.Transact("group-owner", ops))
			}
			require.ErrorContains(t, check(), owner)
			require.ErrorContains(t, netapi.CheckHandoffListener(t.Context(), nb, "r", "transit", address,
				netapi.Owner{Kind: "ElasticIP", Name: "frontend", UID: "eip-id"}), owner)
		})
	}
}
