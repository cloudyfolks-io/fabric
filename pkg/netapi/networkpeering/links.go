package networkpeering

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
)

const connectBits = 30

// snapshot is everything that decides which Networks are connected and how.
type snapshot struct {
	peerings []*netv1.NetworkPeering // without the deleted ones, oldest first
	networks map[types.NamespacedName]*netv1.Network
	vpcs     map[string]*fabricv1.Vpc
}

// pair is two Networks that at least one NetworkPeering names, in a fixed order.
type pair [2]types.NamespacedName

// link is a pair that is connected.
type link struct {
	pair pair
	cidr netip.Prefix
	ends [2]end
}

type end struct {
	vpc     string
	address netip.Prefix
	imports []string // ranges of the other end that this router reaches
}

func load(ctx context.Context, peeringReader, c client.Reader) (*snapshot, error) {
	var peerings netv1.NetworkPeeringList
	if err := peeringReader.List(ctx, &peerings); err != nil {
		return nil, fmt.Errorf("list NetworkPeerings: %w", err)
	}
	var networks netv1.NetworkList
	if err := c.List(ctx, &networks); err != nil {
		return nil, fmt.Errorf("list Networks: %w", err)
	}
	var vpcs fabricv1.VpcList
	if err := c.List(ctx, &vpcs); err != nil {
		return nil, fmt.Errorf("list Vpcs: %w", err)
	}

	s := &snapshot{networks: map[types.NamespacedName]*netv1.Network{}, vpcs: map[string]*fabricv1.Vpc{}}
	for i := range peerings.Items {
		if p := &peerings.Items[i]; p.DeletionTimestamp.IsZero() {
			s.peerings = append(s.peerings, p)
		}
	}
	slices.SortFunc(s.peerings, func(a, b *netv1.NetworkPeering) int {
		if netapi.Older(a, b) {
			return -1
		}
		return 1
	})
	for i := range networks.Items {
		s.networks[client.ObjectKeyFromObject(&networks.Items[i])] = &networks.Items[i]
	}
	for i := range vpcs.Items {
		s.vpcs[vpcs.Items[i].Name] = &vpcs.Items[i]
	}
	return s, nil
}

func localOf(p *netv1.NetworkPeering) types.NamespacedName {
	return types.NamespacedName{Namespace: p.Namespace, Name: p.Spec.NetworkRef.Name}
}

func remoteOf(p *netv1.NetworkPeering) types.NamespacedName {
	return types.NamespacedName{Namespace: cmp.Or(p.Spec.PeerRef.Namespace, p.Namespace), Name: p.Spec.PeerRef.Name}
}

func pairOf(p *netv1.NetworkPeering) pair {
	a, b := localOf(p), remoteOf(p)
	if a.String() > b.String() {
		a, b = b, a
	}
	return pair{a, b}
}

// side returns the oldest NetworkPeering of local that names remote. A younger one has no effect.
func (s *snapshot) side(local, remote types.NamespacedName) *netv1.NetworkPeering {
	for _, p := range s.peerings {
		if localOf(p) == local && remoteOf(p) == remote {
			return p
		}
	}
	return nil
}

// agreed says whether both Networks want the pair: inside a namespace one object says so,
// across namespaces each needs its own.
func (s *snapshot) agreed(k pair) bool {
	first, second := s.side(k[0], k[1]), s.side(k[1], k[0])
	if k[0] == k[1] {
		return false
	}
	if k[0].Namespace == k[1].Namespace {
		return first != nil || second != nil
	}
	return first != nil && second != nil
}

// usable returns the Network, unless it is gone or refused: the record that a refused
// Network names may be that of another one.
func (s *snapshot) usable(key types.NamespacedName) *netv1.Network {
	n := s.networks[key]
	if n == nil || !n.DeletionTimestamp.IsZero() || meta.IsStatusConditionFalse(n.Status.Conditions, netv1.ConditionAccepted) {
		return nil
	}
	return n
}

func vpcName(n *netv1.Network) string {
	return netapi.OVNName(n, n.Status.OVNName, netv1.RecordName)
}

// oldest returns the age of a pair, which decides who keeps a connect range.
func (s *snapshot) oldest(k pair) *netv1.NetworkPeering {
	for _, p := range s.peerings {
		if pairOf(p) == k {
			return p
		}
	}
	return nil
}

