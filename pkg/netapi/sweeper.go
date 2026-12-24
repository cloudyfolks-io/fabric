package netapi

import (
	"context"
	"maps"
	"sync"

	"github.com/cloudyfolks-io/fabric/pkg/ovs"
)

// Sweeper removes the owned rows of one writer for which gone says that the owner no
// longer exists. No cleanup of the engine removes them.
type Sweeper func(ctx context.Context, nb ovs.NbClient, gone func(Owner) bool) error

var (
	sweepersMu sync.Mutex
	sweepers   = map[string]Sweeper{}
)

// RegisterSweeper adds or replaces the sweeper of a writer. Every writer of owned rows
// registers one from an init function of its package; the sweep controller runs them.
func RegisterSweeper(writer string, s Sweeper) {
	sweepersMu.Lock()
	defer sweepersMu.Unlock()
	sweepers[writer] = s
}

// Sweepers returns the registered sweepers by writer.
func Sweepers() map[string]Sweeper {
	sweepersMu.Lock()
	defer sweepersMu.Unlock()
	return maps.Clone(sweepers)
}
