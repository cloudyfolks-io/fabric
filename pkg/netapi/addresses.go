package netapi

import (
	"context"
	"sync"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Claim is addresses held in a pool for one key. Pool is the name of a Subnet record. Key
// is unique among the claims of a pool of every kind: "<Kind>/<namespace>/<name>".
type Claim struct {
	Pool      string
	Key       string
	Addresses []string
	MAC       string
}

// Addresses is the one path to IPAM for public objects. The status of the public object is
// the durable claim.
type Addresses interface {
	// Claim takes the addresses of c, or allocates them when it names none.
	Claim(ctx context.Context, c Claim) (Claim, error)
	Release(pool, key string)
}

// Restorer reads the claims that objects hold in their status.
type Restorer func(context.Context, client.Reader) ([]Claim, error)

var (
	restorersMu sync.Mutex
	restorers   []Restorer
)

// RegisterRestorer adds a source of claims. IPAM takes them all before it allocates, so
// register from an init function. A Restorer returns no claims when its kind is not installed.
func RegisterRestorer(r Restorer) {
	restorersMu.Lock()
	defer restorersMu.Unlock()
	restorers = append(restorers, r)
}

// Restorers returns the registered sources.
func Restorers() []Restorer {
	restorersMu.Lock()
	defer restorersMu.Unlock()
	return append([]Restorer(nil), restorers...)
}
