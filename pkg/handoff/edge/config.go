// Package edge prepares and verifies an operator-owned OVN handoff.
// The VPC controllers retain ownership of their transit ports, routes and NAT.
// Prepare and Remove require a fenced window. Only the lease holder may Sync.
package edge

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"regexp"
	"strings"

	handoff "github.com/cloudyfolks-io/fabric/pkg/handoff/route"
)

// Config describes one handoff. The first pool provides the default next hop.
// Chassis are listed in descending priority order.
type Config struct {
	Name          string   `json:"name"`
	Provider      string   `json:"provider"`
	TransitSwitch string   `json:"transitSwitch"`
	DCSwitch      string   `json:"dcSwitch,omitempty"`
	TransitVLAN   int      `json:"transitVLAN"`
	ControlVLAN   int      `json:"-"` // Provided by the enclosing gateway configuration.
	DCVLAN        int      `json:"dcVLAN"`
	TransitCIDR   string   `json:"transitCIDR"`
	TransitMAC    string   `json:"transitMAC"`
	DCMAC         string   `json:"dcMAC"`
	Chassis       []string `json:"chassis"`
	Pools         []Pool   `json:"pools"`
	Service       *Service `json:"service,omitempty"`
}

type Pool struct {
	PresenceCIDR string `json:"presenceCIDR"`
	Gateway      string `json:"gateway"`
}

// A binding ties a public /32 to one existing VPC router port on the transit.
type binding struct {
	IP           string `json:"ip"`
	Router       string `json:"router"`
	Port         string `json:"port"`
	NextHop      string `json:"nextHop"`
	MAC          string `json:"mac"`
	LoadBalancer bool   `json:"loadBalancer,omitempty"`
	Peer         string `json:"peer"`
	PortForward  bool   `json:"portForward,omitempty"` // Direct VIPs sharing a centralized SNAT.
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
		!identifier.MatchString(c.TransitSwitch) || !identifier.MatchString(c.dc()) || c.dc() == c.TransitSwitch ||
		handoff.EdgeName(c.Name, c.dc()) || handoff.EdgeName(c.Name, c.TransitSwitch) {
		return errors.New("invalid or overlapping handoff names")
	}
	if c.TransitVLAN < 1 || c.TransitVLAN > 4094 || c.DCVLAN < 1 || c.DCVLAN > 4094 || c.TransitVLAN == c.DCVLAN {
		return errors.New("need distinct tagged transit and DC VLANs")
	}
	if c.ControlVLAN < 1 || c.ControlVLAN > 4094 || c.ControlVLAN == c.TransitVLAN || c.ControlVLAN == c.DCVLAN {
		return errors.New("missing or reused BGP control VLAN")
	}
	if len(c.Pools) == 0 || len(c.Chassis) < 2 || len(c.Chassis) > 32767 {
		return errors.New("handoff requires pools and at least two gateway chassis")
	}
	seen := map[string]bool{}
	for _, ch := range c.Chassis {
		if !identifier.MatchString(ch) || seen[ch] {
			return fmt.Errorf("invalid or duplicate gateway chassis %q", ch)
		}
		seen[ch] = true
	}

	transit, err := netip.ParsePrefix(c.TransitCIDR)
	cgnat := netip.MustParsePrefix("100.64.0.0/10")
	if err != nil || !usable(transit, transit.Addr()) || !cgnat.Contains(transit.Addr()) || transit.Bits() < cgnat.Bits() || !validMAC(c.TransitMAC) || !validMAC(c.DCMAC) || c.TransitMAC == c.DCMAC {
		return errors.New("invalid transit CIDR or edge MACs")
	}
	// Public sender eligibility must never include a private or CGNAT source.
	ranges := []netip.Prefix{cgnat, netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("172.16.0.0/12"), netip.MustParsePrefix("192.168.0.0/16")}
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
	}
	if c.Service != nil {
		return c.Service.validate(c, transit)
	}
	return nil
}

// Validate a projection independently of the current tenants. Persisted
// metadata must never introduce matches or next hops outside the handoff.
func (c Config) validateBindings(bindings []binding) error {
	transit, err := netip.ParsePrefix(c.TransitCIDR)
	if err != nil {
		return err
	}
	reserved := map[string]bool{}
	if c.Service != nil {
		// The reservation outlives withdrawal and conflicts. The service
		// can never be reinterpreted as a VPC advertisement.
		reserved[c.Service.IP] = true
	}
	ports := map[string]binding{}
	byHop := map[string]string{}
	byMAC := map[string]string{}
	byRouter := map[string]string{}
	for _, b := range bindings {
		ip, err := netip.ParseAddr(b.IP)
		hop, hopErr := netip.ParseAddr(b.NextHop)
		if b.LoadBalancer && b.PortForward {
			return fmt.Errorf("conflicting address roles for %s", b.IP)
		}
		if err != nil || reserved[b.IP] || c.gateway(ip) == "" {
			return fmt.Errorf("unusable or duplicate public IP %q", b.IP)
		}
		reserved[b.IP] = true
		if hopErr != nil || !usable(transit, hop) || hop == transit.Addr() || !validMAC(b.MAC) ||
			b.MAC == c.TransitMAC || b.MAC == c.DCMAC || !identifier.MatchString(b.Peer) || !identifier.MatchString(b.Port) || !identifier.MatchString(b.Router) ||
			b.Router == c.Name || b.Port == c.Name+"-transit" || b.Port == c.Name+"-dc" {
			return fmt.Errorf("invalid transit owner for %s", b.IP)
		}
		if prior, ok := ports[b.Port]; ok {
			if prior.Peer != b.Peer || prior.Router != b.Router || prior.MAC != b.MAC || prior.NextHop != b.NextHop {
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
		if p, err := netip.ParsePrefix(pool.PresenceCIDR); err == nil && usable(p, ip) && ip != p.Addr() && ip.String() != pool.Gateway {
			return pool.Gateway
		}
	}
	return ""
}

func (c Config) transitNetwork(ip string) string {
	_, bits, _ := strings.Cut(c.TransitCIDR, "/")
	return ip + "/" + bits
}
