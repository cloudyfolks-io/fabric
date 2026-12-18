package ovn_leader_checker

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// runHealthcheck runs dist/images/ovn-healthcheck.sh with stub ovn-ctl and
// ovn-appctl commands that report the given raft status and role for both
// databases, and returns its exit code and output.
func runHealthcheck(t *testing.T, stateDir, status, role string, args ...string) (int, string) {
	t.Helper()
	bin := t.TempDir()
	ovnCtl := filepath.Join(bin, "ovn-ctl")
	require.NoError(t, os.WriteFile(ovnCtl, []byte("#!/bin/sh\necho running\n"), 0o755))
	appctl := "#!/bin/sh\nprintf 'Role: %s\\nStatus: %s\\n' \"$HC_ROLE\" \"$HC_STATUS\"\n"
	require.NoError(t, os.WriteFile(filepath.Join(bin, "ovn-appctl"), []byte(appctl), 0o755))

	cmd := exec.Command("bash", append([]string{"../../dist/images/ovn-healthcheck.sh"}, args...)...)
	cmd.Env = append(os.Environ(),
		"PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
		"OVN_CTL="+ovnCtl,
		"NODE_IPS=10.0.0.1,10.0.0.2,10.0.0.3",
		"OVN_HEALTHCHECK_STATE_DIR="+stateDir,
		"OVN_CANDIDATE_GRACE=600",
		"HC_STATUS="+status,
		"HC_ROLE="+role,
	)
	out, err := cmd.CombinedOutput()
	if exitErr, ok := err.(*exec.ExitError); ok {
		return exitErr.ExitCode(), string(out)
	}
	require.NoError(t, err, string(out))
	return 0, string(out)
}

func TestHealthcheckLivenessToleratesADisconnectedCandidateForAWhile(t *testing.T) {
	const status, role = "disconnected from the cluster (election timeout)", "candidate"

	// While the whole fabric is down every member is a disconnected
	// candidate: a restart cannot help, so liveness passes within the grace.
	state := t.TempDir()
	code, out := runHealthcheck(t, state, status, role, "liveness")
	require.Equal(t, 0, code, out)

	// Readiness still fails at once.
	code, out = runHealthcheck(t, state, status, role)
	require.Equal(t, 1, code, out)

	// After the grace period liveness fails, so a member stuck as a candidate
	// is still restarted.
	old := strconv.FormatInt(time.Now().Add(-11*time.Minute).Unix(), 10)
	for _, db := range []string{"nb", "sb"} {
		require.NoError(t, os.WriteFile(filepath.Join(state, "healthcheck-candidate-since-"+db), []byte(old), 0o644))
	}
	code, out = runHealthcheck(t, state, status, role, "liveness")
	require.Equal(t, 1, code, out)

	// A member that joined the cluster again forgets the candidacy.
	code, out = runHealthcheck(t, state, "cluster member", "follower", "liveness")
	require.Equal(t, 0, code, out)
	require.NoFileExists(t, filepath.Join(state, "healthcheck-candidate-since-nb"))
	code, out = runHealthcheck(t, state, status, role, "liveness")
	require.Equal(t, 0, code, out)
}
