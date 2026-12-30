package edge

import (
	"fmt"
	"net/netip"
	"slices"
	"strings"

	handoff "github.com/cloudyfolks-io/fabric/pkg/handoff/route"
)

// No physical provider or shared network participates in the service link.
// A distinct switch per listener also keeps an inactive attachment out of
// the active listener's L2 domain.
func (c Config) attachService(p *plan) (string, []string) {
	s := c.Service
	link := c.serviceSwitch(-1)
	leg := func(port, mac, ip string) (string, string) {
		fields := row{"name": {port}, "mac": {mac}, "networks": {ip + "/30"}}
		// The distributed edge faces a centralized peer. The edge-side MAC
		// must be reachable only on the gateway that owns the DC redirect.
		if port == link+"-edge" {
			fields["options:reside-on-redirect-chassis"] = []string{"true"}
		}
		id := p.add(lrp, c.Name, fields)
		lspID := p.add(lsp, c.Name, row{
			"name": {port + "-patch"}, "type": {"router"},
			"addresses": {"router"}, "options:router-port": {port},
		})
		return id, lspID
	}
	outside, edgePatch := leg(link+"-edge", s.GatewayMAC(-1), s.Gateway(-1))
	inside, servicePatch := leg(link+"-ingress", s.MAC(-1), s.Address(-1))
	p.add(ls, c.Name, row{"name": {link}, "ports": {edgePatch, servicePatch}})

	ports := []string{inside}
	for i, chassis := range c.Chassis {
		sw, name := c.serviceSwitch(i), s.Port(i)
		id, patch := leg(sw+"-gateway", s.GatewayMAC(i), s.Gateway(i))
		ports = append(ports, id)
		address := s.MAC(i) + " " + s.Address(i)
		endpoint := p.add(lsp, c.Name, row{
			"name": {name}, "type": {""}, "addresses": {address}, "port_security": {address + " " + s.IP},
			"options:requested-chassis": {chassis},
		})
		rule := func(dir, priority, match, action string) string {
			return p.add(acl, c.Name, row{
				"direction": {dir}, "priority": {priority}, "match": {match}, "action": {action},
			})
		}
		to := fmt.Sprintf("outport == %q && ", name)
		from := fmt.Sprintf("inport == %q && ", name)
		acls := []string{
			rule("to-lport", "2050", to+"ip4.dst == "+s.IP+" && tcp.dst == {80,443}", "allow-related"),
			rule("to-lport", "1000", to+"ip", "drop"),
			rule("from-lport", "1000", from+"ip", "drop"),
		}
		p.add(ls, c.Name, row{"name": {sw}, "ports": {patch, endpoint}, "acls": acls})
	}
	return outside, ports
}

func (c Config) serviceRouterPort(name string) bool {
	if c.Service == nil || name == "" {
		return false
	}
	link := c.serviceSwitch(-1)
	if name == link+"-edge" || name == link+"-ingress" {
		return true
	}
	for i := range c.Chassis {
		if name == c.serviceSwitch(i)+"-gateway" {
			return true
		}
	}
	return false
}

// Pin the ingress router to the actual redirect chassis. A distributed
// listener leg can emit replies on another chassis, moving the transit
// gateway MAC on the physical switch. Only the elected listener has a
// route. A withdrawn VIP must never fall back to the connected DC pool.
func (c Config) routeService(p *plan, ports, pools, tenants []string, addRoute func(string, string, string), addPolicy func(string, string, string, string)) {
	s := c.Service
	link := c.serviceSwitch(-1)
	edgeLeg, ingressLeg := link+"-edge", link+"-ingress"
	anchor := p.preferred
	routes := []string{p.add(route, c.Name, row{"ip_prefix": {"0.0.0.0/0"}, "nexthop": {s.Gateway(-1)}, "output_port": {ingressLeg}})}
	policies := []string{p.add(policy, c.Name, row{"priority": {"1000"}, "match": {"ip"}, "action": {"drop"}})}
	addPolicy("2100", "ip4.dst == "+s.IP+" || ip4.src == "+s.IP, "drop", "")
	if p.service.Owner != "" {
		anchor = p.service.DC
		idx := slices.Index(c.Chassis, p.service.Owner)
		target := c.serviceSwitch(idx) + "-gateway"
		routes = append(routes, p.add(route, c.Name, row{"ip_prefix": {s.IP + "/32"}, "nexthop": {s.Address(idx)}, "output_port": {target}}))
		addRoute(s.IP+"/32", s.Address(-1), edgeLeg)
		request := "ip4.dst == " + s.IP + " && tcp.dst == {80,443}"
		reply := "ip4.src == " + s.IP + " && tcp.src == {80,443}"
		path := func(in, out string) string { return fmt.Sprintf("inport == %q && outport == %q && ", in, out) }
		for _, match := range []string{path(ingressLeg, target) + request, path(target, ingressLeg) + reply} {
			policies = append(policies, p.add(policy, c.Name, row{"priority": {"2200"}, "match": {match}, "action": {"allow"}}))
		}

		dc, transit := c.Name+"-dc", c.Name+"-transit"
		outside := " != {" + strings.Join(pools, ", ") + "} && "
		addPolicy("2200", path(dc, edgeLeg)+"ip4.src"+outside+request, "allow", "")
		ret := path(edgeLeg, dc) + "ip4.dst" + outside + reply
		if gw := c.gateway(netip.MustParseAddr(s.IP)); gw != c.Pools[0].Gateway {
			addPolicy("2200", ret, "reroute", gw)
		} else {
			addPolicy("2200", ret, "allow", "")
		}
		if len(tenants) > 0 {
			members := " == {" + strings.Join(tenants, ", ") + "} && "
			addPolicy("2200", path(transit, edgeLeg)+"ip4.src"+members+request, "allow", "")
			addPolicy("2200", path(edgeLeg, transit)+"ip4.dst"+members+reply, "allow", "")
		}
	}
	p.add(router, c.Name, row{
		"name": {handoff.ServiceRouter(c.Name)}, "options:chassis": {anchor},
		"ports": ports, "static_routes": routes, "policies": policies,
	})
}
