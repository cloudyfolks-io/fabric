package frr

import (
	"os"
	"path/filepath"
	"strings"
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

const handoffPeers = `{
  "bgp":{"ipv4Unicast":{"peers":{
    "100.65.0.21":{"state":"Established"},
    "100.65.0.22":{"state":"Established"},
    "100.65.0.23":{"state":"Idle"},
    "192.0.2.1":{"state":"Established"}
  }}},
  "bfd":[
    {"local":"100.65.0.12","peer":"100.65.0.21","status":"up","vrf":"default","multihop":false},
    {"local":"100.65.0.12","peer":"100.65.0.22","status":"up","vrf":"default","multihop":false},
    {"local":"100.65.0.12","peer":"100.65.0.23","status":"up","vrf":"default","multihop":false},
    {"local":"100.65.0.12","peer":"192.0.2.1","status":"up","vrf":"default","multihop":false}
  ]
}`

func TestHandoffSpeakerMajority(t *testing.T) {
	const local = "100.65.0.12"
	receivers := []string{"100.65.0.21", "100.65.0.22", "100.65.0.23"}
	neighbors := []string{"192.0.2.1", "100.65.0.21", "100.65.0.22", "100.65.0.23"}
	data := []byte(handoffPeers)
	require.True(t, handoffHealthy(data, local, receivers, neighbors))
	require.False(t, handoffHealthy(data, local, append(receivers, "100.65.0.24"), neighbors), "half is insufficient")
	require.False(t, handoffHealthy(data, local, receivers, neighbors[2:]), "a receiver removed from BgpConf must not count")
	require.False(t, handoffHealthy(data, local, []string{receivers[0], receivers[0], receivers[2]}, neighbors))
	require.False(t, handoffHealthy(data, "100.65.0.11", receivers, neighbors))
	require.False(t, handoffHealthy([]byte("bad"), local, receivers, neighbors))
	for _, test := range []struct{ name, old, replacement string }{
		{"local collector and unrelated peer only", "Established", "Idle"},
		{"BFD down", `"status":"up"`, `"status":"down"`},
		{"duplicate BFD session", `"peer":"100.65.0.21"`, `"peer":"100.65.0.22"`},
		{"other VRF", `"vrf":"default"`, `"vrf":"other"`},
		{"multihop", `"multihop":false`, `"multihop":true`},
	} {
		t.Run(test.name, func(t *testing.T) {
			sample := strings.Replace(handoffPeers, test.old, test.replacement, 1)
			require.False(t, handoffHealthy([]byte(sample), local, receivers, neighbors))
		})
	}
}

func TestHandoffSpeakerIsolation(t *testing.T) {
	dir := t.TempDir()
	c := &Controller{
		config:    &Configuration{NodeName: "gw2", FrrDir: dir},
		neighbors: []string{"10.0.0.254", "100.65.0.21", "100.65.0.22", "100.65.0.23"},
		isolation: &isolationTracker{},
	}
	// A conventional session is established throughout. Only the selected
	// handoff gateways require majority connectivity to the collectors.
	require.NoError(t, os.WriteFile(filepath.Join(dir, bgpSummaryFileName), []byte(bgpSummarySample), 0o600))
	t.Setenv("FABRIC_HANDOFF_GATEWAYS", "")
	t.Setenv("FABRIC_HANDOFF_SPEAKERS", "100.65.0.11,100.65.0.12,100.65.0.13")
	t.Setenv("FABRIC_HANDOFF_RECEIVERS", "100.65.0.21,100.65.0.22,100.65.0.23")
	now := time.Now()
	require.False(t, c.observeIsolation(now))
	require.False(t, c.observeIsolation(now.Add(isolationDetect)))
	t.Setenv("FABRIC_HANDOFF_GATEWAYS", "gw1,gw2,gw3")
	c.config.NodeName = "gw20"
	require.False(t, c.observeIsolation(now))
	require.False(t, c.observeIsolation(now.Add(isolationDetect)))
	c.config.NodeName = "gw2"
	require.False(t, c.observeIsolation(now))
	require.True(t, c.observeIsolation(now.Add(isolationDetect)), "missing snapshot must isolate a selected speaker")
	path := filepath.Join(dir, handoffPeersFile)
	require.NoError(t, os.WriteFile(path, []byte(handoffPeers), 0o600))
	now = now.Add(10 * time.Second)
	require.True(t, c.observeIsolation(now))
	require.False(t, c.observeIsolation(now.Add(isolationRecover)), "healthy majority must recover after the hold")
	stale := time.Now().Add(-handoffSnapshotAge - time.Second)
	require.NoError(t, os.Chtimes(path, stale, stale))
	now = now.Add(20 * time.Second)
	require.False(t, c.observeIsolation(now))
	require.True(t, c.observeIsolation(now.Add(isolationDetect)), "stale snapshot must not keep the speaker eligible")
	require.NoError(t, os.WriteFile(path, []byte(handoffPeers), 0o600))
	c.neighbors = nil
	require.True(t, c.observeIsolation(now.Add(time.Minute)), "a selected speaker with no rendered peers is isolated")
}
