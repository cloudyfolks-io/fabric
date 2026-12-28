package netapitest

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
)

// Handoff keeps the existing address pool, points its BGPTransitRef at the
// previous carrier and selects the router to move to a separate transit.
// The previous ExternalNetwork deliberately has a different OVN record name.
func (a *API) Handoff(t *testing.T, router, pool string) {
	t.Helper()
	previous := ExternalNetwork("prior-"+pool, "pn", "100.65.0.0/16", "100.65.0.1")
	previous.Spec.Purpose = netv1.PurposeTransit
	a.Create(t, previous)
	previous.Status.OVNName = "old-" + pool
	require.NoError(t, a.Client.Status().Update(context.Background(), previous))
	t.Setenv("FABRIC_HANDOFF_ROUTERS", router)
	t.Setenv("FABRIC_HANDOFF_PREVIOUS_SWITCH", previous.Status.OVNName)
	t.Setenv("FABRIC_HANDOFF_TRANSIT_SWITCH", "isolated")
	t.Setenv("FABRIC_HANDOFF_NEXT_HOP", "100.70.0.1")
	public := &netv1.ExternalNetwork{}
	require.NoError(t, a.Client.Get(context.Background(), client.ObjectKey{Name: pool}, public))
	public.Spec.Announce, public.Spec.BGPTransitRef = netv1.AnnounceBGP, &netv1.LocalRef{Name: previous.Name}
	require.NoError(t, a.Client.Update(context.Background(), public))
}
