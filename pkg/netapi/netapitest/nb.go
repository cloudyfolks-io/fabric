package netapitest

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ovn-kubernetes/libovsdb/database/inmemory"
	"github.com/ovn-kubernetes/libovsdb/model"
	"github.com/ovn-kubernetes/libovsdb/ovsdb/serverdb"
	"github.com/ovn-kubernetes/libovsdb/server"
	"github.com/stretchr/testify/require"

	"github.com/cloudyfolks-io/fabric/pkg/ovs"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
)

// NewNB returns a client of a northbound database in memory, with the real schema and
// the NB_Global row. The server is the one of libovsdb, in this process: no ovn-northd
// runs, so nothing sets status columns such as up.
func NewNB(t testing.TB) *ovs.OVNNbClient {
	t.Helper()
	schema := ovnnb.Schema()
	dbModel, err := ovnnb.FullDatabaseModel()
	require.NoError(t, err)
	serverModel, err := serverdb.FullDatabaseModel()
	require.NoError(t, err)
	serverSchema := serverdb.Schema()

	db := inmemory.NewDatabase(map[string]model.ClientDBModel{schema.Name: dbModel, serverSchema.Name: serverModel}, nil)
	dbMod, errs := model.NewDatabaseModel(schema, dbModel)
	require.Empty(t, errs)
	serverMod, errs := model.NewDatabaseModel(serverSchema, serverModel)
	require.Empty(t, errs)
	srv, err := server.NewOvsdbServer(db, nil, dbMod, serverMod)
	require.NoError(t, err)

	// A unix socket path is short, which t.TempDir is not.
	dir, err := os.MkdirTemp("/tmp", "nb")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "nb.sock")
	go func() {
		if err := srv.Serve("unix", socket); err != nil {
			t.Error(err)
		}
	}()
	t.Cleanup(func() {
		if srv.Ready() {
			srv.Close()
		}
	})
	require.Eventually(t, srv.Ready, 5*time.Second, 10*time.Millisecond)

	nb, err := ovs.NewOvnNbClient("unix:"+socket, 10, 10, 0, 3)
	require.NoError(t, err)
	t.Cleanup(nb.Close)
	require.NoError(t, nb.CreateNbGlobal(&ovnnb.NBGlobal{}))
	return nb
}
