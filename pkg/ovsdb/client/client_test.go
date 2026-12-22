package client

import (
	"context"
	"testing"
	"time"

	"github.com/ovn-kubernetes/libovsdb/client"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"
	"github.com/stretchr/testify/require"
)

// silentMonitorClient never gets a reply to its monitor request.
type silentMonitorClient struct{ method string }

func (c *silentMonitorClient) NewMonitor(...client.MonitorOption) *client.Monitor {
	return &client.Monitor{}
}

func (c *silentMonitorClient) Monitor(ctx context.Context, m *client.Monitor) (client.MonitorCookie, error) {
	c.method = m.Method
	select {
	case <-ctx.Done():
		return client.MonitorCookie{}, ctx.Err()
	case <-time.After(5 * time.Second):
		return client.MonitorCookie{}, nil
	}
}

func TestInitialMonitorIsBounded(t *testing.T) {
	c := &silentMonitorClient{}
	require.ErrorIs(t, initialMonitor(c, nil, 10*time.Millisecond), context.DeadlineExceeded)
	require.Equal(t, ovsdb.ConditionalMonitorRPC, c.method)
}
