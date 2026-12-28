// Package edge prepares and verifies an operator-owned, two-port OVN router.
// The VPC controllers retain ownership of their transit ports, routes and NAT.
// Run mutations only during a fenced maintenance window with those writers idle.
package edge

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"regexp"
	"strings"
)

// Config describes one handoff. The first pool provides the default next hop.
// Chassis are listed in descending priority order.
type Config struct {
	Name           string    `json:"name"`
	Provider       string    `json:"provider"`
	TransitSwitch  string    `json:"transitSwitch"`
	PreviousSwitch string    `json:"previousSwitch,omitempty"`
	DCSwitch       string    `json:"dcSwitch,omitempty"`
	TransitVLAN    int       `json:"transitVLAN"`
	DCVLAN         int       `json:"dcVLAN"`
	TransitCIDR    string    `json:"transitCIDR"`
	TransitMAC     string    `json:"transitMAC"`
	DCMAC          string    `json:"dcMAC"`
	Chassis        []string  `json:"chassis"`
	Pools          []Pool    `json:"pools"`
	Bindings       []Binding `json:"bindings"`
}

type Pool struct {
	PresenceCIDR string `json:"presenceCIDR"`
	Gateway      string `json:"gateway"`
}

// Binding ties a public /32 to one existing VPC router port on the transit.
type Binding struct {
	IP           string `json:"ip"`
	Router       string `json:"router"`
	Port         string `json:"port"`
	NextHop      string `json:"nextHop"`
	MAC          string `json:"mac"`
	LoadBalancer bool   `json:"loadBalancer,omitempty"`
}

func (c Config) dc() string {
	if c.DCSwitch == "" {
		return c.Name + "-dc"
	}
	return c.DCSwitch
}

// Identifiers also occur inside OVN match expressions, so restrict them even
// though command arguments are passed to exec without a shell.
var identifier = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_.-]{0,252}$`)

func validMAC(s string) bool {
	m, err := net.ParseMAC(s)
	return err == nil && len(m) == 6 && m[0]&1 == 0 && s == m.String() && s != "00:00:00:00:00:00"
}

func usable(p netip.Prefix, ip netip.Addr) bool {
	if !ip.Is4() || !ip.IsGlobalUnicast() || !p.Contains(ip) || p.Bits() < 1 || p.Bits() > 30 {
		return false
	}
	return ip != p.Masked().Addr() && p.Contains(ip.Next())
}

func (c Config) Validate() error {
	if c.Name == "wire" || !identifier.MatchString(c.Name) || !identifier.MatchString(c.Provider) ||
		!identifier.MatchString(c.TransitSwitch) || !identifier.MatchString(c.dc()) || c.dc() == c.TransitSwitch {
		return errors.New("invalid or overlapping handoff names")
	}
	if c.PreviousSwitch != "" && (!identifier.MatchString(c.PreviousSwitch) || c.PreviousSwitch == c.TransitSwitch || c.PreviousSwitch == c.dc()) {
		return errors.New("invalid or reused previous switch")
	}
	if c.TransitVLAN < 1 || c.TransitVLAN > 4094 || c.DCVLAN < 1 || c.DCVLAN > 4094 || c.TransitVLAN == c.DCVLAN {
		return errors.New("need distinct tagged transit and DC VLANs")
	}
	if len(c.Pools) == 0 || len(c.Bindings) == 0 || len(c.Chassis) < 2 || len(c.Chassis) > 32767 {
		return errors.New("handoff requires pools, address bindings and at least two gateway chassis")
	}
	seen := map[string]bool{}
	for _, ch := range c.Chassis {
		if !identifier.MatchString(ch) || seen[ch] {
			return fmt.Errorf("invalid or duplicate gateway chassis %q", ch)
		}
		seen[ch] = true
	}

	transit, err := netip.ParsePrefix(c.TransitCIDR)
	if err != nil || !usable(transit, transit.Addr()) || !validMAC(c.TransitMAC) || !validMAC(c.DCMAC) || c.TransitMAC == c.DCMAC {
		return errors.New("invalid transit CIDR or edge MACs")
	}
	reserved := map[string]bool{}
	ranges := []netip.Prefix{transit}
	for _, pool := range c.Pools {
		p, err := netip.ParsePrefix(pool.PresenceCIDR)
		gateway, gwErr := netip.ParseAddr(pool.Gateway)
		if err != nil || gwErr != nil || !usable(p, p.Addr()) || !usable(p, gateway) || p.Addr() == gateway {
			return fmt.Errorf("invalid pool presence or gateway for %q", pool.PresenceCIDR)
		}
		for _, other := range ranges {
			if p.Overlaps(other) {
				return fmt.Errorf("pool %s overlaps %s", p, other)
			}
		}
		ranges = append(ranges, p)
		reserved[pool.Gateway], reserved[p.Addr().String()] = true, true
	}

	ports := map[string]Binding{}
	byHop := map[string]string{}
	byMAC := map[string]string{}
	byRouter := map[string]string{}
	for _, b := range c.Bindings {
		ip, err := netip.ParseAddr(b.IP)
		hop, hopErr := netip.ParseAddr(b.NextHop)
		if err != nil || reserved[b.IP] || c.gateway(ip) == "" {
			return fmt.Errorf("unusable or duplicate public IP %q", b.IP)
		}
		reserved[b.IP] = true
		if hopErr != nil || !usable(transit, hop) || hop == transit.Addr() || !validMAC(b.MAC) ||
			b.MAC == c.TransitMAC || b.MAC == c.DCMAC || !identifier.MatchString(b.Port) || !identifier.MatchString(b.Router) ||
			b.Router == c.Name || b.Port == c.Name+"-transit" || b.Port == c.Name+"-dc" {
			return fmt.Errorf("invalid transit owner for %s", b.IP)
		}
		if prior, ok := ports[b.Port]; ok {
			if prior.Router != b.Router || prior.MAC != b.MAC || prior.NextHop != b.NextHop {
				return fmt.Errorf("inconsistent addresses for port %s", b.Port)
			}
		} else if byHop[b.NextHop] != "" || byMAC[b.MAC] != "" || byRouter[b.Router] != "" {
			return fmt.Errorf("ambiguous VPC transit owner for %s", b.IP)
		}
		ports[b.Port], byRouter[b.Router], byHop[b.NextHop], byMAC[b.MAC] = b, b.Port, b.Port, b.Port
	}
	return nil
}

func (c Config) gateway(ip netip.Addr) string {
	for _, pool := range c.Pools {
		if p, err := netip.ParsePrefix(pool.PresenceCIDR); err == nil && usable(p, ip) {
			return pool.Gateway
		}
	}
	return ""
}

func (c Config) transitNetwork(ip string) string {
	_, bits, _ := strings.Cut(c.TransitCIDR, "/")
	return ip + "/" + bits
}
