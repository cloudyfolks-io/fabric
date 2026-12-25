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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
)

const connectBits = 30

var privateRanges = []string{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "100.64.0.0/10", "fc00::/7"}

// snapshot is everything that decides which Networks are connected and how.
type snapshot struct {
	peerings []*netv1.NetworkPeering // without the deleted ones, oldest first
	networks map[types.NamespacedName]*netv1.Network
	vpcs     map[string]*fabricv1.Vpc

	sides   map[[2]types.NamespacedName]*netv1.NetworkPeering // oldest of local and remote
	pairs   map[pair][]*netv1.NetworkPeering                  // oldest first
	holders map[string]pair                                   // who keeps a connect range of a status

	cfg netapi.Config

	connects map[[2]string]netip.Prefix // address of a record towards a remote record
	routes   map[[2]string][]string     // ranges of a record by next hop
}

// pair is two Networks that at least one NetworkPeering names, in a fixed order.
type pair [2]types.NamespacedName

// link is a pair that is connected.
type link struct {
	pair pair
	cidr netip.Prefix
	ends [2]end
	// frozen says that a Network of the pair is refused: the link keeps what it has.
	frozen bool
}

type end struct {
	vpc     string
	address netip.Prefix
	imports []string // ranges of the other end that this router reaches
	skipped []string // why other ranges of the other end are not reached
}

