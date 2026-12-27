package netapi

import (
	"context"
	"fmt"
	"net/netip"
	"slices"
	"strings"

	"sigs.k8s.io/controller-runtime/pkg/client"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
)

// ReservedRanges are the ranges that a Network or Subnet of the namespace may not use.
// The platform may use its own reserved ranges, but router links and the gateway
// transit switch still need their own addresses.
func ReservedRanges(cfg Config, namespace string) []string {
	if slices.Contains(cfg.PlatformNamespaces, namespace) {
		return []string{cfg.TransitCIDR, cfg.PeeringRange}
	}
	return cfg.ReservedCIDRs
}

// ForeignRanges are the ranges outside of the overlay that a new Network or Subnet of
// the namespace may not overlap: those of the platform and of the ExternalNetworks.
func ForeignRanges(ctx context.Context, c client.Reader, cfg Config, namespace string) ([]netip.Prefix, error) {
	if slices.Contains(cfg.PlatformNamespaces, namespace) {
		return nil, nil
	}
	var externals netv1.ExternalNetworkList
	if err := c.List(ctx, &externals); err != nil {
		return nil, err
	}
	cidrs := slices.Clone(cfg.PlatformCIDRs)
	for i := range externals.Items {
		cidrs = append(cidrs, externals.Items[i].Spec.CIDRs...)
	}
	var out []netip.Prefix
	for _, cidr := range cidrs {
		if prefix, err := netip.ParsePrefix(cidr); err == nil {
			out = append(out, prefix)
		}
	}
	return out, nil
}

// CheckExternalAddress checks a new fixed address for a Service or ElasticIP.
// IPAM itself allows static claims in excluded ranges during restoration.
func CheckExternalAddress(network *netv1.ExternalNetwork, ip string) error {
	addr, err := netip.ParseAddr(ip)
	addr = addr.Unmap()
	var prefix netip.Prefix
	for _, cidr := range network.Spec.CIDRs {
		if p, err := netip.ParsePrefix(cidr); err == nil && p.Contains(addr) {
			prefix = p
			break
		}
	}
	if err != nil || !prefix.IsValid() {
		return &Refusal{Reason: netv1.ReasonInvalid, Message: fmt.Sprintf("the address %s is not inside %s", ip, strings.Join(network.Spec.CIDRs, ", "))}
	}
	contains := func(entry string) bool {
		low, high, isRange := strings.Cut(entry, "..")
		if !isRange {
			high = low
		}
		first, errFirst := netip.ParseAddr(low)
		last, errLast := netip.ParseAddr(high)
		return errFirst == nil && errLast == nil && first.Unmap().BitLen() == addr.BitLen() && last.Unmap().BitLen() == addr.BitLen() &&
			!addr.Less(first.Unmap()) && !last.Unmap().Less(addr)
	}
	reserved := func(why string) error {
		return &Refusal{Reason: netv1.ReasonAddressReserved, Message: fmt.Sprintf("the address %s is %s", ip, why)}
	}
	switch {
	case slices.ContainsFunc(network.Spec.Gateways, contains):
		return reserved("a gateway of the ExternalNetwork")
	case addr == prefix.Masked().Addr():
		return reserved("the network address")
	case addr.Is4() && !prefix.Contains(addr.Next()):
		return reserved("the broadcast address")
	case slices.ContainsFunc(network.Spec.ExcludeIPs, contains):
		return reserved("in an excluded range of the ExternalNetwork")
	}
	return nil
}
