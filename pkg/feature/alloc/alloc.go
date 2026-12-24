// Package alloc picks the lowest free value of a range. The functions are deterministic.
package alloc

import (
	"net/netip"

	"github.com/cloudyfolks-io/fabric/pkg/netapi"
)

// VRF returns a VRF id between low and high.
//
//nolint:revive // the names are the contract of the stub
func VRF(low, high uint32, used map[uint32]bool) (uint32, error) {
	return 0, netapi.NotBuilt("alloc.VRF")
}

// ConnectCIDR returns a /30 of the range for the link of a peering.
//
//nolint:revive // the names are the contract of the stub
func ConnectCIDR(rng netip.Prefix, used []netip.Prefix) (netip.Prefix, error) {
	return netip.Prefix{}, netapi.NotBuilt("alloc.ConnectCIDR")
}

// Address returns an address of the range.
//
//nolint:revive // the names are the contract of the stub
func Address(rng netip.Prefix, used map[netip.Addr]bool) (netip.Addr, error) {
	return netip.Addr{}, netapi.NotBuilt("alloc.Address")
}

// Prefix returns a prefix of the length bits inside the delegation.
//
//nolint:revive // the names are the contract of the stub
func Prefix(delegation netip.Prefix, bits int, used []netip.Prefix) (netip.Prefix, error) {
	return netip.Prefix{}, netapi.NotBuilt("alloc.Prefix")
}
