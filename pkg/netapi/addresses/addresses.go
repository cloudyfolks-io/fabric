// Package addresses gives public objects addresses of the IPAM of the engine.
package addresses

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/ipam"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
)

type addresses struct {
	ipam     *ipam.IPAM
	replaced func(holder string) bool
}

// Option changes the Addresses.
type Option func(*addresses)

// Replaces names the holders of IPAM that public objects take over, such as an OvnEip. A
// claim of an address they hold shares it, so the address stays when the holder goes.
func Replaces(replaced func(holder string) bool) Option {
	return func(a *addresses) { a.replaced = replaced }
}

// New returns the Addresses over the IPAM.
func New(i *ipam.IPAM, options ...Option) netapi.Addresses {
	a := &addresses{ipam: i, replaced: func(string) bool { return false }}
	for _, option := range options {
		option(a)
	}
	return a
}

func (a *addresses) Claim(_ context.Context, c netapi.Claim) (netapi.Claim, error) {
	var mac *string
	if c.MAC != "" {
		mac = &c.MAC
	}

	var v4, v6, gotMAC string
	var err error
	if len(c.Addresses) == 0 {
		v4, v6, gotMAC, err = a.ipam.GetRandomAddress(c.Key, c.Key, mac, c.Pool, "", nil, true)
	} else {
		var shared bool
		if shared, err = a.sharesWithReplaced(c); err != nil {
			return netapi.Claim{}, err
		}
		v4, v6, gotMAC, err = a.ipam.GetStaticAddress(c.Key, c.Key, strings.Join(c.Addresses, ","), mac, c.Pool, !shared)
	}
	if err != nil {
		return netapi.Claim{}, claimError(c, err)
	}

	c.Addresses = slices.DeleteFunc([]string{v4, v6}, func(address string) bool { return address == "" })
	c.MAC = gotMAC
	return c, nil
}

// sharesWithReplaced says whether an address of the claim is held only by objects that the
// claim replaces. IPAM then must not check for a conflict.
func (a *addresses) sharesWithReplaced(c netapi.Claim) (bool, error) {
	shared := false
	for _, address := range c.Addresses {
		holders, ok := a.ipam.IsIPAssignedToOtherPod(address, c.Pool, c.Key)
		if !ok {
			continue
		}
		for holder := range strings.SplitSeq(holders, ",") {
			if !a.replaced(holder) {
				return false, &netapi.Refusal{Reason: netv1.ReasonAddressInUse, Message: address + " is held by " + holder}
			}
		}
		shared = true
	}
	return shared, nil
}

func claimError(c netapi.Claim, err error) error {
	reason := ""
	switch {
	case errors.Is(err, ipam.ErrConflict):
		reason = netv1.ReasonAddressInUse
	case errors.Is(err, ipam.ErrNoAvailable):
		reason = netv1.ReasonAddressExhausted
	case errors.Is(err, ipam.ErrOutOfRange), errors.Is(err, ipam.ErrInvalidCIDR):
		reason = netv1.ReasonInvalid
	default:
		return fmt.Errorf("claim of %s in pool %s: %w", c.Key, c.Pool, err)
	}
	wanted := strings.Join(c.Addresses, ",")
	if wanted == "" {
		wanted = "an address"
	}
	return &netapi.Refusal{Reason: reason, Message: fmt.Sprintf("%s in pool %s: %v", wanted, c.Pool, err)}
}

func (a *addresses) Release(pool, key string) {
	a.ipam.ReleaseAddressByPod(key, pool)
}

// Restore takes every claim that the restorers return. A claim that IPAM refuses is logged
// and left out: it must not keep the controller from starting.
func Restore(ctx context.Context, reader client.Reader, a netapi.Addresses, restorers []netapi.Restorer) error {
	for _, restore := range restorers {
		claims, err := restore(ctx, reader)
		if err != nil {
			return fmt.Errorf("read address claims: %w", err)
		}
		for _, claim := range claims {
			if _, err := a.Claim(ctx, claim); err != nil {
				klog.Errorf("failed to restore claim %s of pool %s: %v", claim.Key, claim.Pool, err)
			}
		}
	}
	return nil
}