func load(ctx context.Context, peeringReader, c client.Reader) (*snapshot, error) {
	var peerings netv1.NetworkPeeringList
	if err := peeringReader.List(ctx, &peerings); err != nil {
		return nil, fmt.Errorf("list NetworkPeerings: %w", err)
	}
	var networks netv1.NetworkList
	// Nothing changes what it lists, and a copy of every object is most of the cost.
	if err := c.List(ctx, &networks, client.UnsafeDisableDeepCopy); err != nil {
		return nil, fmt.Errorf("list Networks: %w", err)
	}
	var vpcs fabricv1.VpcList
	if err := c.List(ctx, &vpcs, client.UnsafeDisableDeepCopy); err != nil {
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
	s.index()
	return s, nil
}

// index makes every lookup of a pair or a record constant, so that links is linear.
func (s *snapshot) index() {
	s.sides = map[[2]types.NamespacedName]*netv1.NetworkPeering{}
	s.pairs = map[pair][]*netv1.NetworkPeering{}
	for _, p := range s.peerings {
		key := [2]types.NamespacedName{localOf(p), remoteOf(p)}
		if s.sides[key] == nil {
			s.sides[key] = p
		}
		k := pairOf(p)
		s.pairs[k] = append(s.pairs[k], p)
	}
	s.holders = map[string]pair{}
	for _, p := range s.peerings {
		if p.Status.ConnectCIDR == "" {
			continue
		}
		k := pairOf(p)
		if holder, ok := s.holders[p.Status.ConnectCIDR]; !ok || netapi.Older(s.pairs[k][0], s.pairs[holder][0]) {
			s.holders[p.Status.ConnectCIDR] = k
		}
	}
	s.connects = map[[2]string]netip.Prefix{}
	s.routes = map[[2]string][]string{}
	for name, vpc := range s.vpcs {
		for _, p := range vpc.Spec.VpcPeerings {
			if p == nil {
				continue
			}
			key := [2]string{name, p.RemoteVpc}
			address, err := netip.ParsePrefix(p.LocalConnectIP)
			if _, ok := s.connects[key]; !ok && err == nil && address.Bits() == connectBits {
				s.connects[key] = address
			}
		}
		for _, r := range vpc.Spec.StaticRoutes {
			if r != nil {
				key := [2]string{name, r.NextHopIP}
				s.routes[key] = append(s.routes[key], r.CIDR)
			}
		}
	}
}

func localOf(p *netv1.NetworkPeering) types.NamespacedName {
	return types.NamespacedName{Namespace: p.Namespace, Name: p.Spec.NetworkRef.Name}
}

func remoteOf(p *netv1.NetworkPeering) types.NamespacedName {
	return types.NamespacedName{Namespace: cmp.Or(p.Spec.PeerRef.Namespace, p.Namespace), Name: p.Spec.PeerRef.Name}
}

func pairOf(p *netv1.NetworkPeering) pair {
	a, b := localOf(p), remoteOf(p)
	if cmp.Or(cmp.Compare(a.Namespace, b.Namespace), cmp.Compare(a.Name, b.Name)) > 0 {
		a, b = b, a
	}
	return pair{a, b}
}

// side returns the oldest NetworkPeering of local that names remote. A younger one has no effect.
func (s *snapshot) side(local, remote types.NamespacedName) *netv1.NetworkPeering {
	return s.sides[[2]types.NamespacedName{local, remote}]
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

// usable returns the Network, unless it is gone or was refused before it was programmed:
// the record that such a Network names may be that of another one.
func (s *snapshot) usable(key types.NamespacedName) (n *netv1.Network, refused bool) {
	n = s.networks[key]
	if n == nil || !n.DeletionTimestamp.IsZero() {
		return nil, false
	}
	accepted := meta.FindStatusCondition(n.Status.Conditions, netv1.ConditionAccepted)
	if accepted == nil || accepted.Status != metav1.ConditionFalse {
		return n, false
	}
	if n.Status.OVNName == "" || accepted.Reason == netv1.ReasonConflict {
		return nil, true
	}
	return n, true
}

func vpcName(n *netv1.Network) string {
	return netapi.OVNName(n, n.Status.OVNName, netv1.NetworkRecordName)
}

// recordAddress is the address that the Vpc record of local already has towards remote.
func (s *snapshot) recordAddress(local, remote string) (netip.Prefix, bool) {
	address, ok := s.connects[[2]string{local, remote}]
	return address, ok
}

// held returns the connect range of an agreed pair: the one in a status, else the one the
// records have. A pair that has neither is not connected yet. Of two pairs with one range,
// the older one keeps it.
func (s *snapshot) held(k pair, vpcs [2]string) (netip.Prefix, bool) {
	for _, p := range s.pairs[k] {
		if p.Status.ConnectCIDR == "" || s.holders[p.Status.ConnectCIDR] != k {
			continue
		}
		cidr, err := netip.ParsePrefix(p.Status.ConnectCIDR)
		if err == nil && cidr.Bits() == connectBits {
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

func (s *snapshot) filter(local, remote types.NamespacedName) []string {
	if p := s.side(local, remote); p != nil {
		return p.Spec.Routes
	}
	return nil
}

// wanted are the ranges of remote that local asks for. The next hop is in the connect
// range, so only its family can be routed.
func (s *snapshot) wanted(local, remote types.NamespacedName, connect netip.Prefix) []string {
	filter := s.filter(local, remote)
	n, _ := s.usable(remote)
	if n == nil {
		return nil
	}
	out := map[string]bool{}
	for _, v := range n.Spec.CIDRs {
		cidr, err := netip.ParsePrefix(v)
		if err != nil || cidr.Addr().Is4() != connect.Addr().Is4() || !s.mayImport(remote.Namespace, cidr) {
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

// mayImport says whether a router may route a range to a Network of the namespace. A
// peer adds ranges after the other side agreed, and a route wins over the way to the
// internet, so a tenant gives only the ranges it may have: the allowed ones, or without a
// limit those that are not public.
func (s *snapshot) mayImport(namespace string, cidr netip.Prefix) bool {
	if slices.Contains(s.cfg.PlatformNamespaces, namespace) {
		return true
	}
	allowed := s.cfg.SubnetAllowedRanges
	if len(allowed) == 0 {
		allowed = privateRanges
	}
	return slices.ContainsFunc(allowed, func(v string) bool {
		p, err := netip.ParsePrefix(v)
		return err == nil && p.Bits() <= cidr.Bits() && p.Contains(cidr.Addr())
	})
}

// connect gives each router its address. A router keeps the address its record has.
func (s *snapshot) connect(vpcs [2]string, cidr netip.Prefix) [2]end {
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
		out[i] = end{vpc: vpcs[i], address: netip.PrefixFrom(addresses[i], connectBits)}
	}
	return out
}

// vpcsOf returns the records of a pair. refused says that a Network of it is not accepted:
// then the pair counts only when a record already has the peering.
func (s *snapshot) vpcsOf(k pair) (vpcs [2]string, refused, ok bool) {
	for i := range k {
		n, r := s.usable(k[i])
		if n == nil {
			return [2]string{}, r, false
		}
		vpcs[i], refused = vpcName(n), refused || r
	}
	if refused {
		_, first := s.recordAddress(vpcs[0], vpcs[1])
		_, second := s.recordAddress(vpcs[1], vpcs[0])
		if !first && !second {
			return [2]string{}, true, false
		}
	}
	return vpcs, refused, true
}

// fresh is a pair that gets its connect range now.
type fresh struct {
	pair pair
	cidr netip.Prefix
}

// links returns the connected pairs, oldest first, with the routes of their routers.
func (s *snapshot) links(next *fresh) []link {
	seen := map[pair]bool{}
	var out []link
	for _, p := range s.peerings {
		k := pairOf(p)
		if seen[k] {
			continue
		}
		seen[k] = true
		vpcs, refused, ok := s.vpcsOf(k)
		if !ok || !s.agreed(k) {
			continue
		}
		cidr, ok := s.held(k, vpcs)
		if !ok && next != nil && next.pair == k {
			cidr, ok = next.cidr, true
		}
		if ok {
			out = append(out, link{pair: k, cidr: cidr, ends: s.connect(vpcs, cidr), frozen: refused})
		}
	}
	s.route(out)
	return out
}

// candidate is a range that one link wants to route on a router.
type candidate struct {
	link   int
	end    *end
	remote types.NamespacedName
	cidr   string
}

// route gives each router at most one route for a range. A range that a link already has,
// by its status or by the record, stays with it. A new one must overlap neither the ranges
// of the router's own Network nor those of another link: the longest match would take
// their traffic.
func (s *snapshot) route(links []link) {
	held, added := map[types.NamespacedName][]candidate{}, map[types.NamespacedName][]candidate{}
	for i := range links {
		l := &links[i]
		for side := range l.ends {
			local, remote := l.pair[side], l.pair[1-side]
			has := map[string]bool{}
			if p := s.side(local, remote); p != nil {
				for _, r := range p.Status.Routes {
					has[r] = true
				}
			}
			for _, r := range s.routes[[2]string{l.ends[side].vpc, l.ends[1-side].address.Addr().String()}] {
				has[r] = true
			}
			var ranges []string
			if l.frozen {
				ranges = permitted(slices.Sorted(maps.Keys(has)), s.filter(local, remote))
			} else {
				ranges = s.wanted(local, remote, l.cidr)
			}
			for _, r := range ranges {
				c := candidate{link: i, end: &l.ends[side], remote: remote, cidr: r}
				if has[r] {
					held[local] = append(held[local], c)
				} else {
					added[local] = append(added[local], c)
				}
			}
		}
	}

	routers := map[types.NamespacedName]*claims{}
	claimsOf := func(local types.NamespacedName) *claims {
		if routers[local] == nil {
			routers[local] = &claims{exact: map[netip.Prefix]int{}, within: map[netip.Prefix]int{}}
		}
		return routers[local]
	}
	for local, candidates := range held {
		c := claimsOf(local)
		for _, want := range candidates {
			p, err := netip.ParsePrefix(want.cidr)
			if err != nil {
				continue
			}
			if _, taken := c.exact[p.Masked()]; taken {
				want.skip("another peering of the Network " + local.String() + " already routes it")
				continue
			}
			c.add(p.Masked(), want.link)
			want.end.imports = append(want.end.imports, want.cidr)
		}
	}
	for local, candidates := range added {
		c := claimsOf(local)
		var own []string
		if n := s.networks[local]; n != nil {
			own = n.Spec.CIDRs
		}
		for _, want := range candidates {
			p, err := netip.ParsePrefix(want.cidr)
			if err != nil {
				continue
			}
			if i := slices.IndexFunc(own, func(v string) bool {
				o, err := netip.ParsePrefix(v)
				return err == nil && o.Overlaps(p)
			}); i >= 0 {
				want.skip("it overlaps the range " + own[i] + " of the Network " + local.String())
				continue
			}
			if c.overlapsOther(p.Masked(), want.link) {
				want.skip("another peering of the Network " + local.String() + " already routes an overlapping range")
				continue
			}
			c.add(p.Masked(), want.link)
			want.end.imports = append(want.end.imports, want.cidr)
		}
	}
	for i := range links {
		for side := range links[i].ends {
			slices.Sort(links[i].ends[side].imports)
		}
	}
}

func (c candidate) skip(why string) {
	c.end.skipped = append(c.end.skipped, fmt.Sprintf("the range %s of the Network %s is not imported: %s", c.cidr, c.remote, why))
}

// permitted keeps the ranges that the filter of a NetworkPeering still covers.
func permitted(ranges, filter []string) []string {
	if len(filter) == 0 {
		return ranges
	}
	return slices.DeleteFunc(ranges, func(r string) bool {
		cidr, err := netip.ParsePrefix(r)
		return err != nil || !slices.ContainsFunc(filter, func(f string) bool {
			want, err := netip.ParsePrefix(f)
			return err == nil && want.Overlaps(cidr) && want.Bits() <= cidr.Bits()
		})
	})
}

// claims are the ranges that the links of one router have.
type claims struct {
	exact  map[netip.Prefix]int // the link of a range
	within map[netip.Prefix]int // the link of the ranges inside a prefix, -1 for several
}

func (c *claims) add(p netip.Prefix, link int) {
	c.exact[p] = link
	for bits := p.Bits(); bits >= 0; bits-- {
		outer := netip.PrefixFrom(p.Addr(), bits).Masked()
		if other, ok := c.within[outer]; ok && other != link {
			c.within[outer] = -1
		} else {
			c.within[outer] = link
		}
	}
}

func (c *claims) overlapsOther(p netip.Prefix, link int) bool {
	if other, ok := c.within[p]; ok && other != link {
		return true
	}
	for bits := p.Bits(); bits >= 0; bits-- {
		if other, ok := c.exact[netip.PrefixFrom(p.Addr(), bits).Masked()]; ok && other != link {
			return true
		}
	}
	return false
}

// overlap says why the pair cannot be connected: the ranges of its two Networks overlap, or
// a router already has a route for a range it would import. It names another Network only
// when that is a route of the router of local.
func (s *snapshot) overlap(k pair, local types.NamespacedName) string {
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
	links := s.links(nil)
	// Connect ranges are IPv4, so only IPv4 ranges become routes.
	ipv4 := netip.PrefixFrom(netip.IPv4Unspecified(), 0)
	for i := range k {
		imports := s.wanted(k[i], k[1-i], ipv4)
		for _, l := range links {
			side := slices.Index(l.pair[:], k[i])
			if side < 0 || l.pair == k {
				continue
			}
			if j := slices.IndexFunc(imports, func(r string) bool { return slices.Contains(l.ends[side].imports, r) }); j >= 0 {
				if k[i] != local {
					return fmt.Sprintf("the Network %s already has a route for the range %s", k[i], imports[j])
				}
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
	slots, wider := map[netip.Addr]bool{}, []netip.Prefix{}
	add := func(v string) {
		p, err := netip.ParsePrefix(strings.TrimSpace(v))
		switch {
		case err != nil:
		case p.Bits() >= connectBits:
			slots[netip.PrefixFrom(p.Addr(), connectBits).Masked().Addr()] = true
		default:
			wider = append(wider, p.Masked())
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
		if !slots[slot.Addr()] && !slices.ContainsFunc(wider, slot.Overlaps) {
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

// Parts is what the peerings add to the router of a Network, with the default
// configuration.
func Parts(ctx context.Context, c client.Reader, n *netv1.Network) (netapi.RouterParts, error) {
	return partsWith(ctx, c, n, netapi.DefaultConfig())
}

func partsWith(ctx context.Context, c client.Reader, n *netv1.Network, cfg netapi.Config) (netapi.RouterParts, error) {
	s, err := load(ctx, c, c)
	if err != nil {
		return netapi.RouterParts{}, err
	}
	s.cfg = cfg
	key := client.ObjectKeyFromObject(n)
	s.networks[key] = n

	var parts netapi.RouterParts
	for _, l := range s.links(nil) {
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
