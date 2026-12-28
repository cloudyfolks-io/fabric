package edge

import (
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"

	handoff "github.com/cloudyfolks-io/fabric/pkg/handoff/route"
)

// Service reserves one classless externalTrafficPolicy=Local Service and
// the only permitted public listeners, TCP 80 and 443. Network is an
// isolated /24 split into a router link and one /30 per gateway.
type Service struct {
	IP        string `json:"ip"`
	Network   string `json:"network"`
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	UID       string `json:"uid"`
	Lease     string `json:"lease"`
	Interface string `json:"interface"`
	Device    string `json:"device"`
}

var dnsLabel = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)

func (s Service) validate(c Config, transit netip.Prefix) error {
	ip, err := netip.ParseAddr(s.IP)
	if err != nil || c.gateway(ip) == "" {
		return errors.New("handoff service must reserve a usable public pool address")
	}
	network, err := netip.ParsePrefix(s.Network)
	if err != nil || network.Bits() != 24 || network != network.Masked() || !netip.MustParsePrefix("100.64.0.0/10").Contains(network.Addr()) ||
		network.Overlaps(transit) || len(c.Chassis) > handoff.MaxListeners {
		return errors.New("handoff service requires an isolated CGNAT /24 and at most 63 gateways")
	}
	if !dnsLabel.MatchString(s.Name) || !dnsLabel.MatchString(s.Namespace) || !identifier.MatchString(s.UID) ||
		s.Lease != "kubevip-"+s.Name {
		return errors.New("invalid handoff Service identity")
	}
	for _, dev := range []string{s.Device, s.Interface} {
		if !identifier.MatchString(dev) || len(dev) > 15 || dev == "lo" || dev == "br-int" || dev == "br-"+c.Provider || s.Device == s.Interface {
			return errors.New("handoff service requires a dedicated veth and a distinct signal device")
		}
	}
	for i := -1; i < len(c.Chassis); i++ {
		if s.MAC(i) == c.DCMAC || s.MAC(i) == c.TransitMAC ||
			s.GatewayMAC(i) == c.DCMAC || s.GatewayMAC(i) == c.TransitMAC {
			return errors.New("handoff service MAC conflicts with edge")
		}
	}
	return nil
}

// Port returns the OVN iface-id of a listener. Index follows Config.Chassis.
func (s Service) Port(index int) string {
	return "fabric-vip-" + strings.ReplaceAll(s.IP, ".", "-") + "-" + strconv.Itoa(index+1)
}

// The first /30 (internal index -1) joins the edge and ingress routers.
func (s Service) host(index, offset int) string {
	p, err := netip.ParsePrefix(s.Network)
	if err != nil || !p.Addr().Is4() || p.Bits() != 24 || index < -1 || index >= handoff.MaxListeners {
		return ""
	}
	ip := p.Addr().As4()
	ip[3] = byte((index+1)*4 + offset) // #nosec G115 -- index in [-1,62], offset 1 or 2.
	return netip.AddrFrom4(ip).String()
}

// Address and Gateway describe the isolated /30 listener attachment.
func (s Service) Address(index int) string { return s.host(index, 2) }
func (s Service) Gateway(index int) string { return s.host(index, 1) }

// MAC and GatewayMAC are local to the corresponding isolated switch.
func (s Service) MAC(index int) string        { return fmt.Sprintf("02:00:90:00:%02x:02", index+1) }
func (s Service) GatewayMAC(index int) string { return fmt.Sprintf("02:00:90:00:%02x:01", index+1) }

func (c Config) serviceSwitch(index int) string {
	return handoff.ServiceSwitch(c.Name, index)
}

// The speaker is provenance only. Forwarding next hops and attachment
// addresses are always derived from the exact immutable registration.
type serviceBinding struct {
	Owner   string `json:"owner"`
	DC      string `json:"dc"`
	Speaker string `json:"speaker"`
}

func (b serviceBinding) valid(c Config) bool {
	if b == (serviceBinding{}) {
		return true
	}
	transit, err := netip.ParsePrefix(c.TransitCIDR)
	hop, hopErr := netip.ParseAddr(b.Speaker)
	return c.Service != nil && slices.Contains(c.Chassis, b.Owner) && slices.Contains(c.Chassis, b.DC) &&
		err == nil && hopErr == nil && usable(transit, hop) && hop != transit.Addr()
}

func (v *Snapshot) projectService(routes map[string]Advertisement, owners map[string]string) serviceBinding {
	c := v.cfg
	if c.Service == nil {
		return serviceBinding{}
	}
	ad := routes[c.Service.IP]
	next := serviceBinding{Owner: ad.Chassis, DC: owners[c.Name+"-dc"], Speaker: ad.NextHop}
	if !ad.Service || !next.valid(c) || v.serviceConflict(ad.NextHop) {
		return serviceBinding{}
	}
	return next
}

// BGP can collapse multiple local sources into one path. The Service
// reservation remains exclusive even when FRR still selects its speaker.
func (v *Snapshot) serviceConflict(speaker string) bool {
	s, c := v.state, v.cfg
	ip := c.Service.IP
	for _, n := range s[nat] {
		if n.one("external_ip") == ip {
			return true
		}
	}
	if s.conflictingAddress(ip, c.Name) {
		return true
	}
	for _, b := range s[lb] {
		for key := range b {
			if key == "vips:"+ip || strings.HasPrefix(key, "vips:"+ip+":") {
				return true
			}
		}
	}
	for _, r := range s[router] {
		if r.one("options:dynamic-routing") == "true" && r.one("options:dynamic-routing-vrf-id") == "198" {
			return true
		}
	}
	for _, port := range s[lrp] {
		for _, address := range port["networks"] {
			addr, _, _ := strings.Cut(address, "/")
			if v.plan.peers[port.one("name")] != "" && addr == speaker {
				return true
			}
		}
	}
	return false
}

// A conflicting host route, router address or proxy could claim the same
// public address. Only ignore records already verified as part of this edge.
func (s snapshot) conflictingAddress(ip, edgeName string) bool {
	for _, r := range s[route] {
		if r.one(ownerID) != edgeName && strings.TrimSuffix(r.one("ip_prefix"), "/32") == ip {
			return true
		}
	}
	for _, port := range s[lrp] {
		for _, address := range port["networks"] {
			if addr, _, _ := strings.Cut(address, "/"); addr == ip {
				return true
			}
		}
	}
	for _, table := range []string{lsp, ordinary} {
		for _, port := range s[table] {
			if port.one(ownerID) == edgeName {
				continue
			}
			for _, address := range strings.Fields(port.one("options:arp_proxy")) {
				if address == ip {
					return true
				}
				if prefix, err := netip.ParsePrefix(address); err == nil && prefix.Contains(netip.MustParseAddr(ip)) {
					return true
				}
			}
		}
	}
	return false
}

// ServiceOwner returns the verified projected service chassis. This is
// independent of the DC gateway. No report here authorizes a permit on
// its own; the caller must check fresh election and attachment evidence.
func (v *Snapshot) ServiceOwner() string { return v.serviceOwner }

func (v *Snapshot) verifiedServiceOwner() string {
	if v.cfg.Service == nil || v.plan.service.Owner == "" || v.serviceConflict(v.plan.service.Speaker) {
		return ""
	}
	return v.plan.service.Owner
}

func (v *Snapshot) confirm(current *Snapshot) (int64, error) {
	seq, err := current.barrier()
	if err == nil {
		v.serviceOwner = current.verifiedServiceOwner()
	}
	return seq, err
}
