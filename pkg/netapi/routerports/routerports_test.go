package routerports_test

import (
	"errors"
	"net/netip"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/netapitest"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/routerports"
	"github.com/cloudyfolks-io/fabric/pkg/ovs"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

type engine struct {
	nb       *ovs.OVNNbClient
	claimed  map[string]string
	recorded bool
	locked   int
}

func (e *engine) Lock(string) func() {
	e.locked++
	return func() { e.locked-- }
}

func (e *engine) Allocate(port, subnet string) (string, string, error) {
	if e.locked != 1 {
		return "", "", errors.New("the router is not locked")
	}
	e.claimed[port] = subnet
	return "192.0.2.10/24", "00:00:00:00:00:10", nil
}

func (e *engine) Release(port, _ string) { delete(e.claimed, port) }

func (e *engine) SetGateways(_, port, _ string) error {
	return e.nb.UpdateGatewayChassises(port, []string{"chassis-a"})
}

func (e *engine) Recorded(string, string) (bool, error) { return e.recorded, nil }

var owner = netapi.Owner{Kind: "EgressGateway", Name: "out", UID: "uid-1"}

func newPorts(t *testing.T) (netapi.RouterPorts, *ovs.OVNNbClient, *engine) {
	t.Helper()
	nb := netapitest.NewNB(t)
	require.NoError(t, nb.CreateBareLogicalSwitch("public"))
	e := &engine{nb: nb, claimed: map[string]string{}}
	return routerports.New(nb, e), nb, e
}

func TestEnsureRouter(t *testing.T) {
	ports, nb, _ := newPorts(t)

	require.NoError(t, ports.EnsureRouter("egw.out", owner))
	require.NoError(t, ports.EnsureRouter("egw.out", owner))

	lr, err := nb.GetLogicalRouter("egw.out", false)
	require.NoError(t, err)
	require.Equal(t, owner.Value(netapi.WriterRouterPorts), lr.ExternalIDs[netapi.OwnerKey])
	require.Equal(t, util.VendorTag, lr.ExternalIDs["vendor"])

	var refusal *netapi.Refusal
	require.ErrorAs(t, ports.EnsureRouter("egw.out", netapi.Owner{Kind: "EgressGateway", Name: "other", UID: "uid-2"}), &refusal)
}

func TestEnsureRouterLeavesARouterOfTheEngine(t *testing.T) {
	ports, nb, _ := newPorts(t)
	require.NoError(t, nb.CreateLogicalRouter("vpc1"))

	require.NoError(t, ports.EnsureRouter("vpc1", owner))
	require.NoError(t, ports.DeleteRouter("vpc1", owner))

	lr, err := nb.GetLogicalRouter("vpc1", false)
	require.NoError(t, err)
	require.NotContains(t, lr.ExternalIDs, netapi.OwnerKey)
}

func TestAttachExternal(t *testing.T) {
	ports, nb, e := newPorts(t)
	require.NoError(t, nb.CreateLogicalRouter("vpc1"))

	for range 2 {
		port, addresses, err := ports.AttachExternal("vpc1", "public")
		require.NoError(t, err)
		require.Equal(t, "vpc1-public", port)
		require.Equal(t, []netip.Addr{netip.MustParseAddr("192.0.2.10")}, addresses)
	}

	lrp, err := nb.GetLogicalRouterPort("vpc1-public", false)
	require.NoError(t, err)
	require.Equal(t, "public", lrp.ExternalIDs[util.RouterPortKey])
	require.Equal(t, "00:00:00:00:00:10", lrp.MAC)
	chassises, err := nb.ListGatewayChassisByLogicalRouterPort("vpc1-public", false)
	require.NoError(t, err)
	require.Len(t, chassises, 1)
	require.Equal(t, map[string]string{"vpc1-public": "public"}, e.claimed)
	require.Zero(t, e.locked)
}

func TestAttachExternalLeavesThePortOfTheVpcRecordUnmarked(t *testing.T) {
	ports, nb, e := newPorts(t)
	require.NoError(t, nb.CreateLogicalRouter("vpc1"))
	require.NoError(t, nb.CreateLogicalPatchPort("public", "vpc1", "public-vpc1", "vpc1-public", "192.0.2.5/24", "00:00:00:00:00:05"))
	e.recorded = true

	_, addresses, err := ports.AttachExternal("vpc1", "public")
	require.NoError(t, err)
	require.Equal(t, []netip.Addr{netip.MustParseAddr("192.0.2.5")}, addresses)
	require.NoError(t, ports.DetachExternal("vpc1", "public"))

	exists, err := nb.LogicalRouterPortExists("vpc1-public")
	require.NoError(t, err)
	require.True(t, exists)
	require.Empty(t, e.claimed)
}

func TestDetachExternal(t *testing.T) {
	ports, nb, e := newPorts(t)
	require.NoError(t, nb.CreateLogicalRouter("vpc1"))
	_, _, err := ports.AttachExternal("vpc1", "public")
	require.NoError(t, err)

	require.NoError(t, ports.DetachExternal("vpc1", "public"))
	require.NoError(t, ports.DetachExternal("vpc1", "public"))

	exists, err := nb.LogicalRouterPortExists("vpc1-public")
	require.NoError(t, err)
	require.False(t, exists)
	exists, err = nb.LogicalSwitchPortExists("public-vpc1")
	require.NoError(t, err)
	require.False(t, exists)
	require.Empty(t, e.claimed)
}

func TestDeleteRouterDetachesItsPorts(t *testing.T) {
	ports, nb, e := newPorts(t)
	require.NoError(t, ports.EnsureRouter("egw.out", owner))
	_, _, err := ports.AttachExternal("egw.out", "public")
	require.NoError(t, err)

	require.NoError(t, ports.DeleteRouter("egw.out", netapi.Owner{Kind: "EgressGateway", Name: "other", UID: "uid-2"}))
	exists, err := nb.LogicalRouterExists("egw.out")
	require.NoError(t, err)
	require.True(t, exists)

	require.NoError(t, ports.DeleteRouter("egw.out", owner))
	exists, err = nb.LogicalRouterExists("egw.out")
	require.NoError(t, err)
	require.False(t, exists)
	exists, err = nb.LogicalSwitchPortExists("public-egw.out")
	require.NoError(t, err)
	require.False(t, exists)
	require.Empty(t, e.claimed)
}

func TestAnnounce(t *testing.T) {
	ports, nb, _ := newPorts(t)
	require.NoError(t, nb.CreateLogicalRouter("vpc1"))
	address := netip.MustParseAddr("192.0.2.40")
	require.Error(t, ports.Announce("vpc1", "public", address))
	_, _, err := ports.AttachExternal("vpc1", "public")
	require.NoError(t, err)

	require.NoError(t, ports.Announce("vpc1", "public", address))

	lsp, err := nb.GetLogicalSwitchPort("public-vpc1", false)
	require.NoError(t, err)
	require.Equal(t, "router", lsp.Options["nat-addresses"])
}

// stopped is a database on which every write after the first of a row is lost.
type stopped struct{ ovs.NbClient }

func (stopped) UpdateLogicalRouter(*ovnnb.LogicalRouter, ...any) error { return errStopped }

func (stopped) UpdateLogicalRouterPort(*ovnnb.LogicalRouterPort, ...any) error { return errStopped }

var errStopped = errors.New("stopped")

func TestARouterAndItsPortHaveTheirMarksFromTheStart(t *testing.T) {
	_, nb, e := newPorts(t)
	ports := routerports.New(stopped{nb}, e)

	require.NoError(t, ports.EnsureRouter("egw.out", owner))
	_, _, err := ports.AttachExternal("egw.out", "public")
	require.NoError(t, err)

	lr, err := nb.GetLogicalRouter("egw.out", false)
	require.NoError(t, err)
	require.Equal(t, owner.Value(netapi.WriterRouterPorts), lr.ExternalIDs[netapi.OwnerKey])
	lrp, err := nb.GetLogicalRouterPort("egw.out-public", false)
	require.NoError(t, err)
	require.Equal(t, "public", lrp.ExternalIDs[util.RouterPortKey])
}

func TestAttachExternalMakesThePortOfTheVpcRecordWithoutAMark(t *testing.T) {
	ports, nb, e := newPorts(t)
	require.NoError(t, nb.CreateLogicalRouter("vpc1"))
	e.recorded = true

	_, _, err := ports.AttachExternal("vpc1", "public")
	require.NoError(t, err)

	lrp, err := nb.GetLogicalRouterPort("vpc1-public", false)
	require.NoError(t, err)
	require.NotContains(t, lrp.ExternalIDs, util.RouterPortKey)
}

func TestHandoffRejectsGenericPorts(t *testing.T) {
	ports, _, e := newPorts(t)
	t.Setenv("FABRIC_HANDOFF_TRANSIT_SWITCH", "isolated")
	t.Setenv("FABRIC_HANDOFF_DC_SWITCH", "outside")
	for _, sw := range []string{"isolated", "outside"} {
		_, _, err := ports.AttachExternal("vpc", sw)
		require.ErrorContains(t, err, "reserved")
	}
	require.Empty(t, e.claimed)
}
