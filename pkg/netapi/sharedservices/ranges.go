package sharedservices

import (
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
)

// The ranges that leave with the identity. They are what runs live: another set
// would change the source of connections that exist.
var snatCIDRs = []string{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16"}

// ipv4Pool is the IPv4 range of the network. Identities are IPv4.
func ipv4Pool(ext *netv1.ExternalNetwork) (netip.Prefix, bool) {
	for _, c := range ext.Spec.CIDRs {
		if p, err := netip.ParsePrefix(c); err == nil && p.Addr().Is4() {
			return p, true
		}
	}
	return netip.Prefix{}, false
}

// checkRanges says what keeps identities from being taken from the network.
func checkRanges(ext *netv1.ExternalNetwork) (netip.Prefix, error) {
	s := ext.Spec.SharedServices
	if s == nil {
		return netip.Prefix{}, errors.New("spec.sharedServices is not set")
	}
	identity, err := netip.ParsePrefix(s.IdentityRange)
	if err != nil || !identity.Addr().Is4() || identity.Bits() > 30 {
		return netip.Prefix{}, fmt.Errorf("identityRange %s is not an IPv4 range of /30 or larger", s.IdentityRange)
	}
	identity = identity.Masked()
	for _, c := range ext.Spec.CIDRs {
		if p, err := netip.ParsePrefix(c); err == nil && !p.Addr().Is4() {
			return netip.Prefix{}, fmt.Errorf("cidrs %s is IPv6: only IPv4 is closed between members", c)
		}
	}
	pool, ok := ipv4Pool(ext)
	if !ok || !within(identity, pool) {
		return netip.Prefix{}, fmt.Errorf("identityRange %s is not inside cidrs", s.IdentityRange)
	}
	first, last := identity.Addr().Next(), lastAddress(identity).Prev()
	if !slices.ContainsFunc(ext.Spec.ExcludeIPs, func(entry string) bool {
		low, high, found := strings.Cut(entry, "..")
		if !found {
			high = low
		}
		l, lowErr := netip.ParseAddr(low)
		h, highErr := netip.ParseAddr(high)
		return lowErr == nil && highErr == nil && l.Compare(first) <= 0 && h.Compare(last) >= 0
	}) {
		return netip.Prefix{}, fmt.Errorf("identityRange %s is not inside one excludeIPs entry", s.IdentityRange)
	}
	for _, c := range s.ReachableCIDRs {
		p, err := netip.ParsePrefix(c)
		if err != nil || !slices.ContainsFunc(ext.Spec.CIDRs, func(outer string) bool {
			o, err := netip.ParsePrefix(outer)
			return err == nil && within(p, o)
		}) {
			return netip.Prefix{}, fmt.Errorf("reachableCIDRs %s is not inside cidrs", c)
		}
		if p.Overlaps(identity) {
			return netip.Prefix{}, fmt.Errorf("reachableCIDRs %s overlaps identityRange %s", c, s.IdentityRange)
		}
	}
	return identity, nil
}

func within(inner, outer netip.Prefix) bool {
	return inner.Bits() >= outer.Bits() && outer.Contains(inner.Addr())
}

func lastAddress(p netip.Prefix) netip.Addr {
	b := p.Masked().Addr().As4()
	for i := p.Bits(); i < 32; i++ {
		b[i/8] |= 1 << (7 - i%8)
	}
	return netip.AddrFrom4(b)
}

// freeIdentity is the lowest address of the range, without its first and last,
// that used does not hold.
func freeIdentity(rng netip.Prefix, used map[string]bool) (string, bool) {
	for a := rng.Addr().Next(); rng.Contains(a.Next()); a = a.Next() {
		if !used[a.String()] {
			return a.String(), true
		}
	}
	return "", false
}

// closedMatch matches traffic between two members of the network that neither is
// in a reachable range. It is the form of the ACL that runs live, so that the
// same ACL is found again. A reachable range with identities in it is left closed:
// it would open the members to each other.
func closedMatch(ext *netv1.ExternalNetwork) (string, bool) {
	pool, ok := ipv4Pool(ext)
	if !ok {
		return "", false
	}
	clause := func(field string) string {
		out := []string{field + " == " + pool.String()}
		if s := ext.Spec.SharedServices; s != nil {
			identity, _ := netip.ParsePrefix(s.IdentityRange)
			for _, c := range s.ReachableCIDRs {
				if p, err := netip.ParsePrefix(c); err == nil && p.Addr().Is4() && !p.Overlaps(identity) {
					out = append(out, field+" != "+c)
				}
			}
		}
		return strings.Join(out, " && ")
	}
	return clause("ip4.src") + " && " + clause("ip4.dst"), true
}
