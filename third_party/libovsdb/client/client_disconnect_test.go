package client

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/cenkalti/backoff/v4"

	"github.com/ovn-kubernetes/libovsdb/database/inmemory"
	"github.com/ovn-kubernetes/libovsdb/model"
	"github.com/ovn-kubernetes/libovsdb/ovsdb/serverdb"
	"github.com/ovn-kubernetes/libovsdb/server"
)

// A transaction signals trafficSeen after its reply, possibly after the
// disconnect handler ran. That send must not panic.
func TestTrafficSignalAfterDisconnectDoesNotPanic(t *testing.T) {
	clientModel, err := serverdb.FullDatabaseModel()
	if err != nil {
		t.Fatal(err)
	}
	schema := serverdb.Schema()
	dbModel, errs := model.NewDatabaseModel(schema, clientModel)
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	s, err := server.NewOvsdbServer(inmemory.NewDatabase(map[string]model.ClientDBModel{schema.Name: clientModel}, nil), nil, dbModel)
	if err != nil {
		t.Fatal(err)
	}
	// t.TempDir is too long for the path of a unix socket on macOS
	dir, err := os.MkdirTemp("", "")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	socket := dir + "/s"
	go func() { _ = s.Serve("unix", socket) }()
	defer s.Close()
	for !s.Ready() {
		time.Sleep(time.Millisecond)
	}

	c, err := newOVSDBClient(clientModel, WithEndpoint("unix:"+socket),
		WithInactivityCheck(time.Minute, time.Second, backoff.NewConstantBackOff(10*time.Millisecond)))
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	trafficSeen := c.trafficSeen

	s.Close()
	c.Disconnect()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		c.rpcMutex.RLock()
		gone := c.rpcClient == nil
		c.rpcMutex.RUnlock()
		if gone {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the disconnect was not handled")
		}
	}

	select {
	case trafficSeen <- struct{}{}:
	default:
	}
}
