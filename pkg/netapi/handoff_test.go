package netapi_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/netapitest"
)

func TestHandoffPublicCarrier(t *testing.T) {
	nb := netapitest.NewNB(t)
	t.Setenv("FABRIC_HANDOFF_ROUTERS", "r")
	t.Setenv("FABRIC_HANDOFF_PREVIOUS_SWITCH", "prior")
	t.Setenv("FABRIC_HANDOFF_TRANSIT_SWITCH", "transit")
	t.Setenv("FABRIC_HANDOFF_NEXT_HOP", "100.70.0.1")
	pool := netapitest.ExternalNetwork("public", "pn", "192.0.2.0/24", "192.0.2.1")
	previous := netapitest.ExternalNetwork("old", "pn", "100.65.0.0/16", "100.65.0.1")
	previous.Spec.Purpose, previous.Status.OVNName = netv1.PurposeTransit, "prior"
	pool.Spec.Announce, pool.Spec.BGPTransitRef = netv1.AnnounceBGP, &netv1.LocalRef{Name: previous.Name}
	leg, err := netapi.PublicHandoff(nb, "another", pool, previous)
	require.NoError(t, err)
	require.Empty(t, leg)
	resolve := func() error {
		_, err := netapi.PublicHandoff(nb, "r", pool, previous)
		return err
	}
	require.Error(t, resolve())
	require.NoError(t, nb.CreateLogicalRouter("r"))
	require.NoError(t, nb.CreateLogicalRouterPort("r", "r-transit", "00:00:5e:00:53:01", []string{"100.70.1.11/16"}))
	leg, err = netapi.PublicHandoff(nb, "r", pool, previous)
	require.NoError(t, err)
	require.Equal(t, "transit", leg)
	t.Setenv("FABRIC_HANDOFF_NEXT_HOP", "100.71.0.1")
	require.Error(t, resolve())
	t.Setenv("FABRIC_HANDOFF_NEXT_HOP", "100.70.0.1")
	previous.Status.OVNName = "unrelated"
	require.Error(t, resolve())
	previous.Status.OVNName = "prior"
	pool.Spec.BGPTransitRef = nil
	require.Error(t, resolve())
}
