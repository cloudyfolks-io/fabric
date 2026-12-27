// Package gatewaytest has the fakes of the gateway for tests.
package gatewaytest

import (
	"context"
	"maps"
	"net/netip"
	"slices"
	"sync"

	"github.com/cloudyfolks-io/fabric/pkg/gateway/translate"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
)

// Resolver answers from a map and records what was wanted.
type Resolver struct {
	mu       sync.Mutex
	Backends map[translate.BackendKey]translate.Backends
	ByNode   map[string]map[string]netip.Addr // what Sources returns
	Wanted   []translate.BackendKey
}

var _ translate.BackendResolver = (*Resolver)(nil)

func (r *Resolver) Sync(_ context.Context, want []translate.BackendKey) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.Wanted = slices.Clone(want)
	return nil
}

func (r *Resolver) Endpoints(k translate.BackendKey) (translate.Backends, *netapi.Refusal) {
	r.mu.Lock()
	defer r.mu.Unlock()
	backends, ok := r.Backends[k]
	if !ok {
		return translate.Backends{}, &netapi.Refusal{Reason: "BackendNotFound", Message: k.Namespace + "/" + k.Service}
	}
	backends.Addresses = slices.Clone(backends.Addresses)
	return backends, nil
}

func (r *Resolver) Sources(node string) map[string]netip.Addr {
	r.mu.Lock()
	defer r.mu.Unlock()
	return maps.Clone(r.ByNode[node])
}
