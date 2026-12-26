package netapi_test

import (
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
)

// Who vendors the API module or the chart tells the release by these.
func TestTheAPIAndTheChartCarryTheRelease(t *testing.T) {
	version, err := os.ReadFile("../../VERSION")
	require.NoError(t, err)
	require.Equal(t, strings.TrimSpace(string(version)), netv1.Version)
	chart, err := os.ReadFile("../../charts/fabric/Chart.yaml")
	require.NoError(t, err)
	require.Contains(t, string(chart), "appVersion: "+netv1.Version+"\n")
	require.Contains(t, string(chart), "version: "+strings.TrimPrefix(netv1.Version, "v")+"\n")
}
