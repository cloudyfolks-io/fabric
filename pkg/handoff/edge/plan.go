package edge

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/netip"
	"slices"
	"strconv"
	"strings"
)

// A plan has the same representation for creation and verification. Every
// reference points to an earlier part of the same transaction. Only the
// existing transit switch is updated, the edge itself owns all other rows.
type part struct {
	table  string
	fields row
}

const (
	planKey      = "external_ids:fabric_handoff_plan"
	wireKey      = "external_ids:fabric_handoff_wire"
	bindingsKey  = "external_ids:fabric_handoff_bindings"
	revisionKey  = "external_ids:fabric_handoff_revision"
	writerKey    = "external_ids:fabric_handoff_writer"
	preferredKey = "external_ids:fabric_handoff_preferred"
	serviceKey   = "external_ids:fabric_handoff_service"
)

type projection struct {
	bindings                    []binding
	service                     serviceBinding
	writer, revision, preferred string
}

type plan struct {
	projection
	wire              string
	peers             map[string]string
	dynamicStart      int
	attachment, proxy row
	parts             []part
	transitPort       string
	transitACLs       []string
}

func (p *plan) add(table, owner string, r row) string {
	id := "h" + strconv.Itoa(len(p.parts))
	r[ownerID], r[partID] = []string{owner}, []string{id}
	p.parts = append(p.parts, part{table, r})
	return "@" + id
}

