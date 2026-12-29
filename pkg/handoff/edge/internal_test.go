package edge

import (
	"slices"
	"testing"

	"github.com/cloudyfolks-io/fabric/pkg/handoff/claims"
	"github.com/cloudyfolks-io/fabric/pkg/handoff/ovsdb"
)

func TestServiceOnInternalSwitches(t *testing.T) {
	const (
		vip     = "192.0.2.38:443"
		key     = "external_ids:fabric.cloudyfolks.io/vip-owner/" + vip + "/ns/rlr-frontend"
		uid     = "12345abc-1234-1234-1234-0123456789ab"
		backend = "10.0.0.10:443"
	)
	c := sample()
	bindings := tenants()
	bindings[0].LoadBalancer = true
	addLAN := func(s snapshot) {
		s[lrp]["extra"] = row{"_uuid": {"extra"}, "name": {"other-lan"}, "networks": {"10.1.0.1/24"}, "options:dynamic-routing-redistribute": {"nat,lb"}}
		s[router]["v0"]["ports"] = append(s[router]["v0"]["ports"], "extra")
		s[lsp]["peer-extra"] = row{"_uuid": {"peer-extra"}, "type": {"router"}, "addresses": {"router"}, "options:router-port": {"other-lan"}}
		s[ls]["extra"] = row{"_uuid": {"extra"}, "ports": {"peer-extra"}, "load_balancer": {"a0"}}
	}
	setup := func(t *testing.T) snapshot {
		t.Helper()
		s := fixture(t, c, bindings)
		s[ordinary] = map[string]row{"workload": {"_uuid": {"workload"}}}
		s[ls]["lan"] = row{"_uuid": {"lan"}, "ports": {"peer", "workload"}, "load_balancer": {"a0"}}
		s[lsp]["peer"] = row{"_uuid": {"peer"}, "type": {"router"}, "addresses": {"router"}, "options:router-port": {"vpc-a-lan"}}
		s[lrp]["lan0"]["networks"] = []string{"10.0.0.1/24"}
		s[lb]["a0"][key] = []string{uid + "|hm|" + backend}
		return s
	}
	claim := &claims.Owner{Identity: "ns/rlr-frontend/" + uid, Router: "vpc-a", Listeners: map[string]int32{"tcp/" + vip: 443}}
	evaluate := func(t *testing.T, s snapshot, authority *claims.Owner) []binding {
		t.Helper()
		p, sw, _, err := c.inspect(s)
		if err != nil {
			t.Fatal(err)
		}
		routes, owners := advertisements()
		ad := routes[bindings[0].IP]
		ad.Frontend = authority
		routes[bindings[0].IP] = ad
		return (&Snapshot{cfg: c, state: s, sw: sw, plan: p}).project(routes, owners)
	}
	s := setup(t)
	if got := evaluate(t, s, nil); !slices.Equal(got, bindings[1:]) {
		t.Fatal("no live Service", got)
	}
	if got := evaluate(t, s, claim); !slices.Equal(got, []binding{bindings[1], bindings[0]}) {
		t.Fatal(got)
	}
	detached := setup(t)
	delete(detached[ls]["lan"], "load_balancer")
	for _, authority := range []*claims.Owner{nil, claim} {
		if got := evaluate(t, detached, authority); !slices.Equal(got, bindings[1:]) {
			t.Fatalf("detached Service accepted: %v", got)
		}
	}
	changed := *claim
	changed.Listeners = map[string]int32{"tcp/" + vip: 9443}
	if got := evaluate(t, s, &changed); !slices.Equal(got, bindings[1:]) {
		t.Fatal("stale backend port accepted")
	}
	addLAN(s)
	s[lb]["a0"]["vips:"+vip] = []string{backend + ",10.1.0.10:443"}
	s[lb]["a0"][key] = []string{uid + "|hm|10.1.0.10:443," + backend}
	const second = "192.0.2.38:80"
	const otherKey = "external_ids:fabric.cloudyfolks.io/vip-owner/" + second + "/ns/rlr-frontend"
	s[lb]["a0"]["vips:"+second] = []string{backend}
	s[lb]["a0"][otherKey] = []string{uid + "||" + backend}
	pair := *claim
	pair.Listeners = map[string]int32{"tcp/" + vip: 443, "tcp/" + second: 443}
	if err := c.checkBinding(s, bindings[0], &pair); err != nil {
		t.Fatal(err)
	}
	for label, change := range map[string]func(snapshot){
		"tagged workload":        func(s snapshot) { s[ordinary]["workload"]["tag"] = []string{"19"} },
		"nested workload":        func(s snapshot) { s[ordinary]["workload"]["parent_name"] = []string{"foreign"} },
		"host route":             func(s snapshot) { s[route]["other"] = row{"ip_prefix": {bindings[0].IP + "/32"}} },
		"foreign router address": func(s snapshot) { s[lrp]["lan1"]["networks"] = []string{bindings[0].IP + "/27"} },
		"proxy on other port":    func(s snapshot) { s[lsp]["other"] = row{"type": {"router"}, "options:arp_proxy": {"192.0.2.32/27"}} },
		"proxy on ordinary port": func(s snapshot) { s[ordinary]["other"] = row{"options:arp_proxy": {bindings[0].IP}} },
		"second VPC": func(s snapshot) {
			s[lsp]["peer"]["options:router-port"] = []string{"vpc-b-lan"}
			s[lrp]["lan1"]["networks"] = []string{"10.0.0.1/24"}
		},
		"mixed switches":   func(s snapshot) { addLAN(s); s[ls]["extra"]["ports"] = []string{"peer-extra", "peer"} },
		"no router":        func(s snapshot) { s[ls]["lan"]["ports"] = []string{"workload"} },
		"extra router":     func(s snapshot) { addLAN(s); s[ls]["lan"]["ports"] = append(s[ls]["lan"]["ports"], "peer-extra") },
		"shared workload":  func(s snapshot) { s[ls]["other"] = row{"ports": {"workload"}} },
		"missing workload": func(s snapshot) { delete(s[ordinary], "workload") },
		"localnet": func(s snapshot) {
			s[lsp]["outside"] = row{"_uuid": {"outside"}, "name": {"other-wire"}, "type": {"localnet"}, "options:network_name": {"other"}}
			s[ls]["lan"]["ports"] = []string{"peer", "outside"}
		},
		"gateway":             func(s snapshot) { s[lrp]["lan0"]["gateway_chassis"] = []string{"gw1"} },
		"duplicate patch":     func(s snapshot) { s[lsp]["unrelated"] = row{"options:router-port": {"vpc-a-lan"}} },
		"ambiguous prefixes":  func(s snapshot) { addLAN(s); s[lrp]["extra"]["networks"] = []string{"10.0.0.20/24"} },
		"no LB export on LAN": func(s snapshot) { addLAN(s); s[lrp]["lan0"]["options:dynamic-routing-redistribute"] = []string{"nat"} },
		"no Service owner":    func(s snapshot) { delete(s[lb]["a0"], key) },
		"foreign owner":       func(s snapshot) { s[lb]["a0"][key+"2"] = s[lb]["a0"][key] },
		"wrong UID":           func(s snapshot) { s[lb]["a0"][key] = []string{"missing||" + backend} },
		"foreign program": func(s snapshot) {
			s[lb]["a0"]["external_ids:network.cloudyfolks.io/owner"] = []string{"program/LoadBalancer/ns/lb/uid"}
		},
		"stale endpoints": func(s snapshot) { s[lb]["a0"][key] = []string{uid + "||10.0.0.11:443"} },
		"different Service at second port": func(s snapshot) {
			s[lb]["a0"]["vips:"+second] = []string{backend}
			s[lb]["a0"][otherKey] = []string{"22345abc-1234-1234-1234-0123456789ab||" + backend}
		},
		"router-only second port": func(s snapshot) {
			s[lb]["new"] = row{"vips:" + second: {backend}}
			s[router]["v0"]["load_balancer"] = []string{"a0", "new"}
		},
		"group": func(s snapshot) { s[lbGroup]["group"] = row{"load_balancer": {"a0"}} },
	} {
		t.Run(label, func(t *testing.T) {
			s := setup(t)
			change(s)
			if got := evaluate(t, s, claim); !slices.Equal(got, bindings[1:]) {
				t.Fatalf("expected only unaffected path, got %v", got)
			}
		})
	}
	for _, back := range []string{"", "10.0.0.11:8443", "10.0.0.11:443,10.0.0.12:8443", "10.0.0.1:443", "10.0.0.255:443", "10.0.0.0:80", "10.0.0.11:0", "10.0.0.11:443,10.0.0.11:443", "10.0.0.11:443,192.0.2.1:443", "203.0.113.1:443"} {
		s := setup(t)
		s[lb]["a0"]["vips:"+vip] = []string{back}
		s[lb]["a0"][key] = []string{uid + "|hm|" + back}
		if err := c.checkBinding(s, bindings[0], claim); err == nil {
			t.Errorf("accepted %q", back)
		}
	}
}

func TestOrdinaryPortIndex(t *testing.T) {
	// The same UUID can appear in the membership index and a full Service
	// query. The index must never replace a listener record or a router patch.
	raw := []byte(`[{"rows":[{"_uuid":["uuid","listener"],"tag":["set",[]],"tag_request":["set",[]],"parent_name":["set",[]],"options":["map",[]]}]},
 {"rows":[{"_uuid":["uuid","listener"],"name":"vip"}]}]`)
	q := []query{ordinaryPorts, {lsp, "_uuid,name", equal("name", "vip")}}
	rows, err := ovsdb.Parse(raw, len(q))
	if err != nil {
		t.Fatal(err)
	}
	s, err := decode(q, rows)
	if err != nil || s[ordinary]["listener"] == nil || s[lsp]["listener"].one("name") != "vip" {
		t.Fatalf("incorrect port index: %v %v", s, err)
	}
}
