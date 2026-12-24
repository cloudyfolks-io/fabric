// Package gatewaytest has the fakes of the gateway for tests.
package gatewaytest

import (
	"context"
	"net/netip"
	"slices"
	"sync"

	"github.com/cloudyfolks-io/fabric/pkg/gateway/translate"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
)

// Resolver answers from a map and records what was wanted.
type Resolver struct {
	mu       sync.Mutex
	Backends map[translate.BackendKey][]netip.AddrPort
	Wanted   []translate.BackendKey
}

var _ translate.BackendResolver = (*Resolver)(nil)

func (r *Resolver) Sync(_ context.Context, want []translate.BackendKey) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.Wanted = slices.Clone(want)
	return nil
}

func (r *Resolver) Endpoints(k translate.BackendKey) ([]netip.AddrPort, *netapi.Refusal) {
	r.mu.Lock()
	defer r.mu.Unlock()
	endpoints, ok := r.Backends[k]
	if !ok {
		return nil, &netapi.Refusal{Reason: "BackendNotFound", Message: k.Namespace + "/" + k.Service}
	}
	return slices.Clone(endpoints), nil
}
