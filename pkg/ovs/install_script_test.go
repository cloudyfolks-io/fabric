package ovs

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// The CRDs of this release do not install below Kubernetes 1.31: install.sh says so
// before it writes anything.
func TestInstallScriptRefusesAnOldKubernetes(t *testing.T) {
	script, err := filepath.Abs("../../dist/images/install.sh")
	require.NoError(t, err)
	for version, refused := range map[string]bool{"v1.29.14": true, "v1.30.8+k0s.0": true, "": true, "v1.31.0": false, "v1.36.1": false, "v2.0.0": false} {
		dir := t.TempDir()
		// a kubectl that writes down every call, and fails all but the version
		fake := `#!/bin/bash
echo "$*" >> "` + dir + `/calls"
[ "$1" = version ] || exit 1
printf 'clientVersion:\n  gitVersion: v1.36.0\nserverVersion:\n  gitVersion: %s\n' '` + version + `'
`
		require.NoError(t, os.WriteFile(filepath.Join(dir, "kubectl"), []byte(fake), 0o700)) //nolint:gosec
		cmd := exec.Command("bash", script)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"))
		out, err := cmd.CombinedOutput()
		require.Error(t, err, "the fake cluster refuses the rest")

		calls, readErr := os.ReadFile(filepath.Join(dir, "calls"))
		require.NoError(t, readErr)
		if refused {
			require.Contains(t, string(out), "Fabric needs Kubernetes 1.31 or newer", "server %q", version)
			require.Equal(t, "version -o yaml\n", string(calls), "server %q: nothing else runs", version)
		} else {
			require.NotContains(t, string(out), "Fabric needs Kubernetes", "server %q", version)
		}
		files, readErr := os.ReadDir(dir)
		require.NoError(t, readErr)
		if refused {
			require.Len(t, files, 2, "server %q: no manifest is written", version)
		}
	}
}
