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
	"github.com/cloudyfolks-io/fabric/pkg/ovs"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

const connectBits = 30

var privateRanges = []string{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "100.64.0.0/10", "fc00::/7"}

// snapshot is everything that decides which Networks are connected and how.
type snapshot struct {
	peerings []*netv1.NetworkPeering // without the deleted ones, oldest first
	gateways []netv1.InternetGateway
	networks map[types.NamespacedName]*netv1.Network
	vpcs     map[string]*fabricv1.Vpc

	// A namespaced Network with an ElasticIP that needs its return path.
	public map[types.NamespacedName]string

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
	// A refused Network freezes additions. Either side can still withdraw a route.
	frozen bool
}

type end struct {
	vpc     string
	address netip.Prefix
	imports []string // ranges of the other end that this router reaches
	skipped []string // why other ranges of the other end are not reached
	reason  string   // the reason of the first of them
}

func load(ctx context.Context, peeringReader, c client.Reader, cfg netapi.Config, local *netv1.Network) (*snapshot, error) {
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

	var gateways netv1.InternetGatewayList
	if err := c.List(ctx, &gateways); err != nil {
		return nil, fmt.Errorf("list InternetGateways: %w", err)
	}

	s := &snapshot{cfg: cfg, gateways: gateways.Items, networks: map[types.NamespacedName]*netv1.Network{}, vpcs: map[string]*fabricv1.Vpc{}}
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
		n := &networks.Items[i]
		// A spec update can reach a peer before the router has checked a
		// new range. Do not install a route that a later refusal would freeze.
		if accepted := n.Status.AcceptedCIDRs; len(accepted) != 0 && !slices.Equal(accepted, n.Spec.CIDRs) {
			effective := *n
			effective.Spec.CIDRs = accepted
			n = &effective
		}
		s.networks[client.ObjectKeyFromObject(n)] = n
	}
	// Use the same Network and permissions for its ElasticIPs and its links.
	if local != nil {
		s.networks[client.ObjectKeyFromObject(local)] = local
	}
	for i := range vpcs.Items {
		s.vpcs[vpcs.Items[i].Name] = &vpcs.Items[i]
	}
	s.index()
	// Only a default route has to know them.
	if slices.ContainsFunc(s.peerings, takesDefault) {
		var err error
		if s.public, err = s.publicAddresses(ctx, c); err != nil {
			return nil, err
		}
	}
	return s, nil
}

func takesDefault(p *netv1.NetworkPeering) bool {
	return slices.ContainsFunc(p.Spec.Routes, func(r string) bool {
		prefix, err := netip.ParsePrefix(r)
		return err == nil && prefix.Bits() == 0
	})
}

// publicAddresses names an ElasticIP whose replies leave by the router's default route.
func (s *snapshot) publicAddresses(ctx context.Context, c client.Reader) (map[types.NamespacedName]string, error) {
	var eips netv1.ElasticIPList
	if err := c.List(ctx, &eips); err != nil {
		return nil, fmt.Errorf("list ElasticIPs: %w", err)
	}
	slices.SortFunc(eips.Items, func(a, b netv1.ElasticIP) int { return cmp.Compare(a.Name, b.Name) })
	out := map[types.NamespacedName]string{}
	for i := range eips.Items {
		eip := &eips.Items[i]
		if !eip.DeletionTimestamp.IsZero() {
			continue
		}
		var targets []netv1.WorkloadRef
		if eip.Spec.Target != nil {
			targets = append(targets, *eip.Spec.Target)
		}
		for _, forward := range eip.Spec.PortForwards {
			targets = append(targets, forward.Target)
		}
		for _, target := range targets {
			router, err := s.routerOf(ctx, c, eip.Namespace, target)
			if err != nil {
				return nil, err
			}
			if router.Name != "" && out[router] == "" {
				out[router] = eip.Name
			}
		}
	}
	return out, nil
}

