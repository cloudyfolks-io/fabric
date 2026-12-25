// Package addresses gives public objects addresses of the IPAM of the engine.
package addresses

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"

	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/ipam"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
)

type addresses struct {
	ipam      *ipam.IPAM
	replaced  func(holder string) bool
	reader    client.Reader
	restorers []netapi.Restorer
}

// Option changes the Addresses.
type Option func(*addresses)

// Replaces names the holders of IPAM that public objects take over, such as an OvnEip. A
// claim of an address they hold shares it, so the address stays when the holder goes.
// Only an object whose status holds the address already, as the restorers read it, may
// share it: a tenant writes the spec and so can ask for any address, never the status.
func Replaces(replaced func(holder string) bool, reader client.Reader, restorers ...netapi.Restorer) Option {
	return func(a *addresses) { a.replaced, a.reader, a.restorers = replaced, reader, restorers }
}

// New returns the Addresses over the IPAM.
func New(i *ipam.IPAM, options ...Option) netapi.Addresses {
	a := &addresses{ipam: i, replaced: func(string) bool { return false }}
	for _, option := range options {
		option(a)
	}
	return a
}

func (a *addresses) Claim(ctx context.Context, c netapi.Claim) (netapi.Claim, error) {
	return a.claim(c, func(address string) (bool, error) { return a.recorded(ctx, c, address) })
}

// claim is Claim with recorded to say whether the status of the object holds an address.
func (a *addresses) claim(c netapi.Claim, recorded func(string) (bool, error)) (netapi.Claim, error) {
	var mac *string
	if c.MAC != "" {
		mac = &c.MAC
	}

// Restore takes every claim that the restorers return. A claim that IPAM refuses is logged
// and left to the controller of its object, which reports it: one object must not stop the
// start of the CNI.
func Restore(ctx context.Context, reader client.Reader, a netapi.Addresses, restorers []netapi.Restorer) error {
	take := a.Claim
	if own, ok := a.(*addresses); ok {
		// The claims come from the status, so nothing has to be read again.
		take = func(_ context.Context, c netapi.Claim) (netapi.Claim, error) {
			return own.claim(c, func(string) (bool, error) { return true, nil })
		}
	}
	for _, restore := range restorers {
		claims, err := restore(ctx, reader)
		if err != nil {
			return fmt.Errorf("read address claims: %w", err)
		}
		for _, claim := range claims {
			if _, err := take(ctx, claim); err != nil {
				klog.Errorf("failed to restore claim %s of pool %s: %v", claim.Key, claim.Pool, err)
			}
		}
	}
	return nil
}
