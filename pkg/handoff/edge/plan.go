package edge

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/netip"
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
	planKey = "external_ids:fabric_handoff_plan"
	wireKey = "external_ids:fabric_handoff_wire"
	peerKey = "external_ids:fabric_handoff_peer_"
)

type plan struct {
	parts       []part
	transitPort string
	transitACLs []string
}

func (p *plan) add(table, owner string, r row) string {
	id := "h" + strconv.Itoa(len(p.parts))
	r[ownerID], r[partID] = []string{owner}, []string{id}
	p.parts = append(p.parts, part{table, r})
	return "@" + id
}

func (c Config) build(wire string, peers map[string]string) plan {
	var p plan
	outer, inner := c.Name+"-dc", c.Name+"-transit"
	dcSwitch := c.dc()
	toEdge := c.TransitSwitch + "-" + c.Name

	var networks, candidates, ips, links, gateways []string
	for i, chassis := range c.Chassis {
		candidates = append(candidates, p.add(gateway, c.Name, row{
			"name": {outer + "_" + chassis}, "chassis_name": {chassis}, "priority": {strconv.Itoa(len(c.Chassis) - i)},
		}))
	}
	for _, pool := range c.Pools {
		networks = append(networks, pool.PresenceCIDR)
		links = append(links, netip.MustParsePrefix(pool.PresenceCIDR).Masked().String())
		gateways = append(gateways, pool.Gateway)
	}
	for _, b := range c.Bindings {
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
	proxy := p.add(lsp, c.Name, row{
		"name": {dcSwitch + "-" + c.Name}, "type": {"router"}, "addresses": {"router"}, "options:router-port": {outer},
		"options:arp_proxy": {c.DCMAC + " " + strings.Join(ips, " ")},
	})
	// Transit LSP names occur in the owned ACL matches. Store their
	// original values on our port so withdrawal can verify those ACLs
	// even after a tenant's controller removes its end of the link.
	// Every config field is a primitive value or a slice of them.
	manifest, _ := json.Marshal(c)
	attachment := row{
		"name": {toEdge}, "type": {"router"}, "addresses": {"router"}, "options:router-port": {inner},
		wireKey: {wire}, planKey: {fmt.Sprintf("%x", sha256.Sum256(manifest))},
	}
	for i, b := range c.Bindings {
		attachment[peerKey+strconv.Itoa(i)] = []string{peers[b.Port]}
	}
	p.transitPort = p.add(lsp, c.Name, attachment)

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
	for _, b := range c.Bindings {
		allow(fmt.Sprintf("(inport == %q || inport == %q) && eth.src == %s && eth.dst == %s && ip4.src == %s",
			peers[b.Port], wire, b.MAC, c.TransitMAC, b.IP))
		allow(fmt.Sprintf("(inport == %q || inport == %q) && eth.src == %s && eth.dst == %s && ip4.dst == %s",
			toEdge, wire, c.TransitMAC, b.MAC, b.IP))
		addRoute(b.IP+"/32", b.NextHop, inner)
		match := outbound + " && ip4.src == " + b.IP
		if gw := c.gateway(netip.MustParseAddr(b.IP)); gw != c.Pools[0].Gateway {
			addPolicy("2000", match, "reroute", gw)
		} else {
			addPolicy("2000", match, "allow", "")
		}
		addPolicy("2000", inbound+" && ip4.dst == "+b.IP, "allow", "")
	}
	group := "{" + strings.Join(ips, ", ") + "}"
	addPolicy("2000", fmt.Sprintf("inport == %q && outport == %q && ip4.src == %s && ip4.dst == %s", inner, inner, group, group), "allow", "")
	addPolicy("1000", "ip", "drop", "")
	allow("arp")
	p.transitACLs = append(p.transitACLs, addACL("1000", "1", "drop"))
	dcACL := addACL("1000", "!(arp || ip4)", "drop")
	p.add(ls, c.Name, row{"name": {dcSwitch}, "ports": {uplink, proxy}, "acls": {dcACL}})
	p.add(router, c.Name, row{"name": {c.Name}, "ports": {inside, outside}, "static_routes": routes, "policies": policies})
	return p
}
