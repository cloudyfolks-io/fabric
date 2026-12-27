// Package egress is what an EgressGateway is made of: the blocks of the identity range,
// the rows of its router and the routes that lead a Network to it.
package egress

import (
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/ovs"
)

const (
	blockedPriority   = 31000
	dedicatedPriority = 30000
	reroutePriority   = 20000

	maxBlockBits = 12
	defaultRoute = "0.0.0.0/0"
	// Traffic to these stays on the router of the Network.
	internalRanges = "10.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16, 100.64.0.0/10"
)

// The ranges that shared services translate to the identity of a Network.
var translated = []netip.Prefix{
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.168.0.0/16"),
}

// Block is a part of the identity range and the address it leaves with.
type Block struct {
	CIDR    netip.Prefix
	Address netip.Addr
}

// Blocks splits the identity range. The block number modulo the number of addresses picks
// the address, as Bedrock does, so that a Network keeps its source address.
func Blocks(identities netip.Prefix, blockPrefix int, addresses []netip.Addr) ([]Block, error) {
	identities = identities.Masked()
	switch {
	case !identities.Addr().Is4():
		return nil, fmt.Errorf("identity range %s is not IPv4", identities)
	case len(addresses) == 0:
		return nil, errors.New("no address")
	case blockPrefix < identities.Bits() || blockPrefix > 32 || blockPrefix-identities.Bits() > maxBlockBits:
		return nil, fmt.Errorf("portBlockPrefix %d must be between %d and %d for the identity range %s",
			blockPrefix, identities.Bits(), min(32, identities.Bits()+maxBlockBits), identities)
	}
	blocks := make([]Block, 1<<(blockPrefix-identities.Bits()))
	addr := identities.Addr()
	for i := range blocks {
		blocks[i] = Block{CIDR: netip.PrefixFrom(addr, blockPrefix), Address: addresses[i%len(addresses)]}
		for range 1 << (32 - blockPrefix) {
			addr = addr.Next()
		}
	}
	return blocks, nil
}

// Sources are the ranges of a Network that may use the shared egress: those inside the
// private ranges that no dedicated source covers as a whole.
func Sources(cidrs, dedicated []string) []string {
	var out []string
	for _, cidr := range cidrs {
		p, err := netip.ParsePrefix(cidr)
		if err != nil || !within(p, translated) || within(p, prefixes(dedicated)) {
			continue
		}
		out = append(out, cidr)
	}
	return out
}

func within(p netip.Prefix, ranges []netip.Prefix) bool {
	return slices.ContainsFunc(ranges, func(r netip.Prefix) bool { return r.Bits() <= p.Bits() && r.Contains(p.Addr()) })
}

// prefixes reads ranges and single addresses.
func prefixes(values []string) []netip.Prefix {
	var out []netip.Prefix
	for _, v := range values {
		if p, err := netip.ParsePrefix(v); err == nil {
			out = append(out, p)
		} else if a, err := netip.ParseAddr(v); err == nil {
			out = append(out, netip.PrefixFrom(a, a.BitLen()))
		}
	}
	return out
}

// PolicyRoutes send the sources of a Network to the egress router. What is dedicated
// stays on its own way out.
func PolicyRoutes(sources, dedicated []string, nextHop netip.Addr) []fabricv1.PolicyRoute {
	var routes []fabricv1.PolicyRoute
	own := slices.DeleteFunc(slices.Clone(dedicated), func(v string) bool { return strings.Contains(v, ":") })
	if len(own) != 0 {
		slices.Sort(own)
		routes = append(routes, fabricv1.PolicyRoute{Priority: dedicatedPriority, Action: fabricv1.PolicyRouteActionAllow, Match: "ip4.src == " + set(own)})
	}
	return append(routes, fabricv1.PolicyRoute{
		Priority:  reroutePriority,
		Action:    fabricv1.PolicyRouteActionReroute,
		NextHopIP: nextHop.String(),
		Match:     "ip4.src == " + set(sources) + " && ip4.dst != {" + internalRanges + "}",
	})
}

// DefaultRoute is for a Network without one: a router drops before its policies.
func DefaultRoute(nextHop netip.Addr) fabricv1.StaticRoute {
	return fabricv1.StaticRoute{Policy: fabricv1.PolicyDst, CIDR: defaultRoute, NextHopIP: nextHop.String()}
}

func set(values []string) string {
	return "{" + strings.Join(values, ", ") + "}"
}

// Router is what the egress router has besides its ports and its NAT.
type Router struct {
	Name         string
	NextHop      netip.Addr
	Identities   netip.Prefix
	BlockedPorts []int32
}

// SyncRouter writes the default route and the drop of the blocked ports. externalIDs
// carry the owner key.
func SyncRouter(nb ovs.NbClient, externalIDs map[string]string, r Router) error {
	if err := nb.AddLogicalRouterStaticRoute(r.Name, "", "", defaultRoute, nil, externalIDs, r.NextHop.String()); err != nil {
		return fmt.Errorf("set the default route of %s: %w", r.Name, err)
	}

	var match string
	if len(r.BlockedPorts) != 0 {
		ports := make([]string, 0, len(r.BlockedPorts))
		for _, port := range slices.Sorted(slices.Values(r.BlockedPorts)) {
			ports = append(ports, strconv.Itoa(int(port)))
		}
		match = "ip4.src == " + r.Identities.String() + " && tcp.dst == " + set(ports)
	}
	policies, err := nb.ListLogicalRouterPolicies(r.Name, blockedPriority, externalIDs, false)
	if err != nil {
		return fmt.Errorf("list the policies of %s: %w", r.Name, err)
	}
	if match != "" {
		if err := nb.AddLogicalRouterPolicy(r.Name, blockedPriority, match, "drop", nil, nil, externalIDs); err != nil {
			return fmt.Errorf("block ports on %s: %w", r.Name, err)
		}
	}
	for _, p := range policies {
		if p.Match == match {
			continue
		}
		if err := nb.DeleteLogicalRouterPolicyByUUID(r.Name, p.UUID); err != nil {
			return fmt.Errorf("unblock ports on %s: %w", r.Name, err)
		}
	}
	return nil
}
