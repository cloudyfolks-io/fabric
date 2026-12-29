// Package collector reads a fresh, node-local FRR RIB for the OVN handoff.
// A path is only a candidate. Its public pool, NAT/LB ownership, gateway
// chassis and CGNAT next hop must also match OVN before publication.
package collector

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strconv"
	"time"
)

// Speakers and Receivers follow the gateway/chassis order. The control VLAN
// duplicates the transit prefix for next-hop validation, but shares no L2.
type Config struct {
	Speakers  []string `json:"speakers"`
	Receivers []string `json:"receivers"`
	LocalASN  uint32   `json:"localASN"`
	PeerASN   uint32   `json:"peerASN"`
}

// An empty Path stands for several competing paths. It never forwards.
type Path struct {
	NextHop string
	Peer    string
}

func (c Config) Validate(transitCIDR string, n int) error {
	if n < 1 || len(c.Speakers) != n || len(c.Receivers) != n {
		return errors.New("need one BGP speaker and receiver per gateway")
	}
	for _, asn := range []uint32{c.LocalASN, c.PeerASN} {
		if asn == 0 || asn == 23456 || asn == 65535 || asn == 4294967295 || c.LocalASN == c.PeerASN {
			return errors.New("need two distinct usable eBGP ASNs")
		}
	}
	prefix, err := netip.ParsePrefix(transitCIDR)
	if err != nil || !prefix.Addr().Is4() || prefix.Bits() < 1 || prefix.Bits() > 30 {
		return errors.New("invalid IPv4 control prefix")
	}
	seen := map[netip.Addr]bool{prefix.Addr(): true, prefix.Masked().Addr(): true}
	for _, nodes := range [][]string{c.Speakers, c.Receivers} {
		for _, ip := range nodes {
			a, err := netip.ParseAddr(ip)
			if err != nil || !a.Is4() || !a.IsGlobalUnicast() || !prefix.Contains(a) || !prefix.Contains(a.Next()) || seen[a] {
				return fmt.Errorf("invalid, reserved or duplicate BGP address %q", ip)
			}
			seen[a] = true
		}
	}
	return nil
}

type rib struct {
	RouterID     string
	LocalAS      uint32
	VRFName      string
	TableVersion *uint64
	Routes       map[string][]route
}

type route struct {
	Valid, Bestpath, Stale, Removed, Suppressed, Damped, History bool
	PathFrom, PeerID, Path, Network                              string
	Nexthops                                                     []struct {
		IP, AFI string
		Used    bool
	}
}

type summary struct {
	IPv4Unicast struct {
		RouterID     string
		AS           uint32
		VRFName      string
		TableVersion *uint64
		Peers        map[string]struct {
			LocalAS, RemoteAS uint32
			State             string
		}
	}
}

type session struct {
	Peer, Local, VRF, Status string
	Multihop                 bool
}

var errTableChanged = errors.New("BGP table changed during collector read")

// Read ties the RIB and session state to a single live bgpd connection.
// An empty table is valid. A collector unable to reach a strict majority of
// the configured speakers must not win the lease, even with its local peer up.
func (c Config) Read(ctx context.Context, dir string, index int) (map[string]Path, error) {
	if index < 0 || index >= len(c.Receivers) {
		return nil, errors.New("missing local BGP receiver")
	}
	ctx, cancel := context.WithTimeout(ctx, 750*time.Millisecond)
	defer cancel()
	bgp, err := openVTY(ctx, dir, "bgpd")
	if err != nil {
		return nil, err
	}
	defer bgp.Close()
	bfd, err := openVTY(ctx, dir, "bfdd")
	if err != nil {
		return nil, err
	}
	defer bfd.Close()

	// A normal advertisement or withdrawal can race these three commands.
	// Retry only a version mismatch, using fresh data and the same deadline.
	for range 3 {
		var r rib
		var sessions []session
		var s summary
		if err = bgp.show("show bgp ipv4 unicast json", &r); err != nil {
			return nil, err
		}
		if err = bfd.show("show bfd peers json", &sessions); err != nil {
			return nil, err
		}
		if err = bgp.show("show bgp summary json", &s); err != nil {
			return nil, err
		}
		paths, readErr := c.selectPaths(c.Receivers[index], r, s, sessions)
		if err = ctx.Err(); err != nil {
			return nil, err
		}
		if !errors.Is(readErr, errTableChanged) {
			return paths, readErr
		}
	}
	return nil, errTableChanged
}

func (c Config) selectPaths(local string, r rib, s summary, sessions []session) (map[string]Path, error) {
	u := s.IPv4Unicast
	if r.RouterID != local || u.RouterID != local || r.LocalAS != c.LocalASN || u.AS != c.LocalASN ||
		r.VRFName != "default" || u.VRFName != "default" || r.Routes == nil || sessions == nil ||
		r.TableVersion == nil || u.TableVersion == nil {
		return nil, errors.New("incomplete or unexpected local BGP table")
	}
	if *r.TableVersion != *u.TableVersion {
		return nil, errTableChanged
	}
	if len(u.Peers) != len(c.Speakers) {
		return nil, errors.New("unexpected BGP peer count")
	}
	up := make(map[string]bool, len(sessions))
	for _, se := range sessions {
		if _, found := up[se.Peer]; found {
			return nil, errors.New("ambiguous BFD session")
		}
		up[se.Peer] = se.Local == local && se.VRF == "default" && !se.Multihop && se.Status == "up"
	}
	healthy := 0
	for ip, peer := range u.Peers {
		if !slices.Contains(c.Speakers, ip) || peer.LocalAS != c.LocalASN || peer.RemoteAS != c.PeerASN {
			return nil, fmt.Errorf("missing or unexpected BGP neighbor %s", ip)
		}
		up[ip] = up[ip] && peer.State == "Established"
		if up[ip] {
			healthy++
		}
	}
	if healthy <= len(c.Speakers)/2 {
		return nil, fmt.Errorf("collector lacks a majority of healthy BGP and BFD sessions (%d of %d)", healthy, len(c.Speakers))
	}

	asPath := strconv.FormatUint(uint64(c.PeerASN), 10)
	paths := make(map[string]Path)
	for network, entries := range r.Routes {
		prefix, err := netip.ParsePrefix(network)
		if err != nil || !prefix.Addr().Is4() || !prefix.Addr().IsGlobalUnicast() || prefix.Bits() != 32 || len(entries) == 0 {
			continue
		}
		if len(entries) > 1 {
			paths[prefix.Addr().String()] = Path{}
			continue
		}
		path := entries[0]
		if _, found := u.Peers[path.PeerID]; !found || !up[path.PeerID] ||
			path.Network != network || path.PathFrom != "external" || path.Path != asPath ||
			!path.Valid || !path.Bestpath || path.Stale || path.Removed || path.Suppressed || path.Damped || path.History ||
			len(path.Nexthops) != 1 {
			continue
		}
		nh := path.Nexthops[0]
		ip, err := netip.ParseAddr(nh.IP)
		if err != nil || !ip.Is4() || !ip.IsGlobalUnicast() || nh.AFI != "ipv4" || !nh.Used {
			continue
		}
		paths[prefix.Addr().String()] = Path{NextHop: nh.IP, Peer: path.PeerID}
	}
	return paths, nil
}
