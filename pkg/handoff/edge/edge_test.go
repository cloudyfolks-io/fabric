package edge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cloudyfolks-io/fabric/pkg/handoff/ovsdb"
)

func sample() Config {
	return Config{
		Name: "edge", Provider: "public", TransitSwitch: "transit", DCSwitch: "dc", TransitVLAN: 31, DCVLAN: 101, ControlVLAN: 30,
		TransitCIDR: "100.70.0.1/16", TransitMAC: "02:00:00:70:00:01", DCMAC: "02:00:00:dc:00:23",
		Chassis: []string{"gw1", "gw2", "gw3"},
		Pools:   []Pool{{"192.0.2.23/27", "192.0.2.1"}, {"192.0.2.61/27", "192.0.2.33"}},
	}
}

func tenants() []binding {
	return []binding{
		{"192.0.2.38", "vpc-a", "transit-gw-a", "100.70.1.11", "02:00:00:70:01:11", false, "transit-vpc-a", false},
		{"192.0.2.3", "vpc-b", "transit-gw-b", "100.70.1.12", "02:00:00:70:01:12", false, "transit-vpc-b", false},
	}
}

func advertisements() (map[string]Advertisement, map[string]string) {
	routes := map[string]Advertisement{}
	owners := map[string]string{}
	for i, b := range tenants() {
		ch := "gw" + strconv.Itoa(i+1)
		routes[b.IP] = Advertisement{NextHop: b.NextHop, Chassis: ch}
		owners[b.Port] = ch
	}
	return routes, owners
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
	for i, b := range tenants() {
		peer := c.TransitSwitch + "-" + b.Router
		run("lr-add", b.Router, "--", "set", router, b.Router, "options:dynamic-routing=true",
			"options:dynamic-routing-redistribute-local-only=true", "options:dynamic-routing-vrf-id="+strconv.Itoa(177+i),
			"--", "lrp-add", b.Router, b.Router+"-lan", "02:00:00:10:00:01", "10.0.0.1/24",
			"--", "set", lrp, b.Router+"-lan", `options:dynamic-routing-redistribute="nat,lb"`,
			"--", "lrp-add", b.Router, b.Port, b.MAC, b.NextHop+"/16",
			"--", "lsp-add", c.TransitSwitch, peer, "--", "set", lsp, peer, "type=router", "addresses=router", "options:router-port="+b.Port,
			"--", "lr-route-add", b.Router, "0.0.0.0/0", "100.70.0.1")
		for i, ch := range c.Chassis {
			run("lrp-set-gateway-chassis", b.Port, ch, strconv.Itoa(10-i))
		}
		run("--gateway-port="+b.Port, "lr-nat-add", b.Router, "dnat_and_snat", b.IP, "10.0.0.10")
	}
	for range 2 {
		if err := c.Prepare(t.Context(), db); err != nil {
			t.Fatal(err)
		}
	}
	read := func(count int) *Snapshot {
		t.Helper()
		view, err := c.Snapshot(t.Context(), db)
		if err != nil {
			t.Fatal(err)
		}
		if len(view.plan.bindings) != count {
			t.Fatalf("expected %d bindings, got %v", count, view.plan.bindings)
		}
		return view
	}
	idle := read(0)
	routes, owners := advertisements()
	sync := func(view *Snapshot, writer string, expected int) *Snapshot {
		t.Helper()
		if err := view.Sync(t.Context(), db, writer, routes, owners); err != nil {
			t.Fatalf("sync failed: %v", err)
		}
		checked, err := fresh(t, view, db, writer, routes, owners)
		if err != nil || checked < 1 {
			t.Fatalf("fresh check barrier=%d: %v", checked, err)
		}
		now := read(expected)
		for _, name := range []string{"edge-transit", "edge-dc"} {
			before, _ := idle.state.named(lrp, name)
			after, _ := now.state.named(lrp, name)
			if before.one("_uuid") != after.one("_uuid") {
				t.Fatalf("replaced %s", name)
			}
		}
		return now
	}
	active := sync(idle, "writer1", 2)
	unchanged := sync(active, "writer1", 2)
	if active.plan.revision != unchanged.plan.revision {
		t.Fatal("no-op rotated revision")
	}
	if _, err := fresh(t, active, db, "writer2", routes, owners); err == nil {
		t.Fatal("different lease writer passed check")
	}
	if _, err := fresh(t, active, db, "writer1", nil, owners); err == nil {
		t.Fatal("withdrawn BGP paths passed check")
	}
	if _, err := fresh(t, active, db, "writer1", routes, nil); err == nil {
		t.Fatal("lost SB owners passed check")
	}
	if err := active.Promote(t.Context(), db, "writer2", "gw3"); err != nil {
		t.Fatal(err)
	}
	promoted := read(2)
	if promoted.plan.preferred != "gw3" || promoted.plan.writer != writerID("writer2") {
		t.Fatal("promotion not persisted")
	}
	for i, ch := range []string{"gw3", "gw1", "gw2"} {
		before, _ := active.state.named(gateway, "edge-dc_"+ch)
		after, _ := promoted.state.named(gateway, "edge-dc_"+ch)
		if before.one("_uuid") != after.one("_uuid") || after.one("priority") != strconv.Itoa(3-i) {
			t.Fatalf("changed gateway identity or wrong priority on %s: %v", ch, after)
		}
	}
	if _, err := fresh(t, active, db, "writer2", routes, owners); err == nil {
		t.Fatal("old snapshot accepted after a gateway promotion")
	}
	if active.plan.revision == promoted.plan.revision {
		t.Fatal("promotion reused revision")
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if err := active.Sync(ctx, db, "writer1", nil, nil); err == nil {
		t.Fatal("stale writer succeeded")
	}
	if read(2).plan.revision != promoted.plan.revision {
		t.Fatal("stale writer replaced newer writer")
	}
	withdrawn := syncAfterLoss(t, db, promoted)
	if withdrawn.plan.preferred != "gw3" {
		t.Fatal("Sync reverted DC election")
	}
	// OVN moved the edge to gw2 without a promotion.
	owners[c.Name+"-dc"] = "gw2"
	kept := sync(withdrawn, "writer2", 2)
	for i, ch := range []string{"gw2", "gw1", "gw3"} {
		before, _ := active.state.named(gateway, "edge-dc_"+ch)
		after, _ := kept.state.named(gateway, "edge-dc_"+ch)
		if kept.plan.preferred != "gw2" || before.one("_uuid") != after.one("_uuid") || after.one("priority") != strconv.Itoa(3-i) {
			t.Fatalf("failover to gw2 not kept, preferred %s, %s: %v", kept.plan.preferred, ch, after)
		}
	}
	beforeLoss := sync(kept, "writer2", 2)
	if beforeLoss.plan.revision != kept.plan.revision {
		t.Fatal("kept edge written again")
	}
	b := tenants()[0]
	// Change NB after a no-op Sync while FRR and SB still show the old path.
	if err := beforeLoss.Sync(t.Context(), db, "writer2", routes, owners); err != nil {
		t.Fatal(err)
	}
	run("lr-nat-del", b.Router, "dnat_and_snat", b.IP)
	if _, err := fresh(t, beforeLoss, db, "writer2", routes, owners); err == nil {
		t.Fatal("withdrawn tenant NAT passed fresh check")
	}
	sync(read(2), "writer2", 1)
	// A stale pre-lease observation can also race the writing Sync. Never
	// grant a permit just because that older graph committed successfully.
	run("--gateway-port="+b.Port, "lr-nat-add", b.Router, "dnat_and_snat", b.IP, "10.0.0.10")
	stale := read(1)
	run("lr-nat-del", b.Router, "dnat_and_snat", b.IP)
	if err := stale.Sync(t.Context(), db, "writer2", routes, owners); err != nil {
		t.Fatal(err)
	}
	if _, err := fresh(t, stale, db, "writer2", routes, owners); err == nil {
		t.Fatal("tenant deleted before a writing Sync still passed Check")
	}
	sync(read(2), "writer2", 1)
	run("--gateway-port="+b.Port, "lr-nat-add", b.Router, "snat", b.IP, "10.0.0.0/24",
		"--", "lb-add", "pf", b.IP+":443", "10.0.0.10:8443", "tcp", "--", "lr-lb-add", b.Router, "pf")
	mixed := sync(read(1), "writer2", 2)
	if !slices.ContainsFunc(mixed.plan.bindings, func(x binding) bool { return x.IP == b.IP && x.PortForward }) {
		t.Fatal("same-router port forward plus SNAT unavailable")
	}
	run("lr-nat-del", b.Router, "snat", "10.0.0.0/24", "--", "lb-del", "pf",
		"--", "lsp-del", b.Peer, "--", "lrp-del", b.Port)
	active = sync(read(2), "writer2", 1)
	if active.plan.bindings[0].IP == b.IP {
		t.Fatal("retained deleted tenant")
	}
	if err := c.Prepare(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	reset := read(0)
	if reset.plan.preferred != "gw1" {
		t.Fatal("maintenance did not restore original priority order")
	}
	if err := reset.Promote(t.Context(), db, "writer3", "gw2"); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := c.Remove(t.Context(), db); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("isolated service", func(t *testing.T) { serviceRoundtrip(t, db) })
}

// Check against a snapshot read after the call, as the agent does.
func fresh(t *testing.T, v *Snapshot, db, writer string, routes map[string]Advertisement, owners map[string]string) (int64, error) {
	t.Helper()
	current, err := v.cfg.Snapshot(t.Context(), db)
	if err != nil {
		v.serviceOwner = ""
		return 0, err
	}
	return v.Check(current, writer, routes, owners)
}

func syncAfterLoss(t *testing.T, db string, v *Snapshot) *Snapshot {
	t.Helper()
	if err := v.Sync(t.Context(), db, "writer2", nil, nil); err != nil {
		t.Fatal(err)
	}
	idle, err := v.cfg.Snapshot(t.Context(), db)
	if err != nil {
		t.Fatal(err)
	}
	if len(idle.plan.bindings) != 0 {
		t.Fatal("stale bindings survived withdrawal")
	}
	return idle
}

func TestBindings(t *testing.T) {
	c := sample()
	bindings := tenants()
	other := bindings[0]
	other.IP = "192.0.2.5"
	if err := c.validateBindings(append(bindings, other)); err != nil {
		t.Fatalf("same router may own addresses from both pools: %v", err)
	}
	for name, mutate := range map[string]func(*Config){
		"control VLAN absent": func(c *Config) { c.ControlVLAN = 0 },
		"control VLAN reuse":  func(c *Config) { c.ControlVLAN = c.TransitVLAN },
		"non-CGNAT transit":   func(c *Config) { c.TransitCIDR = "10.0.10.1/24" },
		"private pool":        func(c *Config) { c.Pools[0] = Pool{"10.0.10.9/24", "10.0.10.1"} },
		"CGNAT pool":          func(c *Config) { c.Pools[0] = Pool{"100.65.0.9/24", "100.65.0.1"} },
		"VLAN reuse":          func(c *Config) { c.DCVLAN = c.TransitVLAN },
		"untagged":            func(c *Config) { c.TransitVLAN = 0 },
		"overlapping pools":   func(c *Config) { c.Pools[0].PresenceCIDR = "192.0.2.23/26" },
		"transit overlap":     func(c *Config) { c.TransitCIDR = "192.0.2.99/24" },
		"wrong gateway":       func(c *Config) { c.Pools[1].Gateway = c.Pools[0].Gateway },
		"gateway alias":       func(c *Config) { c.Chassis[1] = c.Chassis[0] },
		"match injection":     func(c *Config) { c.TransitSwitch = `s" || 1` },
	} {
		t.Run(name, func(t *testing.T) {
			c := sample()
			mutate(&c)
			if c.Validate() == nil {
				t.Fatal("unsafe config accepted")
			}
		})
	}
	for name, mutate := range map[string]func(b []binding){
		"presence IP":    func(b []binding) { b[0].IP = "192.0.2.61" },
		"gateway IP":     func(b []binding) { b[0].IP = c.Pools[0].Gateway },
		"broadcast IP":   func(b []binding) { b[0].IP = "192.0.2.63" },
		"network IP":     func(b []binding) { b[0].IP = "192.0.2.32" },
		"unallocated IP": func(b []binding) { b[0].IP = "192.0.2.64" },
		"duplicate IP":   func(b []binding) { b[0].IP = b[1].IP },
		"off link":       func(b []binding) { b[0].NextHop = "10.0.10.10" },
		"router loop":    func(b []binding) { b[0].Router = c.Name },
		"alias MAC":      func(b []binding) { b[0].MAC = b[1].MAC },
		"alias next hop": func(b []binding) { b[0].NextHop = b[1].NextHop },
		"alias port":     func(b []binding) { b[0].Port = b[1].Port },
		"IPv6":           func(b []binding) { b[0].IP = "2001:db8::1" },
	} {
		t.Run(name, func(t *testing.T) {
			b := tenants()
			mutate(b)
			if c.validateBindings(b) == nil {
				t.Fatal("unsafe config accepted")
			}
		})
	}
}

func TestOVNRead(t *testing.T) {
	const raw = `[{"rows":[{"_uuid":["uuid","x"],"ports":["set",[["uuid","p1"],["uuid","p2"]]],"tag":31,"options":["map",[["network_name","public"]]]}]},
{"rows":[{"_uuid":["uuid","y"],"ports":["uuid","only"],"tag":["set",[]],"options":["map",[]]}]}]`
	q := query{lsp, "_uuid,ports,tag,options", nil}
	queries := []query{q, q}
	parse := func(raw string) (snapshot, error) {
		rows, err := ovsdb.Parse([]byte(raw), len(queries))
		if err != nil {
			return nil, err
		}
		return decode(queries, rows)
	}
	db, err := parse(raw)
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
		strings.Replace(raw, "options", "extra", 1), strings.Replace(raw, `["uuid"`, `["bad"`, 1),
		"[]", `[{"rows":[]}]`, `[{"rows":[]},null]`, `[{"rows":[]},{}]`, `[{"rows":[]},{"rows":[]},{"rows":[]}]`,
		`[{"rows":[]},{"error":"unknown table","details":"x"}]`, `[{"rows":[]},{"rows":[]},{"error":"timed out"}]`,
		strings.Replace(raw, `,"tag":31`, "", 1), strings.Replace(raw, `"tag":31`, `"tag":31,"more":1`, 1),
	} {
		if _, err := parse(input); err == nil {
			t.Fatalf("invalid result accepted: %s", input)
		}
	}
}

// Match the localnet and router patch shape written by both Fabric versions.
func fixture(t *testing.T, c Config, bindings []binding) snapshot {
	t.Helper()
	return fixtureWithService(t, c, bindings, serviceBinding{})
}

func fixtureWithService(t *testing.T, c Config, bindings []binding, service serviceBinding) snapshot {
	t.Helper()
	s := snapshot{}
	for _, q := range c.queries() {
		s[q.table] = map[string]row{}
	}
	sw := row{"_uuid": {"ts"}, "name": {c.TransitSwitch}, "ports": {"wire"}}
	s[ls]["ts"] = sw
	s[lsp]["wire"] = row{
		"_uuid": {"wire"}, "name": {"localnet.transit"}, "type": {"localnet"}, "addresses": {"unknown"},
		"tag": {"31"}, "tag_request": {"31"}, "options:network_name": {c.Provider}, "external_ids:vendor": {"fabric"},
	}
	for i, b := range bindings {
		idx := strconv.Itoa(i)
		v, p, peer := "v"+idx, "p"+idx, "peer"+idx
		sw["ports"] = append(sw["ports"], peer)
		s[lsp][peer] = row{
			"_uuid": {peer}, "name": {c.TransitSwitch + "-" + b.Router}, "type": {"router"},
			"addresses": {"router"}, "options:router-port": {b.Port}, "options:nat-addresses": {"router"},
		}
		s[lrp][p] = row{"_uuid": {p}, "name": {b.Port}, "networks": {b.NextHop + "/16"}, "mac": {b.MAC}}
		for _, ch := range c.Chassis {
			s[gateway][p+ch] = row{"_uuid": {p + ch}, "chassis_name": {ch}}
			s[lrp][p]["gateway_chassis"] = append(s[lrp][p]["gateway_chassis"], p+ch)
		}
		s[lrp]["lan"+idx] = row{"_uuid": {"lan" + idx}, "name": {b.Router + "-lan"}, "options:dynamic-routing-redistribute": {"nat,lb"}}
		s[router][v] = row{
			"_uuid": {v}, "name": {b.Router}, "ports": {p, "lan" + idx}, "static_routes": {"r" + idx},
			"options:dynamic-routing": {"true"}, "options:dynamic-routing-vrf-id": {strconv.Itoa(i + 177)}, "options:dynamic-routing-redistribute-local-only": {"true"},
		}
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
	p = c.build(p.wire, projection{bindings: bindings, service: service, writer: "active", revision: "revision"})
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

// With a chassis MAC mapping the receiving gateway sees the MAC of an
// arbitrary router as the source of the edge's frames. The rule for the wire
// must not depend on it. The rule for the edge's own port must.
func TestWireAcceptsRewrittenEdgeMAC(t *testing.T) {
	c := sample()
	b := tenants()[0]
	want := fmt.Sprintf(`((inport == "transit-edge" && eth.src == %s) || inport == "localnet.transit") && eth.dst == %s && ip4.dst == %s`, c.TransitMAC, b.MAC, b.IP)
	for _, obj := range c.build("localnet.transit", projection{bindings: tenants()}).parts {
		if obj.table == acl && obj.fields.one("match") == want {
			return
		}
	}
	t.Fatalf("missing rule %s", want)
}

func TestVerifyIsolation(t *testing.T) {
	c := sample()
	s := fixture(t, c, tenants())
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
			source = source || strings.Contains(r.one("match"), "eth.src == "+tenants()[0].MAC) && strings.Contains(r.one("match"), "ip4.src == "+tenants()[0].IP)
			drop = drop || r.one("match") == "1" && r.one("action") == "drop"
		}
	}
	if !arp || !redirected || !hairpin || !source || !drop || !protectSource || !protectDestination {
		t.Fatalf("missing dataplane rule: %+v", p)
	}
	edge, _ := s.named(router, c.Name)
	dc, _ := s.named(ls, c.dc())
	proxy, _ := s.named(lsp, "dc-edge")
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

func TestInvalidPathWithdrawsOnlyAffectedAddress(t *testing.T) {
	c := sample()
	s := fixture(t, c, tenants())
	for name, item := range map[string]struct {
		r     row
		col   string
		value []string
	}{
		"wrong VPC route":          {s[route]["r0"], "nexthop", []string{"10.0.10.10"}},
		"duplicate default":        {s[router]["v0"], "static_routes", []string{"r0", "r1"}},
		"route imports":            {s[router]["v0"], "options:dynamic-routing", []string{"false"}},
		"missing candidate":        {s[lrp]["p0"], "gateway_chassis", []string{"p0gw2", "p0gw3"}},
		"moved NAT":                {s[nat]["n0"], "gateway_port", []string{"p1"}},
		"distributed NAT":          {s[nat]["n0"], "external_mac", []string{"02:00:00:12:34:56"}},
		"missing NAT":              {s[router]["v0"], "nat", nil},
		"distributed logical port": {s[nat]["n0"], "logical_port", []string{"guest"}},
		"stateless":                {s[nat]["n0"], "options:stateless", []string{"true"}},
		"disabled port":            {s[lrp]["p0"], "enabled", []string{"false"}},
		"VRF absent":               {s[router]["v0"], "options:dynamic-routing-vrf-id", nil},
		"host VRF":                 {s[router]["v0"], "options:dynamic-routing-vrf-id", []string{"254"}},
		"redistribution disabled":  {s[lrp]["lan0"], "options:dynamic-routing-redistribute", []string{"lb"}},
		"not local":                {s[router]["v0"], "options:dynamic-routing-redistribute-local-only", nil},
		"shared NAT":               {s[router]["v1"], "nat", []string{"n1", "n0"}},
		"wrong netmask":            {s[lrp]["p0"], "networks", []string{"100.70.1.11/24"}},
		"edge MAC":                 {s[lrp]["p0"], "mac", []string{c.TransitMAC}},
	} {
		t.Run(name, func(t *testing.T) {
			old, ok := item.r[item.col]
			item.r[item.col] = item.value
			got := project(t, c, s)
			if ok {
				item.r[item.col] = old
			} else {
				delete(item.r, item.col)
			}
			if !slices.Equal(got, tenants()[1:]) {
				t.Fatalf("projected %v", got)
			}
		})
	}
}

func project(t *testing.T, c Config, s snapshot) []binding {
	t.Helper()
	p, sw, installed, err := c.inspect(s)
	if !installed || err != nil {
		t.Fatalf("cannot inspect graph: %v", err)
	}
	v := &Snapshot{cfg: c, state: s, sw: sw, plan: p}
	return v.project(advertisements())
}

func TestRouterVIP(t *testing.T) {
	c := sample()
	bindings := tenants()
	bindings[0].LoadBalancer = true
	s := fixture(t, c, bindings)
	if err := c.checkBinding(s, bindings[0], nil); err != nil {
		t.Fatal(err)
	}
	if got := project(t, c, s); !slices.Contains(got, bindings[0]) {
		t.Fatal("valid VIP absent")
	}
	s[router]["v1"]["load_balancer"] = []string{"a0"}
	if err := c.checkBinding(s, bindings[0], nil); err == nil {
		t.Fatal("VIP shared by routers")
	}
	delete(s[router]["v1"], "load_balancer")
	for _, table := range []string{ls, lbGroup} {
		s[table]["other"] = row{"load_balancer": {"a0"}}
		if err := c.checkBinding(s, bindings[0], nil); err == nil {
			t.Fatal("VIP shared by switch or LB group")
		}
		delete(s[table], "other")
	}
	s[lb]["a1"] = s[lb]["a0"]
	if err := c.checkBinding(s, bindings[0], nil); err == nil {
		t.Fatal("duplicate listener")
	}
	delete(s[lb], "a1")
	s[nat]["clash"] = row{"external_ip": {bindings[0].IP}}
	if got := project(t, c, s); !slices.Equal(got, bindings[1:]) {
		t.Fatal("NAT plus VIP shared")
	}
	delete(s[lb], "a0")
	delete(s[router]["v0"], "load_balancer")
	if err := c.checkBinding(s, bindings[0], nil); err == nil {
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
			s := fixture(t, c, tenants())
			damage(s)
			if got := project(t, c, s); len(got) != 1 {
				t.Fatalf("damaged projection: %v", got)
			}
			if _, installed, err := c.inspectWithdrawal(s); err != nil || !installed {
				t.Fatalf("withdrawal blocked: %v", err)
			}
			other := sample()
			other.Pools[0].PresenceCIDR = "192.0.2.22/27"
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

func TestNoStaticInputs(t *testing.T) {
	for _, raw := range []string{`{"bindings":[]}`, `{"previousSwitch":"legacy"}`} {
		dec := json.NewDecoder(strings.NewReader(raw))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&Config{}); err == nil {
			t.Fatalf("accepted obsolete input %s", raw)
		}
	}
}

func TestOwnershipIntersection(t *testing.T) {
	c := sample()
	s := fixture(t, c, tenants())
	p, sw, _, err := c.inspect(s)
	if err != nil {
		t.Fatal(err)
	}
	v := &Snapshot{cfg: c, state: s, sw: sw, plan: p}
	a, b := tenants()[0], tenants()[1]
	routes, owners := advertisements()
	if got := v.project(routes, owners); !slices.Equal(got, []binding{b, a}) {
		t.Fatalf("expected sorted owners, got %v", got)
	}
	for name, invalid := range map[string]Advertisement{
		"wrong VPC":             {NextHop: b.NextHop, Chassis: "gw2"},
		"absent LRP":            {NextHop: "100.70.1.13", Chassis: "gw1"},
		"external next hop":     {NextHop: "10.0.10.10", Chassis: "gw1"},
		"old chassis":           {NextHop: a.NextHop, Chassis: "gw2"},
		"missing chassis":       {NextHop: a.NextHop},
		"misclassified service": {NextHop: a.NextHop, Chassis: "gw1", Service: true},
	} {
		t.Run(name, func(t *testing.T) {
			routes, owners := advertisements()
			routes[a.IP] = invalid
			if got := v.project(routes, owners); !slices.Equal(got, []binding{b}) {
				t.Fatalf("accepted path %s: %v", name, got)
			}
		})
	}
	delete(owners, a.Port)
	if got := v.project(routes, owners); !slices.Equal(got, []binding{b}) {
		t.Fatal("missing SB owner accepted")
	}
	owners[a.Port] = "guest"
	routes[a.IP] = Advertisement{NextHop: a.NextHop, Chassis: "guest"}
	if got := v.project(routes, owners); !slices.Equal(got, []binding{b}) {
		t.Fatal("unauthorized peer accepted")
	}
	routes[a.IP] = Advertisement{NextHop: a.NextHop, Chassis: "gw3"}
	owners[a.Port] = "gw3"
	if got := v.project(routes, owners); !slices.Equal(got, []binding{b, a}) {
		t.Fatal("valid owner failover rejected")
	}
	for _, ip := range []string{"192.0.2.1", "192.0.2.23", "192.0.2.63", "192.0.2.100", "10.0.10.10", "100.65.0.1", "192.0.2.38/32"} {
		s[nat]["n0"]["external_ip"] = []string{ip}
		routes[ip] = routes[a.IP]
		if got := v.project(routes, owners); !slices.Equal(got, []binding{b}) {
			t.Fatalf("unauthorized sender %s accepted: %v", ip, got)
		}
	}
}

func TestAmbiguousPeers(t *testing.T) {
	for name, mutate := range map[string]func(snapshot){
		"VRF":      func(s snapshot) { s[router]["v1"]["options:dynamic-routing-vrf-id"] = []string{"177"} },
		"MAC":      func(s snapshot) { s[lrp]["p1"]["mac"] = s[lrp]["p0"]["mac"] },
		"next hop": func(s snapshot) { s[lrp]["p1"]["networks"] = s[lrp]["p0"]["networks"] },
	} {
		t.Run(name, func(t *testing.T) {
			c := sample()
			s := fixture(t, c, tenants())
			mutate(s)
			if got := project(t, c, s); len(got) != 0 {
				t.Fatalf("ambiguous %s accepted: %v", name, got)
			}
		})
	}
}

func TestMultiPrefixSNAT(t *testing.T) {
	c := sample()
	s := fixture(t, c, tenants())
	a := tenants()[0]
	s[nat]["n0"]["type"] = []string{"snat"}
	s[nat]["n0"]["logical_ip"] = []string{"10.0.0.0/24"}
	s[nat]["n2"] = row{"_uuid": {"n2"}, "type": {"snat"}, "gateway_port": {"p0"}, "external_ip": {a.IP}, "logical_ip": {"10.1.0.0/24"}}
	s[router]["v0"]["nat"] = []string{"n0", "n2"}
	if got := project(t, c, s); !slices.Contains(got, a) {
		t.Fatal("multi-prefix SNAT rejected")
	}
	s[nat]["n2"]["logical_ip"] = s[nat]["n0"]["logical_ip"]
	if got := project(t, c, s); slices.Contains(got, a) {
		t.Fatal("ambiguous SNAT accepted")
	}
}

func TestControlCarrierAndIdle(t *testing.T) {
	c := sample()
	s := fixture(t, c, nil)
	p, _, installed, err := c.inspect(s)
	if err != nil || !installed {
		t.Fatalf("idle edge: %v", err)
	}
	if p.proxy.one("options:arp_proxy") != "" || len(p.transitACLs) != 2 {
		t.Fatal("idle public mapping or permission")
	}
	for _, obj := range p.parts {
		if obj.table == route && obj.fields.one("ip_prefix") != "0.0.0.0/0" ||
			obj.table == policy && obj.fields.one("action") != "drop" ||
			obj.table == acl && obj.fields.one("action") != "drop" && obj.fields.one("match") != "arp" {
			t.Fatalf("idle permissive rule %v", obj)
		}
	}
	for _, col := range []string{"tag", "tag_request"} {
		s[lsp]["guest"] = row{"name": {"guest"}, "type": {"localnet"}, "options:network_name": {c.Provider}, col: {strconv.Itoa(c.ControlVLAN)}}
		if _, _, _, err := c.inspect(s); err == nil {
			t.Fatalf("control VLAN %s exposed", col)
		}
		s[lsp]["guest"]["options:network_name"] = []string{"different"}
		if _, _, _, err := c.inspect(s); err != nil {
			t.Fatalf("unrelated provider blocked: %v", err)
		}
	}
}

func TestRevisionCAS(t *testing.T) {
	c := sample()
	s := fixture(t, c, tenants())
	p, sw, _, err := c.inspect(s)
	if err != nil {
		t.Fatal(err)
	}
	v := &Snapshot{cfg: c, state: s, sw: sw, plan: p}
	if err := v.Sync(t.Context(), "", "", nil, nil); err == nil {
		t.Fatal("accepted empty writer")
	}
	if _, err := v.barrier(); err == nil {
		t.Fatal("accepted missing nb_cfg")
	}
	s[global]["g"] = row{"nb_cfg": {"103"}}
	if cfg, err := v.barrier(); err != nil || cfg != 103 {
		t.Fatalf("bad nb_cfg %d: %v", cfg, err)
	}
	for _, bindings := range [][]binding{nil, tenants()} {
		args := v.updateArgs(projection{writer: "new", revision: "next", bindings: bindings})
		id := strings.TrimPrefix(p.transitPort, "@")
		want := []string{"--", "wait-until", lsp, id, revisionKey + "=revision", "--", "remove", lsp, id, "external_ids", "fabric_handoff_revision", "--", "set", lsp, id}
		if len(args) < len(want) || !slices.Equal(want, args[:len(want)]) || !slices.Contains(args, revisionKey+`="next"`) {
			t.Fatalf("no atomic CAS: %v", args)
		}
		if slices.Contains(args, "create") != (bindings == nil) {
			t.Fatalf("promotion rewrote routes or withdrawal skipped graph: %v", args)
		}
	}
}

// Another revision fails even if everything else agrees. A write that did
// not certainly succeed leaves nothing for Check to accept.
func TestCheckRequiresTheExpectedRevision(t *testing.T) {
	c := sample()
	routes, owners := advertisements()
	view := func(revision string) *Snapshot {
		sorted := tenants()
		slices.Reverse(sorted) // by address, as project returns them
		s := fixture(t, c, sorted)
		s[global]["g"] = row{"_uuid": {"g"}, "nb_cfg": {"7"}}
		p, sw, _, err := c.inspect(s)
		if err != nil {
			t.Fatal(err)
		}
		p.revision, p.writer = revision, writerID("writer")
		return &Snapshot{cfg: c, state: s, sw: sw, plan: p, expected: revision}
	}
	v := view("one")
	changed := func(want int64, current *Snapshot, routes map[string]Advertisement) {
		t.Helper()
		if seq, err := v.Check(current, "writer", routes, owners); !errors.Is(err, ErrProjectionChanged) || seq != want {
			t.Fatalf("changed projection: %d %v, want %d", seq, err, want)
		}
	}
	changed(0, view("one"), nil) // nothing established yet
	if err := v.Sync(t.Context(), "", "writer", routes, owners); err != nil {
		t.Fatalf("no-op Sync wrote: %v", err)
	}
	// Withdrawn since the evidence for Sync, but still the graph it left.
	changed(7, view("one"), nil)
	// The same revision with any other graph was not left by Sync.
	other := view("one")
	other.plan.bindings = other.plan.bindings[1:]
	changed(0, other, routes)
	changed(0, other, nil)
	if seq, err := v.Check(view("one"), "writer", routes, owners); err != nil || seq != 7 {
		t.Fatalf("matching revision refused: %d %v", seq, err)
	}
	if _, err := v.Check(view("two"), "writer", routes, owners); err == nil {
		t.Fatal("foreign revision accepted")
	}
	if err := v.Sync(t.Context(), "", "writer", nil, owners); err == nil {
		t.Fatal("write without a database succeeded")
	}
	for _, revision := range []string{"one", ""} {
		if _, err := v.Check(view(revision), "writer", nil, owners); err == nil {
			t.Fatal("accepted a graph after a failed write")
		}
	}
}

func TestExclusivePortForwardSNAT(t *testing.T) {
	const owner = "external_ids:network.cloudyfolks.io/owner"
	c := sample()
	a, b := tenants()[0], tenants()[1]
	a.PortForward = true
	vip := "vips:" + a.IP + ":443"
	for name, mutate := range map[string]func(snapshot){
		"legacy": nil,
		"migrated": func(s snapshot) {
			s[nat]["n0"][owner] = []string{"program/InternetGateway/ns/router/uid"}
			s[lb]["pf"][owner] = []string{"portforward/ElasticIP/ns/frontend/uid"}
		},
		"floating NAT":     func(s snapshot) { s[nat]["n0"]["type"] = []string{"dnat_and_snat"} },
		"foreign NAT":      func(s snapshot) { s[nat]["n0"][owner] = []string{"program/ElasticIP/ns/frontend/uid"} },
		"foreign listener": func(s snapshot) { s[lb]["pf"][owner] = []string{"program/LoadBalancer/ns/other/uid"} },
		"router-only Service": func(s snapshot) {
			s[lb]["pf"]["external_ids:fabric.cloudyfolks.io/vip-owner/"+a.IP+":443/ns/service"] = []string{"uid||10.0.0.10:8443"}
		},
		"shared router": func(s snapshot) { s[router]["v1"]["load_balancer"] = []string{"pf"} },
		"cross router": func(s snapshot) {
			delete(s[router]["v0"], "load_balancer")
			s[router]["v1"]["load_balancer"] = []string{"pf"}
		},
		"shared switch": func(s snapshot) { s[ls]["guest"] = row{"load_balancer": {"pf"}} },
		"shared group":  func(s snapshot) { s[lbGroup]["guest"] = row{"load_balancer": {"pf"}} },
		"duplicate listener": func(s snapshot) {
			s[lb]["second"] = row{"protocol": {"tcp"}, vip: {"10.0.0.99:443"}}
			s[router]["v0"]["load_balancer"] = []string{"pf", "second"}
		},
		"without lb export":  func(s snapshot) { s[lrp]["lan0"]["options:dynamic-routing-redistribute"] = []string{"nat"} },
		"without nat export": func(s snapshot) { s[lrp]["lan0"]["options:dynamic-routing-redistribute"] = []string{"lb"} },
		"zero port":          func(s snapshot) { s[lb]["pf"]["vips:"+a.IP+":0"] = []string{"10.0.0.10:443"} },
		"wildcard":           func(s snapshot) { s[lb]["pf"]["vips:"+a.IP] = []string{"10.0.0.10"} },
	} {
		t.Run(name, func(t *testing.T) {
			s := fixture(t, c, tenants())
			s[nat]["n0"]["type"] = []string{"snat"}
			s[nat]["n0"]["logical_ip"] = []string{"10.0.0.0/24"}
			s[lb]["pf"] = row{vip: {"10.0.0.10:8443"}}
			s[router]["v0"]["load_balancer"] = []string{"pf"}
			if mutate != nil {
				mutate(s)
			}
			want := []binding{b}
			if name == "legacy" || name == "migrated" {
				want = append(want, a)
			}
			if got := project(t, c, s); !slices.Equal(got, want) {
				t.Fatalf("expected %v, got %v", want, got)
			}
		})
	}
}

func TestGatewayPreference(t *testing.T) {
	c := sample()
	s := fixture(t, c, tenants())
	p, sw, _, err := c.inspect(s)
	if err != nil {
		t.Fatal(err)
	}
	view := &Snapshot{cfg: c, state: s, sw: sw, plan: p}
	for _, input := range [][2]string{{"", "gw2"}, {"writer", "other"}} {
		if err := view.Promote(t.Context(), "", input[0], input[1]); err == nil {
			t.Fatal("invalid promotion")
		}
	}
	next := p.projection
	next.preferred = "gw3"
	next.revision = "replacement"
	args := view.updateArgs(next)
	if slices.Contains(args, "create") || slices.Contains(args, "destroy") || !slices.Contains(args, preferredKey+`="gw3"`) {
		t.Fatalf("unsafe promotion: %v", args)
	}
	updated := c.build(p.wire, next)
	if p.attachment.one(planKey) != updated.attachment.one(planKey) {
		t.Fatal("promotion changed immutable manifest")
	}
	attachment, _ := s.named(lsp, "transit-edge")
	attachment[preferredKey] = []string{"gw3"}
	if _, _, _, err := c.inspect(s); err == nil {
		t.Fatal("preference/priority mismatch accepted")
	}
	for i, priority := range []string{"2", "1", "3"} {
		gw, _ := s.named(gateway, "edge-dc_"+c.Chassis[i])
		gw["priority"] = []string{priority}
	}
	if _, _, _, err := c.inspect(s); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := c.inspectWithdrawal(s); err != nil || !ok {
		t.Fatalf("cannot remove promoted gateway: %v", err)
	}
	attachment[preferredKey] = []string{"other"}
	if _, _, _, err := c.inspect(s); err == nil {
		t.Fatal("foreign preference accepted")
	}
}

// A returning host must not take the edge back from the one that replaced it.
func TestFailoverKeepsTheEdge(t *testing.T) {
	c := sample()
	routes, owners := advertisements()
	view := func(preferred string) *Snapshot {
		sorted := tenants()
		slices.Reverse(sorted) // by address, as project returns them
		s := fixture(t, c, sorted)
		s[global]["g"] = row{"_uuid": {"g"}, "nb_cfg": {"7"}}
		p, sw, _, err := c.inspect(s)
		if err != nil {
			t.Fatal(err)
		}
		p.revision, p.writer, p.preferred = "one", writerID("writer"), preferred
		return &Snapshot{cfg: c, state: s, sw: sw, plan: p, expected: "one"}
	}
	for holder, writes := range map[string]bool{"": false, "gw1": false, "stranger": false, "gw2": true} {
		owners[c.Name+"-dc"] = holder
		v := view("gw1")
		if err := v.Sync(t.Context(), "", "writer", routes, owners); (err != nil) != writes {
			t.Fatalf("edge on %q, preferred gw1: %v", holder, err)
		}
	}
	owners[c.Name+"-dc"] = "gw2"
	v := view("gw2")
	if err := v.Sync(t.Context(), "", "writer", routes, owners); err != nil {
		t.Fatalf("kept edge written again: %v", err)
	}
	// What a Sync that moved the preference from gw1 to gw2 leaves behind.
	v.plan.preferred = "gw1"
	if seq, err := v.Check(view("gw2"), "writer", routes, owners); err != nil || seq != 7 {
		t.Fatalf("own preference refused: %d %v", seq, err)
	}
	if _, err := v.Check(view("gw1"), "writer", routes, owners); err == nil {
		t.Fatal("old preference accepted")
	}
}

func TestMaintenanceOutlastsARecompute(t *testing.T) {
	round, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if a, b := patience(round), patience(context.WithoutCancel(round)); a != "8" || b != "60" {
		t.Fatalf("a round gives up after %s s and maintenance after %s s", a, b)
	}
}
