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

// Claims also lets the Service controller transfer a shared reservation
// without making its addresses available to other IPAM users in between.
type Claims interface {
	netapi.Addresses
	ClaimShared(holders []string, successor netapi.Claim) error
	Reservations(key string) map[string][]string
}

// New returns the Addresses over the IPAM.
func New(i *ipam.IPAM, options ...Option) Claims {
	a := &addresses{ipam: i, replaced: func(string) bool { return false }}
	for _, option := range options {
		option(a)
	}
	return a
}

func (a *addresses) Claim(ctx context.Context, c netapi.Claim) (netapi.Claim, error) {
	return a.claim(c, func(address string) (bool, error) { return a.recorded(ctx, c, address) })
}

// Reservations returns a snapshot by pool for the exact IPAM key. A
// Service's replacement and its pending move have different keys.
func (a *addresses) Reservations(key string) map[string][]string {
	held := make(map[string][]string)
	for _, entry := range a.ipam.GetPodAddress(key) {
		// A dual-stack subnet can report a nil address for a missing family.
		if ip, err := netip.ParseAddr(entry.IP); err == nil {
			pool := entry.Subnet.Name
			held[pool] = append(held[pool], ip.Unmap().String())
		}
	}
	return held
}

// ClaimShared reserves the successor's assigned addresses before the caller
// releases the old holder. Only the exact Service UIDs in the live assignment
// set can share. A retry may find the successor already holds the addresses.
func (a *addresses) ClaimShared(holders []string, successor netapi.Claim) error {
	if len(holders) == 0 || !serviceClaimKey(successor.Key) || successor.Pool == "" || successor.MAC != "" || len(successor.Addresses) == 0 {
		return errors.New("shared reservation requires Service keys and assigned addresses")
	}
	for _, key := range holders {
		if !serviceClaimKey(key) || key == successor.Key {
			return fmt.Errorf("invalid shared Service holder %q", key)
		}
	}
	// IPAM indexes holders by canonical address. Check the same strings
	// that static allocation will use, including both sides of a dual stack.
	successor.Addresses = slices.Clone(successor.Addresses)
	var v4, v6 bool
	for i, ip := range successor.Addresses {
		addr, err := netip.ParseAddr(ip)
		addr = addr.Unmap()
		if err != nil || addr.Zone() != "" || addr.Is4() && v4 || addr.Is6() && v6 {
			return fmt.Errorf("invalid shared Service assignment %q", ip)
		}
		v4, v6 = v4 || addr.Is4(), v6 || addr.Is6()
		successor.Addresses[i] = addr.String()
	}
	transfer := *a
	transfer.replaced = func(key string) bool { return slices.Contains(holders, key) }
	_, err := transfer.claim(successor, func(string) (bool, error) { return true, nil })
	return err
}

func serviceClaimKey(key string) bool {
	parts := strings.Split(key, "/")
	return len(parts) == 4 && parts[0] == "Service" && !slices.Contains(parts, "") && !strings.Contains(key, ",")
}

// claim is Claim with recorded to say whether the status of the object holds an address.
func (a *addresses) claim(c netapi.Claim, recorded func(string) (bool, error)) (netapi.Claim, error) {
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
		if shared, err = a.sharesWithReplaced(c, recorded); err != nil {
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
func (a *addresses) sharesWithReplaced(c netapi.Claim, recorded func(string) (bool, error)) (bool, error) {
	shared := false
	for _, address := range c.Addresses {
		holders, ok := a.ipam.IsIPAssignedToOtherPod(address, c.Pool, c.Key)
		if !ok {
			continue
		}
		for holder := range strings.SplitSeq(holders, ",") {
			if !a.replaced(holder) {
				return false, heldBy(address, holder)
			}
		}
		own, err := recorded(address)
		if err != nil {
			return false, err
		}
		if !own {
			return false, heldBy(address, holders)
		}
		shared = true
	}
	return shared, nil
}

func heldBy(address, holder string) error {
	return &netapi.Refusal{Reason: netv1.ReasonAddressInUse, Message: address + " is held by " + holder}
}

// recorded says whether the status of the object of the claim holds the address.
func (a *addresses) recorded(ctx context.Context, c netapi.Claim, address string) (bool, error) {
	for _, restore := range a.restorers {
		claims, err := restore(ctx, a.reader)
		if err != nil {
			return false, fmt.Errorf("read address claims: %w", err)
		}
		for _, held := range claims {
			if held.Key == c.Key && held.Pool == c.Pool && slices.ContainsFunc(held.Addresses, func(h string) bool { return sameAddress(h, address) }) {
				return true, nil
			}
		}
	}
	return false, nil
}

func sameAddress(a, b string) bool {
	x, errX := netip.ParseAddr(a)
	y, errY := netip.ParseAddr(b)
	return errX == nil && errY == nil && x == y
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
