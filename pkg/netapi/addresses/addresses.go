// Package addresses gives public objects addresses of the IPAM of the engine.
package addresses

import (
	"context"
	"fmt"

	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/cloudyfolks-io/fabric/pkg/ipam"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
)

type addresses struct{}

// New returns the Addresses over the IPAM.
func New(*ipam.IPAM) netapi.Addresses {
	return addresses{}
}

func (addresses) Claim(context.Context, netapi.Claim) (netapi.Claim, error) {
	return netapi.Claim{}, netapi.NotBuilt("netapi/addresses")
}

func (addresses) Release(string, string) {}

// Restore takes every claim that the restorers return.
func Restore(ctx context.Context, reader client.Reader, a netapi.Addresses, restorers []netapi.Restorer) error {
	for _, restore := range restorers {
		claims, err := restore(ctx, reader)
		if err != nil {
			return fmt.Errorf("read address claims: %w", err)
		}
		for _, claim := range claims {
			if _, err := a.Claim(ctx, claim); err != nil {
				return fmt.Errorf("restore claim %s of pool %s: %w", claim.Key, claim.Pool, err)
			}
		}
	}
	return nil
}
