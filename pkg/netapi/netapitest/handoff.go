package netapitest

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/ovs"
)

// Handoff configures an existing BGP carrier whose record name differs
// from the API reference, as can happen after adoption.
func (a *API) Handoff(t *testing.T, pool string) string {
	t.Helper()
	carrier := ExternalNetwork("carrier-"+pool, "pn", "100.65.0.0/16", "100.65.0.1")
	carrier.Spec.Purpose, carrier.Spec.VlanID = netv1.PurposeTransit, 30
	a.Create(t, carrier)
	carrier.Status.OVNName = "transit-" + pool
	require.NoError(t, a.Client.Status().Update(context.Background(), carrier))
	t.Setenv("FABRIC_HANDOFF_PROVIDER", "pn")
	t.Setenv("FABRIC_HANDOFF_TRANSIT_VLAN", "30")
	t.Setenv("FABRIC_HANDOFF_TRANSIT_SWITCH", carrier.Status.OVNName)
	t.Setenv("FABRIC_HANDOFF_NEXT_HOP", "100.65.0.1")
	public := &netv1.ExternalNetwork{}
	require.NoError(t, a.Client.Get(context.Background(), client.ObjectKey{Name: pool}, public))
	public.Spec.Announce, public.Spec.BGPTransitRef = netv1.AnnounceBGP, &netv1.LocalRef{Name: carrier.Name}
	require.NoError(t, a.Client.Update(context.Background(), public))
	return carrier.Status.OVNName
}

// DynamicRouter mirrors the OVN router options of a Fabric-managed VPC.
func DynamicRouter(t *testing.T, nb *ovs.OVNNbClient, name string) {
	t.Helper()
	lr, err := nb.GetLogicalRouter(name, false)
	require.NoError(t, err)
	lr.Options = map[string]string{"dynamic-routing": "true", "dynamic-routing-vrf-id": "60002", "dynamic-routing-redistribute-local-only": "true"}
	require.NoError(t, nb.UpdateLogicalRouter(lr, &lr.Options))
}