// recordAddress is the address that the Vpc record of local already has towards remote.
func (s *snapshot) recordAddress(local, remote string) (netip.Prefix, bool) {
	vpc := s.vpcs[local]
	if vpc == nil {
		return netip.Prefix{}, false
	}
	for _, p := range vpc.Spec.VpcPeerings {
		if p == nil || p.RemoteVpc != remote {
			continue
		}
		address, err := netip.ParsePrefix(p.LocalConnectIP)
		if err == nil && address.Bits() == connectBits {
			return address, true
		}
	}
	return netip.Prefix{}, false
}

// held returns the connect range of an agreed pair: the one in a status, else the one the
// records have. A pair that has neither is not connected yet.
func (s *snapshot) held(k pair, vpcs [2]string) (netip.Prefix, bool) {
	age := s.oldest(k)
	for _, p := range s.peerings {
		if pairOf(p) != k || p.Status.ConnectCIDR == "" {
			continue
		}
		cidr, err := netip.ParsePrefix(p.Status.ConnectCIDR)
		if err != nil || cidr.Bits() != connectBits {
			continue
		}
		taken := slices.ContainsFunc(s.peerings, func(o *netv1.NetworkPeering) bool {
			return pairOf(o) != k && o.Status.ConnectCIDR == p.Status.ConnectCIDR && netapi.Older(s.oldest(pairOf(o)), age)
		})
		if !taken {
			return cidr.Masked(), true
		}
	}
	for i := range vpcs {
		if address, ok := s.recordAddress(vpcs[i], vpcs[1-i]); ok {
			return address.Masked(), true
		}
	}
	return netip.Prefix{}, false
}

// imports are the ranges of remote that local asks for. The next hop is in the connect
// range, so only its family can be routed.
func (s *snapshot) imports(local, remote types.NamespacedName, connect netip.Prefix) []string {
	var filter []string
	if p := s.side(local, remote); p != nil {
		filter = p.Spec.Routes
	}
	n := s.usable(remote)
	if n == nil {
		return nil
	}
	out := map[string]bool{}
	for _, v := range n.Spec.CIDRs {
		cidr, err := netip.ParsePrefix(v)
		if err != nil || cidr.Addr().Is4() != connect.Addr().Is4() {
			continue
		}
		if len(filter) == 0 {
			out[v] = true
			continue
		}
		for _, f := range filter {
			want, err := netip.ParsePrefix(f)
			if err != nil || !want.Overlaps(cidr) {
				continue
			}
			if want.Bits() <= cidr.Bits() {
				out[v] = true
			} else {
				out[f] = true
			}
		}
	}
	return slices.Sorted(maps.Keys(out))
}

// ends gives each router its address. A router keeps the address its record has.
func (s *snapshot) ends(k pair, vpcs [2]string, cidr netip.Prefix) [2]end {
	low := cidr.Addr().Next()
	addresses := [2]netip.Addr{low, low.Next()}
	if vpcs[0] > vpcs[1] {
		addresses[0], addresses[1] = addresses[1], addresses[0]
	}
	for i := range vpcs {
		if recorded, ok := s.recordAddress(vpcs[i], vpcs[1-i]); ok && (recorded.Addr() == low || recorded.Addr() == low.Next()) {
			other := low
			if recorded.Addr() == low {
				other = low.Next()
			}
			addresses[i], addresses[1-i] = recorded.Addr(), other
			break
		}
	}
	var out [2]end
	for i := range out {
		out[i] = end{vpc: vpcs[i], address: netip.PrefixFrom(addresses[i], connectBits), imports: s.imports(k[i], k[1-i], cidr)}
	}
	return out
}

func (s *snapshot) vpcsOf(k pair) ([2]string, bool) {
	a, b := s.usable(k[0]), s.usable(k[1])
	if a == nil || b == nil {
		return [2]string{}, false
	}
	return [2]string{vpcName(a), vpcName(b)}, true
}

// links returns the connected pairs.
func (s *snapshot) links() []link {
	seen := map[pair]bool{}
	var out []link
	for _, p := range s.peerings {
		k := pairOf(p)
		if seen[k] {
			continue
		}
		seen[k] = true
		vpcs, ok := s.vpcsOf(k)
		if !ok || !s.agreed(k) {
			continue
		}
		if cidr, ok := s.held(k, vpcs); ok {
			out = append(out, link{pair: k, cidr: cidr, ends: s.ends(k, vpcs, cidr)})
		}
	}
	return out
}