func (c Config) build(wire string, active projection) plan {
	if active.preferred == "" {
		active.preferred = c.Chassis[0]
	}
	p := plan{projection: active, wire: wire}
	outer, inner := c.Name+"-dc", c.Name+"-transit"
	dcSwitch := c.dc()
	toEdge := c.TransitSwitch + "-" + c.Name

	var networks, candidates, ips, links, gateways []string
	// Keep each chassis in its original graph slot. Change only priorities
	// when moving one candidate ahead of the others.
	preferred := slices.Index(c.Chassis, active.preferred)
	for i, chassis := range c.Chassis {
		rank := i
		if i == preferred {
			rank = 0
		} else if i < preferred {
			rank++
		}
		candidates = append(candidates, p.add(gateway, c.Name, row{
			"name": {outer + "_" + chassis}, "chassis_name": {chassis}, "priority": {strconv.Itoa(len(c.Chassis) - rank)},
		}))
	}
	for _, pool := range c.Pools {
		networks = append(networks, pool.PresenceCIDR)
		links = append(links, netip.MustParsePrefix(pool.PresenceCIDR).Masked().String())
		gateways = append(gateways, pool.Gateway)
	}
	for _, b := range active.bindings {
		ips = append(ips, b.IP)
	}

	outside := p.add(lrp, c.Name, row{
		"name": {outer}, "networks": networks, "mac": {c.DCMAC}, "gateway_chassis": candidates,
	})
	inside := p.add(lrp, c.Name, row{
		"name": {inner}, "networks": {c.TransitCIDR}, "mac": {c.TransitMAC}, "options:reside-on-redirect-chassis": {"true"},
	})
	uplink := p.add(lsp, c.Name, row{
		"name": {dcSwitch + "-wire"}, "type": {"localnet"}, "addresses": {"unknown"}, "options:network_name": {c.Provider},
		"tag": {strconv.Itoa(c.DCVLAN)}, "tag_request": {strconv.Itoa(c.DCVLAN)},
	})
	p.proxy = row{
		"name": {dcSwitch + "-" + c.Name}, "type": {"router"}, "addresses": {"router"}, "options:router-port": {outer},
	}
	// Keep the service out of the tenant source and transit hairpin set.
	proxied := ips
	if active.service.Owner != "" {
		proxied = append(slices.Clone(ips), c.Service.IP)
	}
	if len(proxied) > 0 {
		p.proxy["options:arp_proxy"] = []string{c.DCMAC + " " + strings.Join(proxied, " ")}
	}
	proxy := p.add(lsp, c.Name, p.proxy)
	// Transit LSP names occur in the owned ACL matches. Store their
	// original values on our port so withdrawal can verify those ACLs
	// even after a tenant's controller removes its end of the link.
	// Every config field is a primitive value or a slice of them.
	manifest, _ := json.Marshal(struct {
		Config
		Control int
	}{c, c.ControlVLAN})
	bindings, _ := json.Marshal(active.bindings)
	p.attachment = row{
		"name": {toEdge}, "type": {"router"}, "addresses": {"router"}, "options:router-port": {inner},
		preferredKey: {active.preferred}, revisionKey: {active.revision}, writerKey: {active.writer}, bindingsKey: {string(bindings)},
		wireKey: {wire}, planKey: {fmt.Sprintf("%x", sha256.Sum256(manifest))},
	}
	if c.Service != nil {
		encoded, _ := json.Marshal(active.service)
		p.attachment[serviceKey] = []string{string(encoded)}
	}
	p.transitPort = p.add(lsp, c.Name, p.attachment)

	var routes, policies []string
	addRoute := func(prefix, hop, port string) {
		routes = append(routes, p.add(route, c.Name, row{
			"ip_prefix": {prefix}, "nexthop": {hop}, "output_port": {port},
		}))
	}
	addPolicy := func(priority, match, action, next string) {
		r := row{"priority": {priority}, "match": {match}, "action": {action}}
		if next != "" {
			r["nexthops"] = []string{next}
		}
		policies = append(policies, p.add(policy, c.Name, r))
	}
	addACL := func(priority, match, action string) string {
		return p.add(acl, c.Name, row{
			"direction": {"from-lport"}, "priority": {priority}, "match": {match}, "action": {action},
		})
	}
	allow := func(match string) {
		p.transitACLs = append(p.transitACLs, addACL("2000", match, "allow-stateless"))
	}

	dcACL := addACL("1000", "!(arp || ip4)", "drop")
	p.add(ls, c.Name, row{"name": {dcSwitch}, "ports": {uplink, proxy}, "acls": {dcACL}})
	edgePorts := []string{inside, outside}
	var ingressPorts []string
	if c.Service != nil {
		leg, ports := c.attachService(&p)
		edgePorts = append(edgePorts, leg)
		ingressPorts = ports
	}
	p.dynamicStart = len(p.parts)

	// Physical inter-gateway traffic enters via the localnet. Validate the
	// source MAC and translated /32 before the router replaces the L2 header.
	outbound := fmt.Sprintf("inport == %q && outport == %q", inner, outer)
	inbound := fmt.Sprintf("inport == %q && outport == %q", outer, inner)
	// Connected DC prefixes must not become a fallback for an absent
	// public /32 or an ingress path for spoofed local sources. The DC
	// next hops themselves can send traffic such as ICMP errors. A
	// published peer uses the inner /32 path and never exits to DC.
	for _, direction := range []struct{ path, addr string }{{outbound, "ip4.dst"}, {inbound, "ip4.src"}} {
		match := fmt.Sprintf("%s && %s == {%s} && %s != {%s}", direction.path, direction.addr, strings.Join(links, ", "), direction.addr, strings.Join(gateways, ", "))
		addPolicy("2100", match, "drop", "")
	}
	addRoute("0.0.0.0/0", c.Pools[0].Gateway, outer)
	for _, b := range active.bindings {
		allow(fmt.Sprintf("(inport == %q || inport == %q) && eth.src == %s && eth.dst == %s && ip4.src == %s",
			b.Peer, wire, b.MAC, c.TransitMAC, b.IP))
		// The edge has no redirect binding on this switch. With a chassis
		// MAC mapping OVN sends its frames to the wire with the MAC of the
		// host, and the receiver replaces that with the MAC of any router
		// here. The sending gateway has already checked the real source.
		allow(fmt.Sprintf("((inport == %q && eth.src == %s) || inport == %q) && eth.dst == %s && ip4.dst == %s",
			toEdge, c.TransitMAC, wire, b.MAC, b.IP))
		addRoute(b.IP+"/32", b.NextHop, inner)
		match := outbound + " && ip4.src == " + b.IP
		if gw := c.gateway(netip.MustParseAddr(b.IP)); gw != c.Pools[0].Gateway {
			addPolicy("2000", match, "reroute", gw)
		} else {
			addPolicy("2000", match, "allow", "")
		}
		addPolicy("2000", inbound+" && ip4.dst == "+b.IP, "allow", "")
	}
	if len(ips) > 0 {
		group := "{" + strings.Join(ips, ", ") + "}"
		addPolicy("2000", fmt.Sprintf("inport == %q && outport == %q && ip4.src == %s && ip4.dst == %s", inner, inner, group, group), "allow", "")
	}
	if c.Service != nil {
		c.routeService(&p, ingressPorts, links, ips, addRoute, addPolicy)
	}
	addPolicy("1000", "ip", "drop", "")
	allow("arp")
	p.transitACLs = append(p.transitACLs, addACL("1000", "1", "drop"))
	p.add(router, c.Name, row{"name": {c.Name}, "ports": edgePorts, "static_routes": routes, "policies": policies})
	return p
}
