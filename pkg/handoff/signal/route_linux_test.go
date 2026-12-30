package signal

import (
	"errors"
	"net"
	"testing"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

func TestLocalClaim(t *testing.T) {
	const nic = "vip198"
	link := &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Index: 9, Name: nic, Flags: net.FlagUp}}
	anchor := []netlink.Addr{{IPNet: &net.IPNet{IP: net.IPv4(169, 254, 198, 1), Mask: net.CIDRMask(32, 32)}, Scope: unix.RT_SCOPE_HOST}}
	proper := netlink.Route{Table: 198, LinkIndex: 9, Protocol: 248, Type: unix.RTN_UNICAST}
	if ok, err := localClaim(link, nic, anchor, nil); ok || err != nil {
		t.Fatalf("healthy standby: present %v error %v", ok, err)
	}
	if ok, err := localClaim(link, nic, anchor, []netlink.Route{proper}); !ok || err != nil {
		t.Fatalf("healthy owner: present %v error %v", ok, err)
	}
	if ok, err := localClaim(link, nic, anchor, []netlink.Route{proper, proper}); ok || !errors.Is(err, ErrConflict) {
		t.Fatal("duplicate advertisements accepted")
	}
	for name, mutate := range map[string]func(*netlink.Route){
		"wrong-table":     func(r *netlink.Route) { r.Table++ },
		"wrong-protocol":  func(r *netlink.Route) { r.Protocol++ },
		"local":           func(r *netlink.Route) { r.Type = unix.RTN_LOCAL },
		"wrong-interface": func(r *netlink.Route) { r.LinkIndex++ },
		"gateway":         func(r *netlink.Route) { r.Gw = net.IPv4(192, 0, 2, 1) },
		"multipath":       func(r *netlink.Route) { r.MultiPath = []*netlink.NexthopInfo{{LinkIndex: 9}} },
		"nexthop":         func(r *netlink.Route) { r.NHID = 5 },
		"down":            func(r *netlink.Route) { r.Flags = unix.RTNH_F_LINKDOWN },
	} {
		t.Run(name, func(t *testing.T) {
			bad := proper
			mutate(&bad)
			if ok, err := localClaim(link, nic, anchor, []netlink.Route{bad}); ok || !errors.Is(err, ErrConflict) {
				t.Fatal("unexpected route accepted")
			}
		})
	}
	for _, addrs := range [][]netlink.Addr{nil, {{}}, {anchor[0], anchor[0]}, {{IPNet: anchor[0].IPNet}}, {{IPNet: &net.IPNet{IP: net.IPv4(192, 0, 2, 2), Mask: net.CIDRMask(32, 32)}, Scope: unix.RT_SCOPE_HOST}}, {{IPNet: &net.IPNet{IP: net.IPv4(169, 254, 198, 1), Mask: net.CIDRMask(24, 32)}, Scope: unix.RT_SCOPE_HOST}}} {
		if ok, err := localClaim(link, nic, addrs, nil); ok || err == nil || errors.Is(err, ErrConflict) {
			t.Fatal("unsafe or missing signal anchor")
		}
		// Such as the address itself on the dummy.
		if ok, err := localClaim(link, nic, addrs, []netlink.Route{{Table: unix.RT_TABLE_LOCAL, LinkIndex: 9, Type: unix.RTN_LOCAL}}); ok || !errors.Is(err, ErrConflict) {
			t.Fatal("an unsafe dummy hides the claim of its host")
		}
	}
	if ok, err := localClaim(&netlink.Veth{LinkAttrs: link.LinkAttrs}, nic, anchor, nil); ok || err == nil {
		t.Fatal("physical attachment accepted as dummy")
	}
	link.MasterIndex = 99
	if ok, err := localClaim(link, nic, anchor, nil); ok || err == nil {
		t.Fatal("enslaved dummy accepted")
	}
	link.MasterIndex, link.Flags = 0, 0
	if ok, err := localClaim(link, nic, anchor, nil); ok || err == nil {
		t.Fatal("down dummy accepted")
	}
	if _, err := localClaim(link, nic, anchor, []netlink.Route{proper}); !errors.Is(err, ErrConflict) {
		t.Fatal("a down dummy hides the claim of its host")
	}
}

// The route may be on any other device.
func TestClaimWithoutDummy(t *testing.T) {
	const missing = "novip198"
	if ok, err := Local("192.0.2.77", missing); ok || err == nil || errors.Is(err, ErrConflict) {
		t.Fatalf("host without any claim: present %v error %v", ok, err)
	}
	lo, err := netlink.LinkByName("lo")
	if err != nil {
		t.Fatal(err)
	}
	route := &netlink.Route{LinkIndex: lo.Attrs().Index, Table: 77, Dst: &net.IPNet{IP: net.IPv4(192, 0, 2, 77), Mask: net.CIDRMask(32, 32)}}
	if err := netlink.RouteAdd(route); errors.Is(err, unix.EPERM) {
		t.Skip("needs its own network namespace and CAP_NET_ADMIN")
	} else if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = netlink.RouteDel(route) }()
	if ok, err := Local("192.0.2.77", missing); ok || !errors.Is(err, ErrConflict) {
		t.Fatalf("a missing dummy hides the claim of its host: present %v error %v", ok, err)
	}
}
