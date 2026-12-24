package netapitest

import (
	"context"
	"slices"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/client-go/tools/record"

	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/ovs"
)

// Fixture is the Deps of one test and what is behind them.
type Fixture struct {
	Deps      *netapi.Deps
	OVN       *ovs.OVNNbClient // Deps.NB, with every method
	Program   *Programmer
	Addresses *Addresses
	Router    *RouterPorts
	Events    <-chan string

	mu     sync.Mutex
	config netapi.Config
	nodes  []string
}

// NewDeps returns Deps with a northbound database of its own, the fakes and the default
// configuration.
func NewDeps(t testing.TB) *Fixture {
	t.Helper()
	recorder := record.NewFakeRecorder(1000)
	f := &Fixture{
		OVN:       NewNB(t),
		Program:   &Programmer{},
		Addresses: &Addresses{},
		Router:    &RouterPorts{},
		Events:    recorder.Events,
		config:    netapi.DefaultConfig(),
	}
	require.NotNil(t, f.OVN)
	f.Deps = &netapi.Deps{
		NB:        f.OVN,
		Program:   f.Program,
		Addresses: f.Addresses,
		Router:    f.Router,
		GatewayNodes: func(context.Context, string) ([]string, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			return slices.Clone(f.nodes), nil
		},
		Config: func() netapi.Config {
			f.mu.Lock()
			defer f.mu.Unlock()
			return f.config
		},
		Recorder: recorder,
	}
	return f
}

// SetConfig changes what Deps.Config returns.
func (f *Fixture) SetConfig(cfg netapi.Config) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.config = cfg
}

// SetGatewayNodes changes what Deps.GatewayNodes returns for every router.
func (f *Fixture) SetGatewayNodes(nodes ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nodes = nodes
}
