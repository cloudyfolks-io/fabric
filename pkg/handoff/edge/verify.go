package edge

import (
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strconv"
	"strings"
)

func equalSet(a, b []string) bool {
	return slices.Equal(slices.Sorted(slices.Values(a)), slices.Sorted(slices.Values(b)))
}

// Validate the existing VPC end of the binding without mutating its routes,
// NAT or gateway election order. Only the edge policy may pick a DC next hop.
func (c Config) checkBinding(s snapshot, b Binding) error {
	if c.PreviousSwitch != "" {
		prior := b.Router + "-" + c.PreviousSwitch
		if old, err := s.named(lrp, prior); err != nil || old != nil {
			return fmt.Errorf("legacy router port %s still present or ambiguous", prior)
		}
	}
	vpc, err := s.named(router, b.Router)
	if err != nil {
		return err
	}
	port, err := s.named(lrp, b.Port)
	if err != nil {
		return err
	}
	if vpc == nil || port == nil || vpc.one("enabled") == "false" || port.one("enabled") == "false" ||
		!s.attachedOnly(vpc, "ports", port.one("_uuid")) || port.one("mac") != b.MAC ||
		port.one("networks") != c.transitNetwork(b.NextHop) || len(port["peer"]) != 0 ||
		len(port["ha_chassis_group"]) != 0 || vpc.one("options:dynamic-routing") == "true" ||
		port.one("options:dynamic-routing") == "true" || port.one("options:dynamic-routing-redistribute") != "" {
		return fmt.Errorf("missing or unsafe VPC transit port %s on %s", b.Port, b.Router)
	}
	var candidates []string
	for _, id := range port["gateway_chassis"] {
		candidates = append(candidates, s[gateway][id].one("chassis_name"))
	}
	if !equalSet(candidates, c.Chassis) {
		return fmt.Errorf("incorrect candidate set on %s", b.Port)
	}

	defaults := 0
	hop, _, _ := strings.Cut(c.TransitCIDR, "/")
	for _, id := range vpc["static_routes"] {
		r := s[route][id]
		if r == nil {
			return fmt.Errorf("missing route on %s", b.Router)
		}
		prefix, parseErr := netip.ParsePrefix(r.one("ip_prefix"))
		if parseErr != nil || !prefix.Addr().Is4() || prefix.Bits() != 0 {
			continue
		}
		defaults++
		if r.one("nexthop") != hop || r.one("policy") == "src-ip" || r.one("route_table") != "" ||
			len(r["output_port"]) != 0 && r.one("output_port") != b.Port {
			return fmt.Errorf("unexpected default on %s", b.Router)
		}
	}
	if defaults != 1 {
		return fmt.Errorf("need one IPv4 default on %s, found %d", b.Router, defaults)
	}

	// The same owner may have multiple source prefixes on one SNAT, but a
	// floating IP must name one target. A distributed NAT could leave
	// through the workload chassis rather than the inspected gateway.
	seen := map[string]bool{}
	floating := false
	for id, n := range s[nat] {
		if n.one("external_ip") != b.IP {
			continue
		}
		address := n.one("logical_ip")
		if b.LoadBalancer || address == "" || seen[address] || !s.attachedOnly(vpc, "nat", id) ||
			n.one("gateway_port") != port.one("_uuid") || len(n["logical_port"])+len(n["external_mac"]) != 0 ||
			n.one("options:stateless") == "true" || (n.one("type") != "dnat_and_snat" && n.one("type") != "snat") {
			return fmt.Errorf("wrong NAT owner or gateway for %s", b.IP)
		}
		seen[address] = true
		floating = floating || n.one("type") == "dnat_and_snat"
	}
	if !b.LoadBalancer && (len(seen) == 0 || floating && len(seen) != 1) {
		return fmt.Errorf("missing or ambiguous NAT for %s on %s", b.IP, b.Port)
	}
	return s.listeners(vpc, b)
}

func (s snapshot) attachedOnly(vpc row, col, id string) bool {
	for uid, r := range s[router] {
		if slices.Contains(r[col], id) != (vpc.one("_uuid") == uid) {
			return false
		}
	}
	return true
}

// Only direct router listeners are supported. Group and shared switch
// attachments do not establish an exclusive outside-to-inside owner.
func (s snapshot) listeners(vpc row, b Binding) error {
	seen := map[string]bool{}
	for id, balancer := range s[lb] {
		for key := range balancer {
			vip, ok := strings.CutPrefix(key, "vips:")
			if !ok || (vip != b.IP && !strings.HasPrefix(vip, b.IP+":")) {
				continue
			}
			proto := balancer.one("protocol")
			if proto == "" {
				proto = "tcp"
			}
			listener := proto + "/" + vip
			if !b.LoadBalancer || seen[listener] || !s.attachedOnly(vpc, "load_balancer", id) {
				return fmt.Errorf("unexpected or shared public VIP %s", listener)
			}
			for _, table := range []string{ls, lbGroup} {
				for _, parent := range s[table] {
					if slices.Contains(parent["load_balancer"], id) {
						return fmt.Errorf("VIP %s also attached to %s", listener, table)
					}
				}
			}
			seen[listener] = true
		}
	}
	if b.LoadBalancer && len(seen) == 0 {
		return fmt.Errorf("missing listener for %s", b.IP)
	}
	return nil
}

