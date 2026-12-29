package framework

import (
	"os/exec"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
)

func TestNetReady(t *testing.T) {
	status := func(ready metav1.ConditionStatus, generation int64) netv1.Status {
		return netv1.Status{Conditions: []metav1.Condition{
			{Type: netv1.ConditionReady, Status: ready, ObservedGeneration: generation},
		}}
	}
	require.True(t, netReady(2, status(metav1.ConditionTrue, 2)))
	require.False(t, netReady(2, status(metav1.ConditionTrue, 1)), "Ready of an older spec")
	require.False(t, netReady(2, status(metav1.ConditionFalse, 2)))
	require.False(t, netReady(1, netv1.Status{}))
}

func TestCheckExitCode(t *testing.T) {
	run := func(command string) string {
		out, err := exec.Command("sh", "-c", ReportExitCode(command)).Output()
		require.NoError(t, err)
		return string(out)
	}
	require.NoError(t, CheckExitCode(run("sh -c 'exit 28'"), 28))
	require.NoError(t, CheckExitCode(run("sh -c 'printf body; exit 7'"), 28, 7))
	require.Error(t, CheckExitCode(run("printf server"), 28), "an answer")
	require.Error(t, CheckExitCode(run("no-such-command"), 28), "the command is missing")
	require.Error(t, CheckExitCode("", 28), "no output")
	require.Error(t, CheckExitCode("exit code 28\nmore", 28), "the code is not last")
}

func TestCheckUnanswered(t *testing.T) {
	failed := "curl: (7) Failed to connect to 100.72.0.2 port 8080 after 13 ms: "
	for out, ok := range map[string]bool{
		"curl: (28) Connection timed out after 3000 milliseconds\n\nexit code 28\n": true,
		failed + "Host is unreachable\n\nexit code 7\n":                             true,
		failed + "No route to host\n\nexit code 7\n":                                true,
		failed + "Connection refused\n\nexit code 7\n":                              false,
		failed + "Network unreachable\n\nexit code 7\n":                             false,
		"workload\nexit code 0\n":                                                   false,
		"Host is unreachable\nexit code 0\n":                                        false,
	} {
		require.Equal(t, ok, CheckUnanswered(out) == nil, out)
	}
}
