package signal

import (
	"errors"
	"fmt"
	"net"
	"net/netip"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

// Local verifies a kube-vip v0.8.9 table advertisement on a host. An absent
// route on a healthy signaling interface is distinguishable from a failed
// observation or an unsafe route. No address or route is ever modified.
func Local(ip, device string) (bool, error) {
	addr, err := netip.ParseAddr(ip)
	if err != nil || !addr.Is4() || !addr.IsGlobalUnicast() || device == "" {
		return false, errors.New("invalid public route observation")
	}
	// The explicit unspecified table is essential. Omitting RT_FILTER_TABLE
	// silently restricts the netlink library to the main table. A second
	// exact prefix can be collapsed into a single path by the BGP speaker.
	want := &net.IPNet{IP: addr.AsSlice(), Mask: net.CIDRMask(32, 32)}
	routes, err := netlink.RouteListFiltered(netlink.FAMILY_V4,
		&netlink.Route{Dst: want, Table: unix.RT_TABLE_UNSPEC}, netlink.RT_FILTER_TABLE|netlink.RT_FILTER_DST)
	if err != nil {
		// An interrupted dump still returns what it found.
		return false, claimed(routes, fmt.Errorf("list public routes: %w", err))
	}
	link, err := netlink.LinkByName(device)
	if err != nil {
		return false, claimed(routes, fmt.Errorf("lookup kube-vip dummy: %w", err))
	}
	addresses, err := netlink.AddrList(link, netlink.FAMILY_V4)
	if err != nil {
		return false, claimed(routes, fmt.Errorf("list kube-vip dummy addresses: %w", err))
	}
	return localClaim(link, device, addresses, routes)
}

// FRR 10.7 removes a kernel route via an unnumbered interface from
// its RIB on an unrelated link-down event. Require a host-only link-local
// anchor on the dummy. It cannot be the public VIP or a connected network.
func signalAddress(addresses []netlink.Addr) bool {
	if len(addresses) != 1 || addresses[0].IPNet == nil {
		return false
	}
	a := addresses[0]
	bits, size := a.Mask.Size()
	return a.IP.To4() != nil && a.IP.IsLinkLocalUnicast() && bits == 32 && size == 32 && a.Scope == unix.RT_SCOPE_HOST && a.Peer == nil
}

// claimed adds that this host still holds the address in some way. Only a host
// without any route for it may be treated as absent.
func claimed(routes []netlink.Route, err error) error {
	if len(routes) == 0 {
		return err
	}
	return fmt.Errorf("%w: %w", ErrConflict, err)
}

func localClaim(link netlink.Link, device string, addresses []netlink.Addr, routes []netlink.Route) (bool, error) {
	a := link.Attrs()
	if link.Type() != "dummy" || a.Name != device || a.Index <= 0 || a.MasterIndex != 0 ||
		a.Flags&net.FlagUp == 0 || !signalAddress(addresses) {
		return false, claimed(routes, errors.New("kube-vip signal requires an up, standalone dummy with a host-scope IPv4 link-local /32"))
	}
	switch len(routes) {
	case 0:
		return false, nil
	case 1:
		r := &routes[0]
		if r.Table != 198 || r.Protocol != 248 || r.Type != unix.RTN_UNICAST || r.Scope != netlink.SCOPE_UNIVERSE ||
			r.LinkIndex != a.Index || r.ILinkIndex != 0 || r.Flags != 0 || r.Tos != 0 || r.NHID != 0 ||
			r.Gw != nil || r.Src != nil || r.Via != nil || r.Encap != nil || r.NewDst != nil || len(r.MultiPath) != 0 {
			return false, fmt.Errorf("%w: unexpected public route table, origin, type or next hop", ErrConflict)
		}
		return true, nil
	default:
		return false, fmt.Errorf("%w: multiple local routes for the public Service", ErrConflict)
	}
}