// overlap says why connecting the pair would lose traffic: the ranges of its two Networks
// overlap, or a router already has a route for a range it would import. Fabric keeps one
// route for each CIDR, so an identical route is lost; a nested one works by longest match.
func (s *snapshot) overlap(k pair) string {
	a, b := s.networks[k[0]], s.networks[k[1]]
	for _, x := range a.Spec.CIDRs {
		for _, y := range b.Spec.CIDRs {
			xp, xerr := netip.ParsePrefix(x)
			yp, yerr := netip.ParsePrefix(y)
			if xerr == nil && yerr == nil && xp.Overlaps(yp) {
				return fmt.Sprintf("the range %s of the Network %s overlaps the range %s of the Network %s", x, k[0], y, k[1])
			}
		}
	}
	links := s.links()
	// Connect ranges are IPv4, so only IPv4 ranges become routes.
	ipv4 := netip.PrefixFrom(netip.IPv4Unspecified(), 0)
	for i := range k {
		imports := s.imports(k[i], k[1-i], ipv4)
		for _, l := range links {
			side := slices.Index(l.pair[:], k[i])
			if side < 0 || l.pair == k {
				continue
			}
			if j := slices.IndexFunc(imports, func(r string) bool { return slices.Contains(l.ends[side].imports, r) }); j >= 0 {
				return fmt.Sprintf("the range %s is already a route of the Network %s to the Network %s", imports[j], k[i], l.pair[1-side])
			}
		}
	}
	return ""
}

// allocate returns the lowest free /30 of rangeCIDR. Ranges that a status or a record
// holds are taken.
func (s *snapshot) allocate(rangeCIDR string) (netip.Prefix, bool) {
	all, err := netip.ParsePrefix(rangeCIDR)
	if err != nil || !all.Addr().Is4() || all.Bits() > connectBits {
		return netip.Prefix{}, false
	}
	var taken []netip.Prefix
	add := func(v string) {
		if p, err := netip.ParsePrefix(strings.TrimSpace(v)); err == nil {
			taken = append(taken, p.Masked())
		}
	}
	for _, p := range s.peerings {
		add(p.Status.ConnectCIDR)
	}
	for _, vpc := range s.vpcs {
		for _, p := range vpc.Spec.VpcPeerings {
			if p != nil {
				add(p.LocalConnectIP)
			}
		}
	}
	for slot := netip.PrefixFrom(all.Masked().Addr(), connectBits); all.Contains(slot.Addr()); {
		if !slices.ContainsFunc(taken, slot.Overlaps) {
			return slot, true
		}
		next := slot.Addr()
		for range 1 << (32 - connectBits) {
			next = next.Next()
		}
		slot = netip.PrefixFrom(next, connectBits)
	}
	return netip.Prefix{}, false
}

// Parts is what the peerings add to the router of a Network.
func Parts(ctx context.Context, c client.Reader, n *netv1.Network) (netapi.RouterParts, error) {
	s, err := load(ctx, c, c)
	if err != nil {
		return netapi.RouterParts{}, err
	}
	key := client.ObjectKeyFromObject(n)
	s.networks[key] = n

	var parts netapi.RouterParts
	links := s.links()
	for _, l := range links {
		i := slices.Index(l.pair[:], key)
		if i < 0 {
			continue
		}
		own, other := l.ends[i], l.ends[1-i]
		parts.Peerings = append(parts.Peerings, fabricv1.VpcPeering{RemoteVpc: other.vpc, LocalConnectIP: own.address.String()})
		for _, cidr := range own.imports {
			parts.StaticRoutes = append(parts.StaticRoutes, fabricv1.StaticRoute{Policy: fabricv1.PolicyDst, CIDR: cidr, NextHopIP: other.address.Addr().String()})
		}
	}
	slices.SortFunc(parts.Peerings, func(a, b fabricv1.VpcPeering) int { return cmp.Compare(a.RemoteVpc, b.RemoteVpc) })
	slices.SortStableFunc(parts.StaticRoutes, func(a, b fabricv1.StaticRoute) int { return cmp.Compare(a.CIDR, b.CIDR) })
	return parts, nil
}
