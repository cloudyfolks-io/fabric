package ovn_leader_checker

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// raftStatus is a cluster/status output of a 3-member cluster in which
// 10.0.0.12 was wiped and rejoined as 9c1e, leaving 7d0a behind, and 10.0.0.9
// is a master that was replaced by 10.0.0.13.
const raftStatus = `5b93
Name: OVN_Northbound
Cluster ID: 22ae (22ae1819-7f16-413c-8e6d-77e7cf7c620e)
Server ID: 5b93 (5b93aacf-d80a-4ebb-801c-89c96b4d1015)
Address: ssl:[10.0.0.11]:6643
Status: cluster member
Role: leader
Election timer: 5000
Connections: ->7d0a ->9c1e <-9c1e
Disconnections: 3
Servers:
    5b93 (5b93 at ssl:[10.0.0.11]:6643) (self) next_index=3597 match_index=3841
    7d0a (7d0a at ssl:[10.0.0.12]:6643) next_index=3500 match_index=0 last msg 912345 ms ago
    9c1e (9c1e at ssl:[10.0.0.12]:6643) next_index=3842 match_index=3841 last msg 120 ms ago
    41f2 (41f2 at tcp:10.0.0.9:6643) next_index=3000 match_index=0 last msg 812345 ms ago
    e7b4 (e7b4 at ssl:[10.0.0.13]:6643) next_index=3842 match_index=3841 last msg 80 ms ago
`

func runRaftStaleMembers(t *testing.T, status, configured, liveSIDs string) string {
	t.Helper()
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash is required")
	}
	content, err := os.ReadFile(filepath.Join("..", "..", "dist", "images", "kubectl-ko"))
	require.NoError(t, err)
	script := string(content)
	start := strings.Index(script, "raftStaleMembers(){")
	require.NotEqual(t, -1, start, "raftStaleMembers not found in kubectl-ko")
	end := strings.Index(script[start:], "\n}\n")
	require.NotEqual(t, -1, end)
	function := script[start : start+end+len("\n}")]

	cmd := exec.Command("bash", "-c", function+"\nraftStaleMembers \"$1\" \"$2\"", "raft", configured, liveSIDs)
	cmd.Stdin = strings.NewReader(status)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
	return string(out)
}

func TestKubectlKoRaftStaleMembers(t *testing.T) {
	live := "5b93aacf-d80a-4ebb-801c-89c96b4d1015 9c1e0d1b-0d6a-4f5e-9c9d-2f1f1f1f1f1f e7b45a1c-1111-4c2a-9b7e-000000000000"

	t.Run("reports a replaced member and a member outside the master list", func(t *testing.T) {
		out := runRaftStaleMembers(t, raftStatus, "10.0.0.11,10.0.0.12,10.0.0.13", live)
		require.Equal(t, "7d0a ssl:[10.0.0.12]:6643 replaced\n41f2 tcp:10.0.0.9:6643 not-configured\n", out)
	})

	t.Run("a configured member that is only down is not stale", func(t *testing.T) {
		status := strings.Replace(raftStatus, "    7d0a (7d0a at ssl:[10.0.0.12]:6643) next_index=3500 match_index=0 last msg 912345 ms ago\n", "", 1)
		status = strings.Replace(status, "    41f2 (41f2 at tcp:10.0.0.9:6643) next_index=3000 match_index=0 last msg 812345 ms ago\n", "", 1)
		// e7b4 runs on a powered-off node: no live SID, but nothing else shares its address.
		out := runRaftStaleMembers(t, status, "10.0.0.11 10.0.0.12 10.0.0.13", "5b93aacf-d80a-4ebb-801c-89c96b4d1015")
		require.Empty(t, out)
	})

	t.Run("the live cluster on a single member", func(t *testing.T) {
		status := clusterStatus(5000)
		require.Empty(t, runRaftStaleMembers(t, status, "10.0.0.11", "5b93aacf-d80a-4ebb-801c-89c96b4d1015"))
		require.Equal(t, "5b93 ssl:[10.0.0.11]:6643 not-configured\n", runRaftStaleMembers(t, status, "10.0.0.21", ""))
	})

	t.Run("IPv6 addresses", func(t *testing.T) {
		status := "Servers:\n    5b93 (5b93 at ssl:[fd00::11]:6643) (self)\n    7d0a (7d0a at ssl:[fd00::12]:6643) last msg 1 ms ago\n"
		require.Equal(t, "7d0a ssl:[fd00::12]:6643 not-configured\n", runRaftStaleMembers(t, status, "fd00::11", ""))
	})
}
