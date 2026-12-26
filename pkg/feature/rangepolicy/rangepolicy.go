// Package rangepolicy says which ranges an object may use.
package rangepolicy

import (
	"fmt"
	"net/netip"
	"slices"
	"strings"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
)

// Policy is what netapi.Config says about ranges.
type Policy struct {
	Reserved, Allowed []netip.Prefix
}

// ForNamespace is the range policy shared by network planning and reconciliation.
// The platform may use its own addresses, but router links are always reserved.
func ForNamespace(cfg netapi.Config, namespace string) Policy {
	parse := func(cidrs []string) []netip.Prefix {
		var out []netip.Prefix
		for _, cidr := range cidrs {
			if p, err := netip.ParsePrefix(cidr); err == nil {
				out = append(out, p)
			}
		}
		return out
	}
	p := Policy{Reserved: parse(netapi.ReservedRanges(cfg, namespace))}
	if !slices.Contains(cfg.PlatformNamespaces, namespace) {
		p.Allowed = parse(cfg.SubnetAllowedRanges)
	}
	return p
}

// MayRetain applies only to a router being adopted with an existing switch.
// The list grants no new allocations, wider prefixes or use of router links.
func MayRetain(cfg netapi.Config, cidr netip.Prefix, live []netip.Prefix) bool {
	if !slices.Contains(cfg.RetainedSubnetCIDRs, cidr.String()) || !slices.Contains(live, cidr) {
		return false
	}
	for _, s := range slices.Concat(cfg.PlatformCIDRs, []string{cfg.TransitCIDR, cfg.PeeringRange}) {
		if p, err := netip.ParsePrefix(s); err == nil && p.Overlaps(cidr) {
			return false
		}
	}
	return true
}

// Named is a range in use.
type Named struct {
	Name string
	CIDR netip.Prefix
}

// Check refuses a range that is reserved, outside of the allowed ranges, or overlaps another.
// others are the ranges that win over cidr, for example those of older objects.
func Check(cidr netip.Prefix, p Policy, others []Named) *netapi.Refusal {
	if i := slices.IndexFunc(p.Reserved, cidr.Overlaps); i >= 0 {
		return &netapi.Refusal{
			Reason:  netv1.ReasonCIDRReserved,
			Message: fmt.Sprintf("%s overlaps the reserved range %s", cidr, p.Reserved[i]),
		}
	}
	inside := func(allowed netip.Prefix) bool {
		return allowed.Contains(cidr.Addr()) && cidr.Bits() >= allowed.Bits()
	}
	if len(p.Allowed) != 0 && !slices.ContainsFunc(p.Allowed, inside) {
		allowed := make([]string, len(p.Allowed))
		for i, a := range p.Allowed {
			allowed[i] = a.String()
		}
		return &netapi.Refusal{
			Reason:  netv1.ReasonCIDROutsideAllowed,
			Message: fmt.Sprintf("%s is outside of the allowed ranges %s", cidr, strings.Join(allowed, ", ")),
		}
	}
	for _, other := range others {
		if cidr.Overlaps(other.CIDR) {
			return &netapi.Refusal{
				Reason:  netv1.ReasonCIDROverlap,
				Message: fmt.Sprintf("%s overlaps %s of %s", cidr, other.CIDR, other.Name),
			}
		}
	}
	return nil
}

// Route refuses a remote range of a peering when the router already has a route to the
// same range: it keeps one route for each range. A nested range works by longest prefix.
func Route(remote netip.Prefix, routes []Named) *netapi.Refusal {
	for _, route := range routes {
		if remote == route.CIDR {
			return &netapi.Refusal{
				Reason:  netv1.ReasonCIDROverlap,
				Message: fmt.Sprintf("%s is already a route to %s", remote, route.Name),
			}
		}
	}
	return nil
}
