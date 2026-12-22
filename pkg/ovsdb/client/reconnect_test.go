package client

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/cenkalti/backoff/v4"
	libovsdbclient "github.com/ovn-kubernetes/libovsdb/client"
	"github.com/ovn-kubernetes/libovsdb/database/inmemory"
	"github.com/ovn-kubernetes/libovsdb/model"
	"github.com/ovn-kubernetes/libovsdb/ovsdb/serverdb"
	"github.com/ovn-kubernetes/libovsdb/server"
	"github.com/stretchr/testify/require"
)

// socketPath stays short: macOS limits unix socket paths to 104 bytes.
func socketPath(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "o")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return filepath.Join(dir, "s")
}

func serveTestDB(t *testing.T, socket string) *server.OvsdbServer {
	t.Helper()
	clientModel, err := serverdb.FullDatabaseModel()
	require.NoError(t, err)
	schema := serverdb.Schema()
	dbModel, errs := model.NewDatabaseModel(schema, clientModel)
	require.Empty(t, errs)
	s, err := server.NewOvsdbServer(inmemory.NewDatabase(map[string]model.ClientDBModel{schema.Name: clientModel}, &logger), nil, dbModel)
	require.NoError(t, err)
	go func() { _ = s.Serve("unix", socket) }()
	require.Eventually(t, s.Ready, time.Second, time.Millisecond)
	t.Cleanup(s.Close)
	return s
}

func connectTestClient(t *testing.T, socket string) libovsdbclient.Client {
	t.Helper()
	clientModel, err := serverdb.FullDatabaseModel()
	require.NoError(t, err)
	c, err := libovsdbclient.NewOVSDBClient(clientModel,
		libovsdbclient.WithEndpoint("unix:"+socket),
		libovsdbclient.WithInactivityCheck(time.Minute, time.Second, backoff.NewConstantBackOff(10*time.Millisecond)))
	require.NoError(t, err)
	require.NoError(t, c.Connect(context.Background()))
	t.Cleanup(c.Close)
	return c
}

func TestCloseStopsAReconnect(t *testing.T) {
	socket := socketPath(t)
	s := serveTestDB(t, socket)
	c := connectTestClient(t, socket)

	s.Close()
	c.Disconnect()
	time.Sleep(100 * time.Millisecond) // the client is now retrying
	c.Close()

	serveTestDB(t, socket)
	require.Never(t, c.Connected, 500*time.Millisecond, 10*time.Millisecond)
}
