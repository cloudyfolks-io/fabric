package main

import (
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/cloudyfolks-io/fabric/pkg/netconvert"
)

func TestPlanUsesTheDestinationNetworkConfig(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "network.yaml")
	out := filepath.Join(root, "plan")
	args := []string{"plan", "-dump", "../../pkg/netconvert/testdata/dump", "-config", path, "-out", out}
	for _, data := range []string{"", "null", "peering-range: broken", "data:\n  peering-range: 203.0.113.0/24"} {
		require.NoError(t, os.WriteFile(path, []byte(data), 0o600))
		require.Error(t, run(t.Context(), args, io.Discard))
		require.NoDirExists(t, out)
	}
	require.NoError(t, os.WriteFile(path, []byte(`{"peering-range":"203.0.113.128/25"}`), 0o600))
	require.ErrorContains(t, run(t.Context(), args, io.Discard), "blocked findings")
	report, err := os.ReadFile(filepath.Join(out, netconvert.ReportFile))
	require.NoError(t, err)
	require.Contains(t, string(report), "overlaps the reserved range 203.0.113.128/25")
}