// A stopped virtual machine keeps its IP record when it keeps its address.
func (s *snapshot) routerOf(ctx context.Context, c client.Reader, namespace string, ref netv1.WorkloadRef) (types.NamespacedName, error) {
	var none types.NamespacedName
	subnetRef := ref.SubnetRef
	if ref.Kind == netv1.WorkloadPrivateIP {
		private := &netv1.PrivateIP{}
		if err := c.Get(ctx, types.NamespacedName{Namespace: namespace, Name: ref.Name}, private); err != nil {
			return none, client.IgnoreNotFound(err)
		}
		subnetRef = &private.Spec.SubnetRef
	}
	if subnetRef != nil {
		subnet := &netv1.Subnet{}
		if err := c.Get(ctx, types.NamespacedName{Namespace: namespace, Name: subnetRef.Name}, subnet); err != nil {
			return none, client.IgnoreNotFound(err)
		}
		return s.subnetRouter(ctx, c, subnet)
	}
	ip := &fabricv1.IP{}
	name := ovs.PodNameToPortName(ref.Name, namespace, util.OvnProvider)
	if err := c.Get(ctx, types.NamespacedName{Name: name}, ip); err != nil {
		return none, client.IgnoreNotFound(err)
	}
	// Names with dots can make the port name of another namespace.
	if ip.Spec.Namespace != namespace || ip.Spec.PodName != ref.Name {
		return none, nil
	}
	record := &fabricv1.Subnet{}
	if err := c.Get(ctx, types.NamespacedName{Name: ip.Spec.Subnet}, record); err != nil {
		return none, client.IgnoreNotFound(err)
	}
	if record.Spec.Vpc == "" || (record.Spec.Vlan != "" && !record.Spec.LogicalGateway && !record.Spec.U2OInterconnection) {
		return none, nil
	}
	subnet, err := netapi.AttachableSubnet(ctx, c, s.cfg, namespace, record)
	if err != nil || subnet == nil {
		return none, err
	}
	return s.subnetRouter(ctx, c, subnet)
}

