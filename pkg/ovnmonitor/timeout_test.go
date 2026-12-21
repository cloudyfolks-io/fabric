package ovnmonitor

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnsb"
)

func stubMonitorCommands(t *testing.T) {
	t.Helper()
	// A stalled command emits a plausible reply, then replaces itself so
	// cancellation cannot leave a child holding the output pipe open.
	const script = `#!/bin/sh
set -eu
case "$*" in
    "-t /var/run/ovn/ovnnb_db.ctl ovsdb-server/get-db-storage-status OVN_Northbound"|\
    "-t /var/run/ovn/ovnsb_db.ctl ovsdb-server/get-db-storage-status OVN_Southbound")
        if [ "$4" = "$HANG_DB" ]; then
            echo "status: ok"
            exec /bin/sleep 3
        elif [ -n "$HANG_DB" ]; then
            echo "status: ovsdb error: I/O failure"
        else
            echo "status: ok"
        fi ;;
    "-t /var/run/ovn/ovnnb_db.ctl cluster/status OVN_Northbound") printf '%s' "$CLUSTER_REPLY" ;;
    "db-is-clustered nb.db") exit 0 ;;
    "db-is-clustered standalone.db") exit 2 ;;
    "db-is-clustered unreadable.db") exit 1 ;;
    *) exit 99 ;;
esac
`
	bin := t.TempDir()
	for _, name := range []string{"ovn-appctl", "ovsdb-tool"} {
		require.NoError(t, os.WriteFile(filepath.Join(bin, name), []byte(script), 0o700)) // #nosec G306
	}
	t.Setenv("PATH", bin)
	t.Setenv("HANG_DB", "")
	t.Setenv("CLUSTER_REPLY", clusterReply)
}

func TestDBStatusTimeout(t *testing.T) {
	stubMonitorCommands(t)
	const nb, sb = ovnnb.DatabaseName, ovnsb.DatabaseName
	for _, tc := range []struct{ stalled, peer string }{{sb, nb}, {nb, sb}} {
		t.Run(tc.stalled, func(t *testing.T) {
			e, r := refreshFixture(t)
			e.timeout = 1
			e.exportOvnDBStatusGauge(e.getDBStatus)
			healthy := scrapeGauges(t, r)["kube_ovn_db_status"]
			require.Equal(t, float64(1), healthy[nb].value)
			require.Equal(t, float64(1), healthy[sb].value)

			t.Setenv("HANG_DB", tc.stalled)
			var stalledErr error
			e.exportOvnDBStatusGauge(func(db string) (bool, error) {
				ok, err := e.getDBStatus(db)
				if db == tc.stalled {
					stalledErr = err
				}
				return ok, err
			})
			require.ErrorIs(t, stalledErr, context.DeadlineExceeded)
			got := scrapeGauges(t, r)["kube_ovn_db_status"]
			require.NotContains(t, got, tc.stalled)
			require.Contains(t, got, tc.peer)
			require.Zero(t, got[tc.peer].value)

			t.Setenv("HANG_DB", "")
			e.exportOvnDBStatusGauge(e.getDBStatus)
			require.Equal(t, healthy, scrapeGauges(t, r)["kube_ovn_db_status"])
		})
	}
}

func TestClusterMonitorCommands(t *testing.T) {
	stubMonitorCommands(t)
	e, _ := refreshFixture(t)
	enabled, err := e.getClusterEnableState("nb.db")
	require.NoError(t, err)
	require.True(t, enabled)
	info, err := e.getClusterInfo(ovnnb.DatabaseName)
	require.NoError(t, err)
	require.Equal(t, "leader", info.role)
	require.Equal(t, float64(7), info.term)

	enabled, err = e.getClusterEnableState("standalone.db")
	require.NoError(t, err)
	require.False(t, enabled)
	_, err = e.getClusterEnableState("unreadable.db")
	require.Error(t, err)
}
