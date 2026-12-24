// Package alloc picks the lowest free value of a range. The functions are deterministic.
package alloc

import (
	"cmp"
	"errors"
	"fmt"
	"net/netip"
	"slices"
)

// The routing tables that Linux keeps for itself: default, main and local.
const (
	firstKernelTable = 253
	lastKernelTable  = 255
)

const connectBits = 30

// VRF returns a VRF id between low and high.
func VRF(low, high uint32, used map[uint32]bool) (uint32, error) {
	// uint64, so that the loop ends when high is the last id.
	for id := uint64(max(low, 1)); id <= uint64(high); id++ {
		if (id < firstKernelTable || id > lastKernelTable) && !used[uint32(id)] { // #nosec G115 -- at most high
			return uint32(id), nil // #nosec G115 -- at most high
		}
	}
	return 0, fmt.Errorf("every VRF id from %d to %d is in use", low, high)
}

// ConnectCIDR returns a /30 of the range for the link of a peering.
func ConnectCIDR(rng netip.Prefix, used []netip.Prefix) (netip.Prefix, error) {
	if !rng.Addr().Is4() {
		return netip.Prefix{}, fmt.Errorf("the peering range %s is not an IPv4 range", rng)
	}
	return Prefix(rng, connectBits, used)
}

// Address returns an address of the range. It never returns the first or the last one.
func Address(rng netip.Prefix, used map[netip.Addr]bool) (netip.Addr, error) {
	rng = rng.Masked()
	for addr := rng.Addr().Next(); rng.Contains(addr) && rng.Contains(addr.Next()); addr = addr.Next() {
		if !used[addr] {
			return addr, nil
		}
	}
	return netip.Addr{}, fmt.Errorf("every address of %s is in use", rng)
}

// Prefix returns a prefix of the length bits inside the delegation.
func Prefix(delegation netip.Prefix, bits int, used []netip.Prefix) (netip.Prefix, error) {
	delegation = delegation.Masked()
	if !delegation.IsValid() || bits < delegation.Bits() || bits > delegation.Addr().BitLen() {
		return netip.Prefix{}, errors.New("no prefix of this length fits into the range")
	}

	taken := make([]netip.Prefix, 0, len(used))
	for _, u := range used {
		if u.Overlaps(delegation) {
			taken = append(taken, u.Masked())
		}
	}
	// By first address, the larger first: one pass then sees every range that reaches the candidate.
	slices.SortFunc(taken, func(a, b netip.Prefix) int {
		return cmp.Or(a.Addr().Compare(b.Addr()), cmp.Compare(a.Bits(), b.Bits()))
	})

	candidate := netip.PrefixFrom(delegation.Addr(), bits)
	for _, u := range taken {
		if !u.Overlaps(candidate) {
			if u.Addr().Compare(candidate.Addr()) > 0 {
				break
			}
			continue
		}
		covering := candidate
		if u.Bits() < bits {
			covering = u
		}
		next := last(covering).Next()
		if !delegation.Contains(next) {
			return netip.Prefix{}, fmt.Errorf("every /%d of %s is in use", bits, delegation)
		}
		candidate = netip.PrefixFrom(next, bits)
	}
	return candidate, nil
}

func last(p netip.Prefix) netip.Addr {
	b := p.Addr().AsSlice()
	for i := p.Bits(); i < len(b)*8; i++ {
		b[i/8] |= 0x80 >> (i % 8)
	}
	addr, _ := netip.AddrFromSlice(b)
	return addr
}
