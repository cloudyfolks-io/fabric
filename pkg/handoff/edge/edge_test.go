package edge

import (
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func sample() Config {
	return Config{
		Name: "edge", Provider: "public", PreviousSwitch: "legacy", TransitSwitch: "transit", DCSwitch: "dc", TransitVLAN: 31, DCVLAN: 101,
		TransitCIDR: "100.70.0.1/16", TransitMAC: "02:00:00:70:00:01", DCMAC: "02:00:00:dc:00:23",
		Chassis: []string{"gw1", "gw2", "gw3"},
		Pools:   []Pool{{"192.0.2.23/27", "192.0.2.1"}, {"192.0.2.61/27", "192.0.2.33"}},
		Bindings: []Binding{
			{"192.0.2.38", "vpc-a", "transit-gw-a", "100.70.1.11", "02:00:00:70:01:11", false},
			{"192.0.2.3", "vpc-b", "transit-gw-b", "100.70.1.12", "02:00:00:70:01:12", false},
		},
	}
}

// Run only in a disposable container with an empty NB and northd on
// unix:/tmp/handoff-test.sock. The test owns the entire temporary database.
func TestRoundtrip(t *testing.T) {
	if os.Getenv("FABRIC_HANDOFF_TEST") != "1" {
		t.Skip("requires disposable OVN lab")
	}
	if _, err := os.Stat("/.dockerenv"); err != nil {
		t.Fatal("requires a disposable Docker lab")
	}
	c := sample()
	const db = "unix:/tmp/handoff-test.sock"
	s, err := c.read(t.Context(), db)
	if err != nil || len(s[router]) != 0 || len(s[ls]) != 0 {
		t.Fatalf("expected empty private database: %v", err)
	}
	run := func(args ...string) {
		t.Helper()
		if _, err := nb(t.Context(), db, args...); err != nil {
			t.Fatal(err)
		}
	}
	run("ls-add", c.TransitSwitch, "--", "lsp-add", c.TransitSwitch, "wire", "--", "set", lsp, "wire",
		"type=localnet", "addresses=unknown", "options:network_name="+c.Provider, "tag=31", "tag_request=31")
	for _, b := range c.Bindings {
		peer := c.TransitSwitch + "-" + b.Router
		run("lr-add", b.Router, "--", "lrp-add", b.Router, b.Port, b.MAC, b.NextHop+"/16",
			"--", "lsp-add", c.TransitSwitch, peer, "--", "set", lsp, peer, "type=router", "addresses=router", "options:router-port="+b.Port,
			"--", "lr-route-add", b.Router, "0.0.0.0/0", "100.70.0.1")
		for i, ch := range c.Chassis {
			run("lrp-set-gateway-chassis", b.Port, ch, strconv.Itoa(10-i))
		}
		run("--gateway-port="+b.Port, "lr-nat-add", b.Router, "dnat_and_snat", b.IP, "10.0.0.10")
	}
	for _, op := range []struct {
		name string
		fn   func() error
	}{
		{"prepare", func() error { return c.Prepare(t.Context(), db) }},
		{"repeat", func() error { return c.Prepare(t.Context(), db) }},
		{"verify", func() error { return c.Verify(t.Context(), db) }},
		{"lose public binding and patch", func() error {
			b := c.Bindings[0]
			run("lr-nat-del", b.Router, "dnat_and_snat", b.IP,
				"--", "lsp-del", c.TransitSwitch+"-"+b.Router, "--", "lrp-del", b.Port)
			if c.Verify(t.Context(), db) == nil {
				t.Fatal("broken binding permitted renewal")
			}
			return nil
		}},
		{"remove", func() error { return c.Remove(t.Context(), db) }},
		{"repeat remove", func() error { return c.Remove(t.Context(), db) }},
	} {
		if err := op.fn(); err != nil {
			t.Fatalf("%s: %v", op.name, err)
		}
	}
}

func TestBindings(t *testing.T) {
	c := sample()
	other := c.Bindings[0]
	other.IP = "192.0.2.5"
	c.Bindings = append(c.Bindings, other)
	if err := c.Validate(); err != nil {
		t.Fatalf("same router may own addresses from both pools: %v", err)
	}
	for name, mutate := range map[string]func(*Config){
		"same legacy switch": func(c *Config) { c.PreviousSwitch = c.TransitSwitch },
		"VLAN reuse":         func(c *Config) { c.DCVLAN = c.TransitVLAN },
		"untagged":           func(c *Config) { c.TransitVLAN = 0 },
		"overlapping pools":  func(c *Config) { c.Pools[0].PresenceCIDR = "192.0.2.23/26" },
		"transit overlap":    func(c *Config) { c.TransitCIDR = "192.0.2.99/24" },
		"wrong gateway":      func(c *Config) { c.Pools[1].Gateway = c.Pools[0].Gateway },
		"presence IP":        func(c *Config) { c.Bindings[0].IP = "192.0.2.61" },
		"gateway IP":         func(c *Config) { c.Bindings[0].IP = c.Pools[0].Gateway },
		"broadcast IP":       func(c *Config) { c.Bindings[0].IP = "192.0.2.63" },
		"network IP":         func(c *Config) { c.Bindings[0].IP = "192.0.2.32" },
		"unallocated IP":     func(c *Config) { c.Bindings[0].IP = "192.0.2.64" },
		"duplicate IP":       func(c *Config) { c.Bindings[0].IP = c.Bindings[1].IP },
		"off link":           func(c *Config) { c.Bindings[0].NextHop = "10.0.10.10" },
		"router loop":        func(c *Config) { c.Bindings[0].Router = c.Name },
		"alias MAC":          func(c *Config) { c.Bindings[0].MAC = c.Bindings[1].MAC },
		"alias next hop":     func(c *Config) { c.Bindings[0].NextHop = c.Bindings[1].NextHop },
		"alias port":         func(c *Config) { c.Bindings[0].Port = c.Bindings[1].Port },
		"gateway alias":      func(c *Config) { c.Chassis[1] = c.Chassis[0] },
		"match injection":    func(c *Config) { c.TransitSwitch = `s" || 1` },
		"IPv6":               func(c *Config) { c.Bindings[0].IP = "2001:db8::1" },
	} {
		t.Run(name, func(t *testing.T) {
			c := sample()
			mutate(&c)
			if c.Validate() == nil {
				t.Fatal("unsafe config accepted")
			}
		})
	}
}

func TestOVNRead(t *testing.T) {
	const raw = `{"headings":["_uuid","ports","tag","options"],"data":[[["uuid","x"],["set",[["uuid","p1"],["uuid","p2"]]],31,["map",[["network_name","public"]]]]]}
{"headings":["_uuid","ports","tag","options"],"data":[[["uuid","y"],["uuid","only"],["set",[]],["map",[]]]]}`
	q := query{lsp, "_uuid,ports,tag,options", ""}
	queries := []query{q, q}
	db, err := decode(queries, []byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	x, y := db[lsp]["x"], db[lsp]["y"]
	if !equalSet(x["ports"], []string{"p2", "p1"}) || x.one("tag") != "31" || x.one("options:network_name") != "public" ||
		y.one("ports") != "only" || len(y["tag"]) != 0 {
		t.Fatal(db)
	}
	for _, input := range []string{
		raw[:len(raw)-1], raw + "{}", strings.Replace(raw, `"x"`, `"y"`, 1),
		strings.Replace(raw, "options", "extra", 1), strings.Replace(raw, "uuid", "bad", 1),
	} {
		if _, err := decode(queries, []byte(input)); err == nil {
			t.Fatalf("invalid result accepted: %s", input)
		}
	}
}

// Match the localnet and router patch shape written by both Fabric versions.
func fixture(t *testing.T, c Config) snapshot {
	t.Helper()
	s := snapshot{}
	for _, q := range c.queries() {
		s[q.table] = map[string]row{}
	}
	sw := row{"_uuid": {"ts"}, "name": {c.TransitSwitch}, "ports": {"wire"}}
	s[ls]["ts"] = sw
	s[lsp]["wire"] = row{"_uuid": {"wire"}, "name": {"localnet.transit"}, "type": {"localnet"}, "addresses": {"unknown"},
		"tag": {"31"}, "tag_request": {"31"}, "options:network_name": {c.Provider}, "external_ids:vendor": {"fabric"}}
	for i, b := range c.Bindings {
		idx := strconv.Itoa(i)
		v, p, peer := "v"+idx, "p"+idx, "peer"+idx
		sw["ports"] = append(sw["ports"], peer)
		s[lsp][peer] = row{"_uuid": {peer}, "name": {c.TransitSwitch + "-" + b.Router}, "type": {"router"},
			"addresses": {"router"}, "options:router-port": {b.Port}, "options:nat-addresses": {"router"}}
		s[lrp][p] = row{"_uuid": {p}, "name": {b.Port}, "networks": {b.NextHop + "/16"}, "mac": {b.MAC}}
		for _, ch := range c.Chassis {
			s[gateway][p+ch] = row{"_uuid": {p + ch}, "chassis_name": {ch}}
			s[lrp][p]["gateway_chassis"] = append(s[lrp][p]["gateway_chassis"], p+ch)
		}
		s[router][v] = row{"_uuid": {v}, "name": {b.Router}, "ports": {p}, "static_routes": {"r" + idx}}
		if b.LoadBalancer {
			s[lb]["a"+idx] = row{"_uuid": {"a" + idx}, "protocol": {"tcp"}, "vips:" + b.IP + ":443": {"10.0.0.10:443"}}
			s[router][v]["load_balancer"] = []string{"a" + idx}
		} else {
			s[router][v]["nat"] = []string{"n" + idx}
			s[nat]["n"+idx] = row{"_uuid": {"n" + idx}, "type": {"dnat_and_snat"}, "gateway_port": {p}, "logical_ip": {"10.0.0.10"}, "external_ip": {b.IP}}
		}
		s[route]["r"+idx] = row{"_uuid": {"r" + idx}, "ip_prefix": {"0.0.0.0/0"}, "nexthop": {"100.70.0.1"}}
	}
	p, _, installed, err := c.inspect(s)
	if err != nil || installed {
		t.Fatalf("unexpected initial state: %v, %v", installed, err)
	}
	// Resolve named references as the OVSDB transaction would.
	for _, obj := range p.parts {
		r := row{}
		for col, vals := range obj.fields {
			for _, v := range vals {
				r[col] = append(r[col], strings.TrimPrefix(v, "@"))
			}
		}
		id := r.one(partID)
		r["_uuid"] = []string{id}
		s[obj.table][id] = r
	}
	sw["ports"] = append(sw["ports"], strings.TrimPrefix(p.transitPort, "@"))
	for _, a := range p.transitACLs {
		sw["acls"] = append(sw["acls"], strings.TrimPrefix(a, "@"))
	}
	return s
}

func TestVerifyIsolation(t *testing.T) {
	c := sample()
	s := fixture(t, c)
	p, _, installed, err := c.inspect(s)
	if err != nil || !installed {
		t.Fatalf("prepared edge rejected: %v", err)
	}
	var arp, redirected, hairpin, source, drop, protectSource, protectDestination bool
	for _, obj := range p.parts {
		r := obj.fields
		switch obj.table {
		case lsp:
			arp = arp || r.one("options:arp_proxy") == c.DCMAC+" 192.0.2.38 192.0.2.3"
		case policy:
			if r.one("priority") == "2100" && r.one("action") == "drop" && strings.Contains(r.one("match"), "{192.0.2.0/27, 192.0.2.32/27}") && strings.Contains(r.one("match"), "!= {192.0.2.1, 192.0.2.33}") {
				protectSource = protectSource || strings.Contains(r.one("match"), "ip4.src ==")
				protectDestination = protectDestination || strings.Contains(r.one("match"), "ip4.dst ==")
			}
			redirected = redirected || r.one("action") == "reroute" && r.one("nexthops") == "192.0.2.33" && strings.Contains(r.one("match"), "ip4.src == 192.0.2.38")
			hairpin = hairpin || strings.Count(r.one("match"), "edge-transit") == 2 && strings.Count(r.one("match"), "{192.0.2.38, 192.0.2.3}") == 2
		case acl:
			source = source || strings.Contains(r.one("match"), "eth.src == "+c.Bindings[0].MAC) && strings.Contains(r.one("match"), "ip4.src == "+c.Bindings[0].IP)
			drop = drop || r.one("match") == "1" && r.one("action") == "drop"
		}
	}
	if !(arp && redirected && hairpin && source && drop && protectSource && protectDestination) {
		t.Fatalf("missing dataplane rule: %+v", p)
	}
	edge, _ := s.named(router, c.Name)
	dc, _ := s.named(ls, c.dc())
	proxy, _ := s.named(lsp, "dc-edge")
	s[lrp]["old"] = row{"_uuid": {"old"}, "name": {"vpc-a-legacy"}}
	if _, _, _, err := c.inspect(s); err == nil {
		t.Fatal("old public port still present")
	}
	delete(s[lrp], "old")
	// Inspect must reject drift before either renewal or teardown.
	for name, item := range map[string]struct {
		r     row
		col   string
		value []string
	}{
		"guest on transit":     {s[ls]["ts"], "ports", append(slices.Clone(s[ls]["ts"]["ports"]), "guest")},
		"shared DC wire":       {s[ls]["ts"], "ports", append(slices.Clone(s[ls]["ts"]["ports"]), dc["ports"][0])},
		"unknown DC port":      {dc, "ports", append(slices.Clone(dc["ports"]), "guest")},
		"missing ACLs":         {s[ls]["ts"], "acls", nil},
		"stale ARP":            {proxy, "options:arp_proxy", []string{"192.0.2.42"}},
		"third edge leg":       {edge, "ports", append(slices.Clone(edge["ports"]), "underlay")},
		"competing edge route": {edge, "static_routes", append(slices.Clone(edge["static_routes"]), "main")},
		"foreign owner":        {dc, ownerID, []string{"other"}},
		"stale tag":            {s[lsp]["wire"], "tag_request", []string{"30"}},
		"wrong VPC route":      {s[route]["r0"], "nexthop", []string{"10.0.10.10"}},
		"duplicate default":    {s[router]["v0"], "static_routes", []string{"r0", "r1"}},
		"route imports":        {s[router]["v0"], "options:dynamic-routing", []string{"true"}},
		"missing candidate":    {s[lrp]["p0"], "gateway_chassis", []string{"p0gw2", "p0gw3"}},
		"moved NAT":            {s[nat]["n0"], "gateway_port", []string{"p1"}},
		"distributed NAT":      {s[nat]["n0"], "external_mac", []string{"02:00:00:12:34:56"}},
		"missing NAT":          {s[router]["v0"], "nat", nil},
	} {
		t.Run(name, func(t *testing.T) {
			old, ok := item.r[item.col]
			item.r[item.col] = item.value
			_, _, _, err := c.inspect(s)
			if ok {
				item.r[item.col] = old
			} else {
				delete(item.r, item.col)
			}
			if err == nil {
				t.Fatal("unsafe mutation accepted")
			}
		})
	}
}

func TestRouterVIP(t *testing.T) {
	c := sample()
	c.Bindings[0].LoadBalancer = true
	s := fixture(t, sample())
	if _, _, _, err := c.inspect(s); err == nil {
		t.Fatal("NAT accepted as a listener")
	}
	s = fixture(t, c)
	if _, _, _, err := c.inspect(s); err != nil {
		t.Fatal(err)
	}
	s[router]["v1"]["load_balancer"] = []string{"a0"}
	if _, _, _, err := c.inspect(s); err == nil {
		t.Fatal("VIP shared by routers")
	}
	delete(s[router]["v1"], "load_balancer")
	s[ls]["ts"]["load_balancer"] = []string{"a0"}
	if _, _, _, err := c.inspect(s); err == nil {
		t.Fatal("VIP shared on transit")
	}
	delete(s[ls]["ts"], "load_balancer")
	delete(s[lb], "a0")
	delete(s[router]["v0"], "load_balancer")
	if _, _, _, err := c.inspect(s); err == nil {
		t.Fatal("missing VIP still eligible")
	}
	if _, installed, err := c.inspectWithdrawal(s); err != nil || !installed {
		t.Fatalf("VIP loss blocked teardown: %v", err)
	}
}

func TestWithdrawalAfterTenantLoss(t *testing.T) {
	for name, damage := range map[string]func(snapshot){
		"NAT":   func(s snapshot) { delete(s[nat], "n0"); delete(s[router]["v0"], "nat") },
		"route": func(s snapshot) { delete(s[route], "r1") },
		"LRP":   func(s snapshot) { delete(s[lrp], "p0") },
		"LSP": func(s snapshot) {
			delete(s[lsp], "peer1")
			s[ls]["ts"]["ports"] = slices.DeleteFunc(s[ls]["ts"]["ports"], func(id string) bool { return id == "peer1" })
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := sample()
			s := fixture(t, c)
			damage(s)
			if _, _, _, err := c.inspect(s); err == nil {
				t.Fatal("damaged binding accepted for renewal")
			}
			if _, installed, err := c.inspectWithdrawal(s); err != nil || !installed {
				t.Fatalf("withdrawal blocked: %v", err)
			}
			other := sample()
			other.Bindings[0].Router = "another-owner"
			if _, _, err := other.inspectWithdrawal(s); err == nil {
				t.Fatal("withdrawal accepted a different manifest")
			}
			s[ls]["ts"]["acls"] = append(s[ls]["ts"]["acls"], "foreign")
			if _, _, err := c.inspectWithdrawal(s); err == nil {
				t.Fatal("withdrawal accepted a foreign ACL")
			}
		})
	}
}
