package frr

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestIsolationTracker is the regression test of the S1-B BGP isolation of
// a gateway node: its sessions to both ToRs were down for 200 s while its
// links and tunnels stayed up, it stayed the active gateway and the elastic
// IPs of its VPCs were unreachable for 213 s. The node must report itself
// isolated after isolationDetect without an established session, and take
// gateways again after isolationRecover with one.
func TestIsolationTracker(t *testing.T) {
	neighbors := []string{"100.65.0.2", "100.65.0.3"}
	up := map[string]BgpPeer{"100.65.0.2": {Established: true}, "100.65.0.3": {}}
	down := map[string]BgpPeer{"100.65.0.2": {}, "100.65.0.3": {}}
	t0 := time.Unix(1000, 0)
	tr := &isolationTracker{}

	require.False(t, tr.observe(neighbors, up, true, t0))
	require.False(t, tr.observe(neighbors, down, true, t0.Add(time.Second)), "the detection starts")
	require.False(t, tr.observe(neighbors, up, true, t0.Add(3*time.Second)), "a session came back: the detection starts over")
	require.False(t, tr.observe(neighbors, down, true, t0.Add(4*time.Second)))
	require.False(t, tr.observe(neighbors, nil, false, t0.Add(8*time.Second)), "no snapshot keeps the state")
	require.True(t, tr.observe(neighbors, down, true, t0.Add(9*time.Second)), "isolated after isolationDetect")
	require.True(t, tr.observe(neighbors, nil, false, t0.Add(10*time.Second)))
	require.True(t, tr.observe(neighbors, up, true, t0.Add(11*time.Second)), "the recovery starts")
	require.True(t, tr.observe(neighbors, up, true, t0.Add(20*time.Second)))
	require.False(t, tr.observe(neighbors, up, true, t0.Add(21*time.Second)), "back after isolationRecover")

	seeded := &isolationTracker{isolated: true}
	require.False(t, seeded.observe(nil, nil, false, t0), "a node without neighbors is never isolated")
}
