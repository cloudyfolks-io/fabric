package ovs

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnsb"
)

func TestListServiceMonitors(t *testing.T) {
	dbModel, err := ovnsb.FullDatabaseModel()
	require.NoError(t, err)
	_, sock := newOVSDBServer(t, "sb-service-monitor", dbModel, ovnsb.Schema())
	sb, err := NewOvnSbClient("unix:"+sock, 10, 10, 0, 1)
	require.NoError(t, err)
	t.Cleanup(sb.Close)
	ops, err := sb.Create(&ovnsb.ServiceMonitor{IP: "10.0.0.5", Port: 80, LogicalPort: "one.a"})
	require.NoError(t, err)
	require.NoError(t, sb.Transact("sm-add", ops))

	require.EventuallyWithT(t, func(c *assert.CollectT) {
		monitors, err := sb.ListServiceMonitors()
		assert.NoError(c, err)
		assert.Len(c, monitors, 1)
	}, 5*time.Second, 10*time.Millisecond)
}
