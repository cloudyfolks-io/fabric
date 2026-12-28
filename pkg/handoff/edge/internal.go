package edge

import (
	"fmt"
	"net/netip"
	"regexp"
	"slices"
	"strings"
)

// internalSwitch accepts one ordinary tenant LAN. A missing port isn't
// evidence of an ordinary workload. Check its attachment against the type=""
// projection, so localnet, localport, external and unknown ports fail closed.
func (s snapshot) internalSwitch(vpc, sw row) row {
	if sw.one("_uuid") == "" || sw.one(ownerID) != "" || len(sw["forwarding_groups"]) != 0 {
		return nil
	}
	members := make(map[string]bool, len(sw["ports"]))
	var patch row
	for _, id := range sw["ports"] {
		members[id] = true
		p := s[lsp][id]
		if work := s[ordinary][id]; p == nil && work != nil {
			if len(work["tag"])+len(work["tag_request"])+len(work["parent_name"]) != 0 ||
				work.one("options:arp_proxy") != "" || work.one("options:router-port") != "" {
				return nil
			}
			continue
		}
		if patch != nil || p == nil || p.one("type") != "router" || p.one("addresses") != "router" ||
			p.one("enabled") == "false" || p.one(ownerID) != "" || p.one("options:arp_proxy") != "" ||
			len(p["tag"])+len(p["tag_request"])+len(p["parent_name"]) != 0 {
			return nil
		}
		patch = p
	}
	name := patch.one("options:router-port")
	if name == "" || patch.one("_uuid") == "" {
		return nil
	}
	port, err := s.named(lrp, name)
	if err != nil || port == nil || port.one("_uuid") == "" || port.one("enabled") == "false" ||
		len(port["gateway_chassis"])+len(port["ha_chassis_group"])+len(port["peer"]) != 0 ||
		!slices.Contains(strings.Split(port.one("options:dynamic-routing-redistribute"), ","), "lb") ||
		!s.attachedOnly(vpc, "ports", port.one("_uuid")) {
		return nil
	}
	for id, p := range s[lsp] {
		if id != patch.one("_uuid") && p.one("options:router-port") == name {
			return nil
		}
	}
	for id, other := range s[ls] {
		if id == sw.one("_uuid") {
			continue
		}
		for _, ref := range other["ports"] {
			if members[ref] {
				return nil
			}
		}
	}
	return port
}

var serviceUID = regexp.MustCompile("^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$")

// Every destination must be a host on a directly attached internal LAN.
// Never infer that a backend reachable via the default belongs to this VPC.
func localBackends(backends string, lans []netip.Prefix, target int32) bool {
	seen := map[netip.AddrPort]bool{}
	for raw := range strings.SplitSeq(backends, ",") {
		dst, err := netip.ParseAddrPort(raw)
		if err != nil || target <= 0 || int32(dst.Port()) != target || dst.String() != raw || seen[dst] {
			return false
		}
		seen[dst] = true
		matches := 0
		for _, lan := range lans {
			if lan.Addr() == dst.Addr() {
				return false
			}
			if usable(lan, dst.Addr()) {
				matches++
			}
		}
		if matches != 1 {
			return false
		}
	}
	return len(seen) != 0
}

func (s snapshot) listenerLANs(vpc row, id string) ([]netip.Prefix, error) {
	var lans []netip.Prefix
	for _, sw := range s[ls] {
		if !slices.Contains(sw["load_balancer"], id) {
			continue
		}
		port := s.internalSwitch(vpc, sw)
		if len(port["networks"]) == 0 {
			return nil, fmt.Errorf("unsafe switch on listener %s", id)
		}
		for _, network := range port["networks"] {
			lan, err := netip.ParsePrefix(network)
			if err != nil || !lan.Addr().Is4() || !usable(lan, lan.Addr()) {
				return nil, fmt.Errorf("invalid internal LAN on listener %s", id)
			}
			lans = append(lans, lan)
		}
	}
	return lans, nil
}

// Match one recorded legacy Service (namespace, name and UID), including
// the exact backend set. A port forward or a migrated program never uses
// the shared switch exception. See pkg/ovs/ovn-nb-load_balancer_owner.go.
func recordedService(balancer row, vip string) bool {
	prefix := "external_ids:fabric.cloudyfolks.io/vip-owner/" + vip + "/"
	for key := range balancer {
		if strings.HasPrefix(key, prefix) {
			return true
		}
	}
	return false
}

func frontendOwner(balancer row, vip string) (string, bool) {
	if _, ok := balancer["external_ids:network.cloudyfolks.io/owner"]; ok {
		return "", false
	}
	addr, err := netip.ParseAddrPort(vip)
	if err != nil || addr.Port() == 0 || addr.String() != vip {
		return "", false
	}
	prefix := "external_ids:fabric.cloudyfolks.io/vip-owner/" + vip + "/"
	var owner string
	for k := range balancer {
		who, ok := strings.CutPrefix(k, prefix)
		if !ok {
			continue
		}
		ns, name, ok := strings.Cut(who, "/")
		fields := strings.Split(balancer.one(k), "|")
		if !ok || owner != "" || !dnsLabel.MatchString(ns) || !dnsLabel.MatchString(name) ||
			len(fields) != 3 || !serviceUID.MatchString(fields[0]) ||
			!slices.Contains([]string{"", "h", "m", "hm"}, fields[1]) || fields[2] == "" ||
			!equalSet(strings.Split(fields[2], ","), strings.Split(balancer.one("vips:"+vip), ",")) {
			return "", false
		}
		owner = who + "/" + fields[0]
	}
	return owner, owner != ""
}
