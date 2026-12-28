package network

import (
	"net/netip"
	"slices"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/handoff/route"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
)

// handoff removes both handoff legs and inherited defaults from the state
// that planRouter normally preserves. Add back only the approved transit,
// and only for an authorized pool. Missing or conflicting prerequisites
// must produce a withdrawal, never a fallback to the old public route.
func (in *routerInput) handoff(target route.Target, transit *fabricv1.Subnet, external *externalPlan) {
	wanted := in.wanted
	in.wanted = nil
	cur := &in.current
	old := cur.DynamicRouting
	cur.DynamicRouting, cur.EnableBfd, cur.StaticRoutes = nil, false, nil
	leg := func(s string) bool {
		return s == target.Previous || s == target.Transit || route.Reserved(s) || old.IsEnabled() && s == old.ExternalSubnet
	}
	cur.ExtraExternalSubnets = slices.DeleteFunc(slices.Clone(cur.ExtraExternalSubnets), leg)
	cur.EnableExternal = cur.EnableExternal && len(cur.ExtraExternalSubnets) != 0

	// Shared egress uses another router on the services segment. Its
	// fallback policy must not route around a failed handoff.
	in.parts = slices.DeleteFunc(slices.Clone(in.parts), func(part netapi.RouterParts) bool {
		if part.Egress == netv1.EgressShared || part.DynamicRouting.IsEnabled() ||
			slices.ContainsFunc(part.ExternalSubnets, leg) {
			external.invalid = &problem{Reason: netv1.ReasonUnsupported, Message: "the isolated gateway cannot share another egress path"}
			return true
		}
		return false
	})
	if external.invalid != nil || external.pending != nil || len(wanted) == 0 || throughPeering(in.parts, defaultRouteV4) {
		return
	}
	if target.Previous == "" || target.Transit == "" || target.Previous == target.Transit ||
		target.Transit == engineExternalSubnet || (old.IsEnabled() && old.ExternalSubnet != target.Previous) ||
		slices.ContainsFunc(wanted, func(c carrier) bool { return !c.bgp || c.record != target.Previous }) {
		external.invalid = &problem{Reason: netv1.ReasonConflict, Message: "all public pools must use the previous BGP carrier for handoff"}
		return
	}
	if transit == nil || !transit.DeletionTimestamp.IsZero() {
		external.pending = &problem{Reason: netv1.ReasonPending, Message: "waiting for handoff subnet " + target.Transit}
		return
	}
	hop, err := netip.ParseAddr(target.NextHop)
	range4, cidrErr := netip.ParsePrefix(transit.Spec.CIDRBlock)
	if err != nil || cidrErr != nil || !hop.Is4() || !hop.IsGlobalUnicast() || !range4.Contains(hop) ||
		range4 != range4.Masked() || hop == range4.Addr() || !range4.Contains(hop.Next()) ||
		transit.Spec.Gateway != target.NextHop || transit.Spec.Vlan == "" || transit.Spec.Default ||
		in.overlapsHandoff(range4, target.Previous) {
		external.invalid = &problem{Reason: netv1.ReasonInvalid, Message: "invalid handoff subnet or next hop for " + target.Transit}
		return
	}
	in.wanted = []carrier{{record: target.Transit, gateways: []string{target.NextHop}}}
}

// A connected route on a tenant, services or old transit switch must not
// compete with the dedicated leg. Other tenants may reuse private addresses.
func (in *routerInput) overlapsHandoff(transit netip.Prefix, previous string) bool {
	overlap := func(cidr string) bool {
		prefix, err := netip.ParsePrefix(cidr)
		return err == nil && transit.Overlaps(prefix)
	}
	switchOverlaps := func(name string) bool {
		return slices.ContainsFunc(splitList(in.switches[name]), overlap)
	}
	return slices.ContainsFunc(in.spec.CIDRs, overlap) || switchOverlaps(previous) ||
		slices.ContainsFunc(in.current.ExtraExternalSubnets, switchOverlaps) ||
		slices.ContainsFunc(in.parts, func(p netapi.RouterParts) bool {
			return slices.ContainsFunc(p.ExternalSubnets, switchOverlaps)
		})
}
