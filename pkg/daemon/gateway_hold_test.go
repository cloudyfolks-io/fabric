package daemon

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/cloudyfolks-io/fabric/pkg/util"
)

// TestGatewayHoldLiftsAfterTheHold is the daemon half of the regression test
// of the S1-B failback loss: the hold that the controller put on a node that
// was not Ready stays until the node has been ready for the whole hold time,
// starts over when the node stops being ready, and a hold with another value
// is never lifted by the daemon.
func TestGatewayHoldLiftsAfterTheHold(t *testing.T) {
	held := map[string]string{util.GatewayHoldLabel: util.GatewayHoldNotReady}
	lift := util.KVPatch{util.GatewayHoldLabel: nil}
	t0 := time.Unix(1000, 0)
	tr := &gatewayHoldTracker{hold: 30 * time.Second}

	require.Nil(t, tr.patch(held, false, t0), "not ready")
	require.Nil(t, tr.patch(held, true, t0), "ready, the hold starts")
	require.Nil(t, tr.patch(held, true, t0.Add(29*time.Second)), "inside the hold")
	require.Nil(t, tr.patch(held, false, t0.Add(30*time.Second)), "not ready again, the hold starts over")
	require.Nil(t, tr.patch(held, true, t0.Add(31*time.Second)))
	require.Nil(t, tr.patch(held, true, t0.Add(60*time.Second)))
	require.Equal(t, lift, tr.patch(held, true, t0.Add(61*time.Second)), "ready for the hold time")

	other := &gatewayHoldTracker{hold: time.Second}
	upgrade := map[string]string{util.GatewayHoldLabel: "upgrade"}
	require.Nil(t, other.patch(upgrade, true, t0))
	require.Nil(t, other.patch(upgrade, true, t0.Add(time.Hour)), "a hold of someone else")
	require.Nil(t, other.patch(map[string]string{}, true, t0.Add(2*time.Hour)), "no hold")
}
