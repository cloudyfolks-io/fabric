// Package addresses gives public objects addresses of the IPAM of the engine.
package addresses

import (
	"context"
	"fmt"

	"k8s.io/klog/v2"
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

// Restore takes every claim that the restorers return. A claim that cannot be taken is
// logged and left to the controller of its object, which reports it: one object must not
// stop the start of the CNI.
func Restore(ctx context.Context, reader client.Reader, a netapi.Addresses, restorers []netapi.Restorer) error {
	for _, restore := range restorers {
		claims, err := restore(ctx, reader)
		if err != nil {
			return fmt.Errorf("read address claims: %w", err)
		}
		for _, claim := range claims {
			if _, err := a.Claim(ctx, claim); err != nil {
				klog.Errorf("restore claim %s of pool %s: %v", claim.Key, claim.Pool, err)
			}
		}
	}
	return nil
}