// A Subnet can name any Network. Only an admitted Subnet can reserve its
// return path, and across namespaces the switch must prove the attachment.
func (s *snapshot) subnetRouter(ctx context.Context, c client.Reader, subnet *netv1.Subnet) (types.NamespacedName, error) {
	var none types.NamespacedName
	ref := subnet.Spec.NetworkRef
	key := types.NamespacedName{Namespace: cmp.Or(ref.Namespace, subnet.Namespace), Name: ref.Name}
	network, _ := s.usable(key)
	if network == nil {
		return none, nil
	}
	permitted, err := netapi.MayJoinNetwork(ctx, c, s.cfg, network, subnet.Namespace)
	if err != nil || !permitted {
		return none, err
	}
	name := netapi.OVNName(subnet, subnet.Status.OVNName, netv1.RecordName)
	record := &fabricv1.Subnet{}
	if err := c.Get(ctx, types.NamespacedName{Name: name}, record); err != nil {
		// In the Network's own namespace protect a pending target even
		// before the Subnet controller has published a status or a record.
		if client.IgnoreNotFound(err) != nil {
			return none, err
		}
		if subnet.Namespace == network.Namespace && !meta.IsStatusConditionFalse(subnet.Status.Conditions, netv1.ConditionAccepted) {
			return key, nil
		}
		return none, nil
	}
	// A refused edit can leave a working switch. A stale status can also
	// name a switch now owned by someone else or attached to another Vpc.
	l := record.Labels
	if record.Spec.Vpc != vpcName(network) || l[netv1.LabelOwnerKind] != "Subnet" ||
		l[netv1.LabelOwnerNamespace] != subnet.Namespace || l[netv1.LabelOwnerName] != subnet.Name {
		return none, nil
	}
	return key, nil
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

// wanted are the ranges that local asks remote for and may have. The next hop is in the
// connect range, so only its family can be routed.
func (s *snapshot) wanted(local, remote types.NamespacedName, connect netip.Prefix) []string {
	filter := s.filter(local, remote)
	n, _ := s.usable(remote)
	if n == nil {
		return nil
	}
	out := map[string]bool{}
	for _, v := range n.Spec.CIDRs {
		cidr, err := netip.ParsePrefix(v)
		if err != nil || cidr.Addr().Is4() != connect.Addr().Is4() || !MayImport(s.cfg, remote.Namespace, cidr) {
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
	for _, f := range filter {
		want, err := netip.ParsePrefix(f)
		if err == nil && want.Addr().Is4() == connect.Addr().Is4() && !inside(n.Spec.CIDRs, want) && s.given(local, remote, want) == "" {
			out[f] = true
		}
	}
	return slices.Sorted(maps.Keys(out))
}

// given says why remote does not give local the range beyond its own ones, or nothing
// when it does: it exports a range that contains it.
func (s *snapshot) given(local, remote types.NamespacedName, want netip.Prefix) string {
	p := s.side(remote, local)
	if p == nil || !inside(p.Spec.Exports, want) {
		return "the Network " + remote.String() + " does not export it"
	}
	// Traffic would cross a third Network that nothing asked.
	if want.Bits() == 0 {
		if n, _ := s.usable(remote); n != nil {
			if vpc := s.vpcs[vpcName(n)]; vpc != nil && netapi.DefaultRouteThroughPeering(vpc) {
				return "the Network " + remote.String() + " leaves through a peering itself"
			}
		}
	}
	if !MayExport(s.cfg, remote.Namespace, local.Namespace, want) {
		return "the Network " + remote.String() + " is not of the platform and may not export it"
	}
	return ""
}

// MayExport applies the same transit policy to a conversion and to a live link.
// Inside a namespace one owner decides both sides. Across namespaces a
// tenant can only export private ranges within the configured limits.
func MayExport(cfg netapi.Config, from, to string, want netip.Prefix) bool {
	return from == to || slices.Contains(cfg.PlatformNamespaces, from) ||
		(inside(privateRanges, want) && MayImport(cfg, from, want))
}

// notGiven are the named ranges beyond those of remote that local does not get.
func (s *snapshot) notGiven(local, remote types.NamespacedName, connect netip.Prefix) map[string]string {
	n, _ := s.usable(remote)
	if n == nil {
		return nil
	}
	out := map[string]string{}
	for _, f := range s.filter(local, remote) {
		want, err := netip.ParsePrefix(f)
		if err != nil || want.Addr().Is4() != connect.Addr().Is4() || inside(n.Spec.CIDRs, want) {
			continue
		}
		// A wider range than one of the peer only filters its ranges, but a default route asks for more.
		if want.Bits() != 0 && overlapsAny(n.Spec.CIDRs, want) {
			continue
		}
		if why := s.given(local, remote, want); why != "" {
			out[f] = why
		}
	}
	return out
}

// inside says whether one of the ranges contains p.
func inside(ranges []string, p netip.Prefix) bool {
	return slices.ContainsFunc(ranges, func(v string) bool {
		r, err := netip.ParsePrefix(v)
		return err == nil && r.Bits() <= p.Bits() && r.Contains(p.Addr())
	})
}

func overlapsAny(ranges []string, p netip.Prefix) bool {
	return slices.ContainsFunc(ranges, func(v string) bool {
		r, err := netip.ParsePrefix(v)
		return err == nil && r.Overlaps(p)
	})
}

// ownWayOut names what already gives the Network a way out of its own.
func (s *snapshot) ownWayOut(key types.NamespacedName) string {
	for i := range s.gateways {
		if g := &s.gateways[i]; g.Namespace == key.Namespace && g.Spec.NetworkRef.Name == key.Name && g.DeletionTimestamp.IsZero() {
			return "it has the InternetGateway " + g.Name
		}
	}
	n := s.networks[key]
	switch {
	case n == nil:
		return ""
	case len(n.Spec.ExternalNetworkRefs) != 0:
		return "it names externalNetworkRefs"
	case n.Spec.InternetAccess != netv1.InternetAccessPrivate:
		return "its internetAccess is not " + netv1.InternetAccessPrivate
	}
	if name := s.public[key]; name != "" {
		return "it has the ElasticIP " + name
	}
	return ""
}

// MayImport says whether a router may route a range to a Network of the namespace. A
// peer adds ranges after the other side agreed, and a route wins over the way to the
// internet, so a tenant gives only the ranges it may have: the allowed ones, or without a
// limit those that are not public.
func MayImport(cfg netapi.Config, namespace string, cidr netip.Prefix) bool {
	if slices.Contains(cfg.PlatformNamespaces, namespace) {
		return true
	}
	allowed := cfg.SubnetAllowedRanges
	if len(allowed) == 0 {
		allowed = privateRanges
	}
	return inside(allowed, cidr)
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
				ranges = s.retained(local, remote, l.cidr, has)
			} else {
				ranges = s.wanted(local, remote, l.cidr)
				notGiven := s.notGiven(local, remote, l.cidr)
				for _, r := range slices.Sorted(maps.Keys(notGiven)) {
					candidate{end: &l.ends[side], remote: remote, cidr: r}.skip(netv1.ReasonNotPermitted, notGiven[r])
				}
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
				want.skip(netv1.ReasonCIDROverlap, "another peering of the Network "+local.String()+" already routes it")
				continue
			}
			// The route stays: taking it away cuts what runs.
			if p.Bits() == 0 {
				if why := s.ownWayOut(local); why != "" {
					want.end.skip(netv1.ReasonConflict, fmt.Sprintf("the default route through the Network %s stays and %s, which gives nothing while it is there", want.remote, why))
				}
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
			// The connected routes are longer than a default route, so they win over it.
			if i := slices.IndexFunc(own, func(v string) bool {
				o, err := netip.ParsePrefix(v)
				return err == nil && o.Overlaps(p)
			}); i >= 0 && p.Bits() != 0 {
				want.skip(netv1.ReasonCIDROverlap, "it overlaps the range "+own[i]+" of the Network "+local.String())
				continue
			}
			if p.Bits() == 0 {
				if why := s.ownWayOut(local); why != "" {
					want.skip(netv1.ReasonConflict, "the Network "+local.String()+" has a way out of its own: "+why)
					continue
				}
			}
			if c.overlapsOther(p.Masked(), want.link) {
				want.skip(netv1.ReasonCIDROverlap, "another peering of the Network "+local.String()+" already routes an overlapping range")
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

func (c candidate) skip(reason, why string) {
	c.end.skip(reason, fmt.Sprintf("the range %s of the Network %s is not imported: %s", c.cidr, c.remote, why))
}

func (e *end) skip(reason, message string) {
	if e.reason == "" {
		e.reason = reason
	}
	e.skipped = append(e.skipped, message)
}

// retained never widens a frozen link. A filter may still cover a narrower
// direct route, but transit needs the exact request and a current export.
func (s *snapshot) retained(local, remote types.NamespacedName, connect netip.Prefix, has map[string]bool) []string {
	filter := s.filter(local, remote)
	var out []string
	for r := range has {
		cidr, err := netip.ParsePrefix(r)
		if err != nil || cidr.Addr().Is4() != connect.Addr().Is4() {
			continue
		}
		if cidr.Bits() != 0 && inside(s.networks[remote].Spec.CIDRs, cidr) {
			if MayImport(s.cfg, remote.Namespace, cidr) && (len(filter) == 0 || inside(filter, cidr)) {
				out = append(out, r)
			}
		} else if slices.Contains(filter, r) && s.given(local, remote, cidr) == "" {
			out = append(out, r)
		}
	}
	slices.Sort(out)
	return out
}

// claims are the ranges that the links of one router have. A default route overlaps only
// another one: every longer range wins over it.
type claims struct {
	exact  map[netip.Prefix]int // the link of a range
	within map[netip.Prefix]int // the link of the ranges inside a prefix, -1 for several
}

func (c *claims) add(p netip.Prefix, link int) {
	c.exact[p] = link
	if p.Bits() == 0 {
		return
	}
	for bits := p.Bits(); bits > 0; bits-- {
		outer := netip.PrefixFrom(p.Addr(), bits).Masked()
		if other, ok := c.within[outer]; ok && other != link {
			c.within[outer] = -1
		} else {
			c.within[outer] = link
		}
	}
}

func (c *claims) overlapsOther(p netip.Prefix, link int) bool {
	if p.Bits() == 0 {
		other, ok := c.exact[p]
		return ok && other != link
	}
	if other, ok := c.within[p]; ok && other != link {
		return true
	}
	for bits := p.Bits(); bits > 0; bits-- {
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
	s, err := load(ctx, c, c, cfg, n)
	if err != nil {
		return netapi.RouterParts{}, err
	}
	key := client.ObjectKeyFromObject(n)

	var parts netapi.RouterParts
	var ports []peeringPort
	for _, l := range s.links(nil) {
		i := slices.Index(l.pair[:], key)
		if i < 0 {
			continue
		}
		own, other := l.ends[i], l.ends[1-i]
		ports = append(ports, peeringPort{
			name:    own.vpc + "-" + other.vpc,
			imports: namedIPv4(own.imports),
			returns: namedIPv4(other.imports),
		})
		parts.Peerings = append(parts.Peerings, fabricv1.VpcPeering{RemoteVpc: other.vpc, LocalConnectIP: own.address.String()})
		for _, cidr := range own.imports {
			parts.StaticRoutes = append(parts.StaticRoutes, fabricv1.StaticRoute{Policy: fabricv1.PolicyDst, CIDR: cidr, NextHopIP: other.address.Addr().String()})
		}
	}
	parts.PolicyRoutes = transitDrops(ports)
	slices.SortFunc(parts.Peerings, func(a, b fabricv1.VpcPeering) int { return cmp.Compare(a.RemoteVpc, b.RemoteVpc) })
	slices.SortStableFunc(parts.StaticRoutes, func(a, b fabricv1.StaticRoute) int { return cmp.Compare(a.CIDR, b.CIDR) })
	return parts, nil
}

type peeringPort struct {
	name    string
	imports []netip.Prefix // ranges the hub routes to this peer
	returns []netip.Prefix // ranges this peer routes back through the hub
}

// OVN selects outport before the router policy stage. Match only traffic
// crossing two peering ports, even if a default route selected the second.
// A forwarding VM can send any source. Drop all but the ranges routed back
// over both links, without an allow that would bypass lower priority rules.
func transitDrops(ports []peeringPort) []fabricv1.PolicyRoute {
	var out []fabricv1.PolicyRoute
	for _, from := range ports {
		for _, to := range ports {
			if from.name == to.name {
				continue
			}
			match := fmt.Sprintf("inport == %q && outport == %q", from.name, to.name)
			sources := returnSources(from.imports, to.returns)
			switch len(sources) {
			case 0:
				match += " && ip4"
			case 1:
				match += " && ip4.src != " + sources[0]
			default:
				match += " && ip4.src != {" + strings.Join(sources, ", ") + "}"
			}
			out = append(out, fabricv1.PolicyRoute{
				Priority: netapi.RouterPolicyPriorityPeeringTransit,
				Match:    match,
				Action:   fabricv1.PolicyRouteActionDrop,
			})
		}
	}
	slices.SortFunc(out, func(a, b fabricv1.PolicyRoute) int { return cmp.Compare(a.Match, b.Match) })
	return out
}

// The intersection of two overlapping prefixes is the narrower one.
func returnSources(imports, returns []netip.Prefix) []string {
	sources := map[string]bool{}
	for _, a := range imports {
		for _, b := range returns {
			if a.Overlaps(b) {
				if a.Bits() > b.Bits() {
					b = a
				}
				sources[b.String()] = true
			}
		}
	}
	return slices.Sorted(maps.Keys(sources))
}

// A default route grants no consent to transit.
func namedIPv4(routes []string) []netip.Prefix {
	var named []netip.Prefix
	for _, v := range routes {
		if p, err := netip.ParsePrefix(v); err == nil && p.Addr().Is4() && p.Bits() != 0 {
			named = append(named, p)
		}
	}
	return named
}

// UnroutedSources returns the parts of the IPv4 ranges without an explicit
// return route. A default route does not grant consent to transit.
func UnroutedSources(ranges, taken []string) []string {
	named := namedIPv4(taken)
	var out []string
	var rest func(netip.Prefix)
	rest = func(p netip.Prefix) {
		if slices.ContainsFunc(named, func(t netip.Prefix) bool { return t.Bits() <= p.Bits() && t.Contains(p.Addr()) }) {
			return
		}
		if !slices.ContainsFunc(named, p.Overlaps) {
			out = append(out, p.String())
			return
		}
		upper := p.Addr().As4()
		upper[p.Bits()/8] |= 0x80 >> (p.Bits() % 8)
		rest(netip.PrefixFrom(p.Addr(), p.Bits()+1))
		rest(netip.PrefixFrom(netip.AddrFrom4(upper), p.Bits()+1))
	}
	for _, v := range ranges {
		if p, err := netip.ParsePrefix(v); err == nil && p.Addr().Is4() {
			rest(p.Masked())
		}
	}
	return out
}
