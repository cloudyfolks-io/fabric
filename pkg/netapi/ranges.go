package netapi

import (
	"context"
	"net/netip"
	"slices"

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