// Check the complete switch port set, including the UUIDs of any ports
// outside the router/localnet types read by the query.
func (c Config) transit(s snapshot, sw row) (wire string, peers map[string]string, err error) {
	want := map[string]bool{}
	for _, b := range c.Bindings {
		want[b.Port] = true
	}
	if sw == nil || sw.one(ownerID) != "" || len(sw["load_balancer"])+len(sw["load_balancer_group"])+len(sw["forwarding_groups"]) != 0 {
		return "", nil, fmt.Errorf("missing or shared transit switch %s", c.TransitSwitch)
	}
	peers = map[string]string{}
	for _, id := range sw["ports"] {
		p := s[lsp][id]
		name := p.one("name")
		if !identifier.MatchString(name) || p.one("enabled") == "false" || len(p["parent_name"]) != 0 {
			return "", nil, fmt.Errorf("unknown or invalid port %s on %s", id, c.TransitSwitch)
		}
		if p.one(ownerID) == c.Name {
			if name != c.TransitSwitch+"-"+c.Name {
				return "", nil, fmt.Errorf("unexpected edge port %s on transit", name)
			}
			continue // checked against the exact desired graph below
		}
		if p.one("type") == "localnet" {
			tag := strconv.Itoa(c.TransitVLAN)
			if wire != "" || p.one("options:network_name") != c.Provider || p.one("tag") != tag ||
				p.one("tag_request") != tag || p.one("addresses") != "unknown" {
				return "", nil, fmt.Errorf("unexpected transit localnet %s", name)
			}
			wire = name
			continue
		}
		port := p.one("options:router-port")
		if p.one("type") != "router" || !want[port] || peers[port] != "" || p.one("addresses") != "router" ||
			p.one("options:arp_proxy") != "" || len(p["tag"])+len(p["tag_request"]) != 0 {
			return "", nil, fmt.Errorf("unauthorized transit peer %s", name)
		}
		peers[port] = name
	}
	if wire == "" || len(peers) != len(want) {
		return "", nil, errors.New("incomplete transit membership")
	}

	// No other logical switch may use the isolated VLANs or the selected
	// router ports via another patch connection.
	for _, p := range s[lsp] {
		name, port := p.one("name"), p.one("options:router-port")
		if p.one("type") == "localnet" && p.one("options:network_name") == c.Provider {
			for _, tag := range []string{p.one("tag"), p.one("tag_request")} {
				if tag == strconv.Itoa(c.TransitVLAN) && name != wire ||
					tag == strconv.Itoa(c.DCVLAN) && p.one(ownerID) != c.Name {
					return "", nil, fmt.Errorf("shared carrier on %s", name)
				}
			}
		}
		if want[port] && name != peers[port] || (port == c.Name+"-dc" || port == c.Name+"-transit") && p.one(ownerID) != c.Name {
			return "", nil, fmt.Errorf("unexpected router peer %s", name)
		}
	}
	for id, candidate := range s[ls] {
		if sw.one("_uuid") == id {
			continue
		}
		for _, ref := range candidate["ports"] {
			if slices.Contains(sw["ports"], ref) || s[lsp][ref].one(ownerID) == c.Name && candidate.one("name") != c.dc() {
				return "", nil, fmt.Errorf("shared handoff port on %s", candidate.one("name"))
			}
		}
	}
	return wire, peers, nil
}

func (p plan) verify(owner string, s snapshot, sw row, installed bool) error {
	// Resolve symbolic references using the table and owner of each row.
	ids := map[string]string{}
	for table, records := range s {
		for id, r := range records {
			if r.one(ownerID) != owner {
				continue
			}
			slot := r.one(partID)
			index, err := strconv.Atoi(strings.TrimPrefix(slot, "h"))
			if !installed || err != nil || index < 0 || index >= len(p.parts) ||
				p.parts[index].table != table || slot != "h"+strconv.Itoa(index) || ids["@"+slot] != "" {
				return fmt.Errorf("unexpected handoff part %q on %s", slot, table)
			}
			ids["@"+slot] = id
		}
	}
	if !installed {
		if len(sw["acls"]) != 0 {
			return errors.New("foreign ACLs on the transit switch")
		}
		return nil
	}
	for _, obj := range p.parts {
		slot := obj.fields.one(partID)
		actual := maps.Clone(s[obj.table][ids["@"+slot]])
		delete(actual, "_uuid")
		if obj.table == acl && actual.one("tier") == "0" {
			delete(actual, "tier")
		}
		if obj.table == route && actual.one("route_table") == "" {
			delete(actual, "route_table")
		}
		for column, vals := range obj.fields {
			want := slices.Clone(vals)
			for i, v := range vals {
				if id, ok := ids[v]; ok {
					want[i] = id
				}
			}
			if !equalSet(actual[column], want) {
				return fmt.Errorf("handoff %s part %s differs in %s", obj.table, slot, column)
			}
			delete(actual, column)
		}
		if len(actual) > 0 {
			return fmt.Errorf("handoff %s part %s has unexpected columns %v", obj.table, slot, slices.Sorted(maps.Keys(actual)))
		}
	}
	if !slices.Contains(sw["ports"], ids[p.transitPort]) {
		return errors.New("missing inside edge attachment")
	}
	var acls []string
	for _, ref := range p.transitACLs {
		acls = append(acls, ids[ref])
	}
	if !equalSet(sw["acls"], acls) {
		return errors.New("transit ACL membership changed")
	}
	return nil
}
