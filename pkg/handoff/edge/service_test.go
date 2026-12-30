package edge

import (
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"
)

func serviceConfig() Config {
	c := sample()
	c.Service = &Service{
		IP: "192.0.2.2", Network: "100.90.0.0/24", Namespace: "traefik", Name: "traefik",
		UID: "8c29e033-1973-4f4a-9c2a-a51fafbd42c8", Lease: "kubevip-traefik", Interface: "vip-edge", Device: "vip198",
	}
	return c
}

func serviceRoutes(c Config) (map[string]Advertisement, map[string]string) {
	routes, owners := advertisements()
	owners[c.Name+"-dc"] = "gw3"
	routes[c.Service.IP] = Advertisement{NextHop: "100.70.0.21", Chassis: "gw1", Service: true}
	return routes, owners
}

// Runs in TestRoundtrip after removing the previous edge. VPC B and
// the tenant transit are still present in the disposable NB database.
func serviceRoundtrip(t *testing.T, db string) {
	c := serviceConfig()
	ctx := t.Context()
	run := func(args ...string) {
		t.Helper()
		if _, err := nb(ctx, db, args...); err != nil {
			t.Fatal(err)
		}
	}
	read := func(want string) *Snapshot {
		t.Helper()
		view, err := c.Snapshot(ctx, db)
		if err != nil {
			t.Fatal(err)
		}
		if view.ServiceOwner() != want {
			t.Fatalf("service owner %q, want %q", view.ServiceOwner(), want)
		}
		return view
	}
	for range 2 {
		if err := c.Prepare(ctx, db); err != nil {
			t.Fatal(err)
		}
	}
	v := read("")
	routes, owners := serviceRoutes(c)
	sync := func(want string) {
		t.Helper()
		if err := v.Sync(ctx, db, "writer", routes, owners); err != nil {
			t.Fatal(err)
		}
		if v.ServiceOwner() != "" {
			t.Fatalf("Sync alone yielded service owner %q", v.ServiceOwner())
		}
		wrote := v.expected != v.plan.revision
		if seq, err := fresh(t, v, db, "writer", routes, owners); err != nil || seq < v.Advanced() || wrote != (v.Advanced() > 0) {
			t.Fatalf("sequence %d after a write %t that needs %d: %v", seq, wrote, v.Advanced(), err)
		}
		if v.ServiceOwner() != want {
			t.Fatalf("Check yielded %q, want %q", v.ServiceOwner(), want)
		}
		v = read(want)
		if !slices.Equal(v.plan.bindings, []binding{tenants()[1]}) {
			t.Fatal("tenant projection changed")
		}
	}
	ip := c.Service.IP
	sync("gw1")
	sync("gw1")
	// Changes since the evidence for Sync. One of a tenant leaves the
	// service alone, one of the service leaves nobody to grant it to.
	if err := v.Sync(ctx, db, "writer", routes, owners); err != nil {
		t.Fatal(err)
	}
	for want, later := range map[string]map[string]Advertisement{"gw1": {ip: routes[ip]}, "": maps.Clone(routes)} {
		if want == "" {
			delete(later, ip)
		}
		if seq, err := fresh(t, v, db, "writer", later, owners); !errors.Is(err, ErrProjectionChanged) || seq <= 0 || v.ServiceOwner() != want {
			t.Fatalf("change during a round: %d %v, service owner %q, want %q", seq, err, v.ServiceOwner(), want)
		}
	}
	old, _ := v.state.named(lsp, c.Service.Port(0))
	owners[c.Name+"-dc"] = "gw2"
	if _, err := fresh(t, v, db, "writer", routes, owners); !errors.Is(err, ErrProjectionChanged) || v.ServiceOwner() != "" {
		t.Fatalf("changed DC owner accepted: %v", err)
	}
	sync("gw1")
	routes[ip] = Advertisement{NextHop: "100.70.0.23", Chassis: "gw3", Service: true}
	sync("gw3")
	current, _ := v.state.named(lsp, c.Service.Port(0))
	if old.one("_uuid") != current.one("_uuid") {
		t.Fatal("listener switch port replaced")
	}
	run("lb-add", "conflict", ip+":443", "192.0.2.66:80", "tcp")
	if _, err := fresh(t, v, db, "writer", routes, owners); !errors.Is(err, ErrProjectionChanged) || v.ServiceOwner() != "" {
		t.Fatalf("unrelated Service VIP accepted: %v", err)
	}
	v = read("")
	sync("")
	run("lb-del", "conflict")
	v = read("")
	sync("gw3")
	run("lr-route-add", tenants()[1].Router, ip+"/32", "100.70.0.1")
	if _, err := fresh(t, v, db, "writer", routes, owners); !errors.Is(err, ErrProjectionChanged) || v.ServiceOwner() != "" {
		t.Fatalf("competing tenant VIP route accepted: %v", err)
	}
	v = read("")
	sync("")
	run("lr-route-del", tenants()[1].Router, ip+"/32")
	v = read("")
	sync("gw3")
	if err := v.Promote(ctx, db, "successor", "gw2"); err != nil {
		t.Fatal(err)
	}
	v = read("")
	sync("gw3")
	delete(routes, ip)
	sync("")
	routes[ip] = Advertisement{NextHop: "100.70.0.21", Chassis: "gw1", Service: true}
	sync("gw1")
	if err := c.Prepare(ctx, db); err != nil {
		t.Fatal(err)
	}
	read("")
	for range 2 {
		if err := c.Remove(ctx, db); err != nil {
			t.Fatal(err)
		}
	}
}

func TestServiceConfig(t *testing.T) {
	c := serviceConfig()
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	s := c.Service
	if s.Address(0) != "100.90.0.6" || s.Address(2) != "100.90.0.14" || s.Gateway(2) != "100.90.0.13" ||
		s.MAC(2) != "02:00:90:00:03:02" || s.Port(0) != "fabric-vip-192-0-2-2-1" {
		t.Fatal("listener attachment addresses changed")
	}
}

func TestRejectInvalidService(t *testing.T) {
	for name, modify := range map[string]func(*Config){
		"wrong lease":         func(c *Config) { c.Service.Lease = "kubevip-other" },
		"private IP":          func(c *Config) { c.Service.IP = "10.0.10.10" },
		"off-pool address":    func(c *Config) { c.Service.IP = "192.0.2.240" },
		"presence IP":         func(c *Config) { c.Service.IP = "192.0.2.23" },
		"DC next hop":         func(c *Config) { c.Service.IP = "192.0.2.1" },
		"network address":     func(c *Config) { c.Service.IP = "192.0.2.32" },
		"broadcast":           func(c *Config) { c.Service.IP = "192.0.2.31" },
		"empty UID":           func(c *Config) { c.Service.UID = "" },
		"empty lease":         func(c *Config) { c.Service.Lease = "" },
		"lease path":          func(c *Config) { c.Service.Lease = "../../other" },
		"name path":           func(c *Config) { c.Service.Name = "x/other" },
		"invalid namespace":   func(c *Config) { c.Service.Namespace = "example.org" },
		"unmasked network":    func(c *Config) { c.Service.Network = "100.90.0.1/24" },
		"non-CGNAT":           func(c *Config) { c.Service.Network = "10.0.10.0/24" },
		"overlap transit":     func(c *Config) { c.Service.Network = "100.70.12.0/24" },
		"IPv6":                func(c *Config) { c.Service.Network = "2001:db8::/64" },
		"wrong size":          func(c *Config) { c.Service.Network = "100.90.0.0/27" },
		"interface collision": func(c *Config) { c.Service.Interface = c.Service.Device },
		"loopback":            func(c *Config) { c.Service.Device = "lo" },
		"provider bridge":     func(c *Config) { c.Service.Interface = "br-public" },
		"missing interface":   func(c *Config) { c.Service.Interface = "" },
		"long interface":      func(c *Config) { c.Service.Interface = "abcdefghijklmnop" },
		"link alias":          func(c *Config) { c.DCSwitch = c.serviceSwitch(-1) },
		"listener alias":      func(c *Config) { c.TransitSwitch = c.serviceSwitch(1) },
		"future listener":     func(c *Config) { c.TransitSwitch = c.serviceSwitch(62) },
		"ingress alias":       func(c *Config) { c.DCSwitch = c.Name + "-ingress" },
		"MAC collision":       func(c *Config) { c.TransitMAC = c.Service.MAC(0) },
	} {
		t.Run(name, func(t *testing.T) {
			c := serviceConfig()
			modify(&c)
			if c.Validate() == nil {
				t.Fatal("unusable service registration accepted")
			}
		})
	}
}

func serviceView(t *testing.T, c Config, s snapshot) *Snapshot {
	t.Helper()
	p, sw, installed, err := c.inspect(s)
	if err != nil || !installed {
		t.Fatalf("service graph rejected: %v", err)
	}
	v := &Snapshot{cfg: c, state: s, plan: p, sw: sw}
	v.serviceOwner = v.verifiedServiceOwner()
	return v
}

// After a failover the preference can be all that changes. The priorities have
// to follow it in the same write, and so has the ingress router while no
// service is granted. Otherwise the next read refuses the graph on every host.
func TestPreferenceAloneIsWrittenCompletely(t *testing.T) {
	granted := serviceBinding{Owner: "gw1", DC: "gw2", Speaker: "100.70.0.21"}
	for name, test := range map[string]struct {
		cfg     Config
		service serviceBinding
		anchor  string
	}{
		"no service": {cfg: sample()},
		"withdrawn":  {cfg: serviceConfig(), anchor: "gw3"},
		"granted":    {cfg: serviceConfig(), service: granted, anchor: granted.DC},
	} {
		t.Run(name, func(t *testing.T) {
			v := serviceView(t, test.cfg, fixtureWithService(t, test.cfg, tenants(), test.service))
			next := v.plan.projection
			next.preferred, next.revision = "gw3", "replacement"
			priorities, anchor := map[string]string{}, ""
			for op := range strings.SplitSeq(strings.Join(v.updateArgs(next), "\n"), "\n--\n") {
				f := strings.Split(op, "\n")
				if f[0] != "set" {
					continue
				}
				for _, field := range f[3:] {
					if value, ok := strings.CutPrefix(field, "priority="); ok && f[1] == gateway {
						priorities[v.state[gateway][f[2]].one("chassis_name")] = value
					}
					if value, ok := strings.CutPrefix(field, "options:chassis="); ok && f[1] == router {
						anchor = strings.Trim(value, `"`)
					}
				}
			}
			if want := map[string]string{"gw3": "3", "gw1": "2", "gw2": "1"}; !maps.Equal(priorities, want) || anchor != test.anchor {
				t.Fatalf("wrote priorities %v and ingress anchor %q, want %v and %q", priorities, anchor, want, test.anchor)
			}
		})
	}
}

func TestServiceRequiresIndependentOwnership(t *testing.T) {
	c := serviceConfig()
	ip := c.Service.IP
	routes, owners := serviceRoutes(c)
	good := serviceBinding{Owner: "gw1", DC: "gw3", Speaker: "100.70.0.21"}
	s := fixtureWithService(t, c, tenants(), good)
	v := serviceView(t, c, s)
	if v.ServiceOwner() != good.Owner || v.projectService(routes, owners) != good {
		t.Fatal("valid service not recognized")
	}
	for name, ad := range map[string]Advertisement{
		"withdrawn":       {},
		"tenant path":     {NextHop: good.Speaker, Chassis: good.Owner},
		"unknown owner":   {NextHop: good.Speaker, Chassis: "bad", Service: true},
		"missing owner":   {NextHop: good.Speaker, Service: true},
		"offlink speaker": {NextHop: "10.0.10.10", Chassis: good.Owner, Service: true},
		"missing speaker": {Chassis: good.Owner, Service: true},
		"transit gateway": {NextHop: "100.70.0.1", Chassis: good.Owner, Service: true},
		"tenant LRP":      {NextHop: tenants()[0].NextHop, Chassis: good.Owner, Service: true},
	} {
		t.Run(name, func(t *testing.T) {
			paths, redirect := serviceRoutes(c)
			paths[ip] = ad
			if v.projectService(paths, redirect) != (serviceBinding{}) || !slices.Equal(v.project(paths, redirect), []binding{tenants()[1], tenants()[0]}) {
				t.Fatal("invalid origin authorized or unrelated tenant lost")
			}
		})
	}
	delete(owners, c.Name+"-dc")
	if v.projectService(routes, owners) != (serviceBinding{}) {
		t.Fatal("missing DC owner accepted")
	}

	// A fully valid tenant NAT and corresponding advertisement still cannot
	// acquire a withdrawn service address.
	bs := tenants()
	bs[0].IP = ip
	s = fixture(t, c, bs[1:])
	tenant := bs[1]
	s[nat]["n0"]["external_ip"] = []string{ip}
	paths := map[string]Advertisement{ip: {NextHop: tenant.NextHop, Chassis: "gw2"}}
	if c.validateBindings(bs) == nil || len(serviceView(t, c, s).project(paths, owners)) != 0 {
		t.Fatal("registered service used for a tenant")
	}
}

func TestServiceConflictWithdrawsVIP(t *testing.T) {
	c := serviceConfig()
	ip := c.Service.IP
	routes, owners := serviceRoutes(c)
	good := serviceBinding{Owner: "gw1", DC: "gw3", Speaker: "100.70.0.21"}
	tenantRoute := func(prefix string) func(snapshot) {
		return func(s snapshot) {
			s[route]["rival"] = row{"_uuid": {"rival"}, "ip_prefix": {prefix}, "nexthop": {"100.70.0.1"}}
			vpc := s[router]["v0"]
			vpc["static_routes"] = append(vpc["static_routes"], "rival")
		}
	}
	for _, prefix := range []string{"192.0.2.0/24", "192.0.2.20/32"} {
		s := fixtureWithService(t, c, tenants(), good)
		tenantRoute(prefix)(s)
		v := serviceView(t, c, s)
		if v.ServiceOwner() != good.Owner || v.projectService(routes, owners) != good {
			t.Fatalf("unrelated route %q withdrew service", prefix)
		}
	}
	for name, conflict := range map[string]func(snapshot){
		"tenant host route": tenantRoute(ip),
		"tenant /32 route":  tenantRoute(ip + "/32"),
		"NAT":               func(s snapshot) { s[nat]["rival"] = row{"external_ip": {ip}} },
		"frontend":          func(s snapshot) { s[lb]["rival"] = row{"vips:" + ip + ":8443": {"192.0.2.5"}} },
		"wildcard":          func(s snapshot) { s[lb]["rival"] = row{"vips:" + ip: {"192.0.2.5"}} },
		"VRF": func(s snapshot) {
			s[router]["rival"] = row{"options:dynamic-routing": {"true"}, "options:dynamic-routing-vrf-id": {"198"}}
		},
		"router port": func(s snapshot) { s[lrp]["rival"] = row{"networks": {ip + "/32"}} },
		"proxy ARP":   func(s snapshot) { s[lsp]["rival"] = row{"options:arp_proxy": {"02:00:00:00:00:10 192.0.2.0/27"}} },
	} {
		t.Run(name, func(t *testing.T) {
			s := fixtureWithService(t, c, tenants(), good)
			conflict(s)
			v := serviceView(t, c, s)
			if v.ServiceOwner() != "" || v.projectService(routes, owners) != (serviceBinding{}) {
				t.Fatal("rival claim ignored")
			}
			if !slices.Equal(v.project(routes, owners), []binding{tenants()[1], tenants()[0]}) {
				t.Fatal("lost unrelated VPC routes")
			}
		})
	}
}

func TestServiceGraphIsolation(t *testing.T) {
	c := serviceConfig()
	grant := serviceBinding{Owner: "gw1", DC: "gw3", Speaker: "100.70.0.21"}
	s := fixtureWithService(t, c, tenants(), grant)
	v := serviceView(t, c, s)
	ingress, _ := s.named(router, c.Name+"-ingress")
	if ingress.one("options:chassis") != grant.DC || v.plan.preferred == grant.DC {
		t.Fatal("service path not anchored to actual DC owner")
	}
	want := map[string]string{"edge": "100.90.0.2", "edge-ingress": "100.90.0.6"}
	for _, lr := range s[router] {
		for _, id := range lr["static_routes"] {
			r := s[route][id]
			if r.one("ip_prefix") != c.Service.IP+"/32" {
				continue
			}
			if hop := want[lr.one("name")]; hop == "" || r.one("nexthop") != hop {
				t.Fatalf("unexpected VIP route %v", r)
			}
			delete(want, lr.one("name"))
		}
	}
	if len(want) != 0 {
		t.Fatal("missing VIP route")
	}
	if !strings.HasSuffix(v.plan.proxy.one("options:arp_proxy"), " "+c.Service.IP) {
		t.Fatal("VIP ARP omitted")
	}
	for _, obj := range v.plan.parts {
		r := obj.fields
		if obj.table == route && r.one("nexthop") == grant.Speaker {
			t.Fatal("listener routed to control plane")
		}
		if obj.table == policy && r.one("priority") == "2200" {
			match := r.one("match")
			if !strings.Contains(match, c.Service.IP) || !strings.Contains(match, "{80,443}") ||
				strings.Contains(match, grant.Speaker) || strings.Contains(match, "-vip-2-") || strings.Contains(match, "-vip-3-") {
				t.Fatalf("unsafe listener policy %s", match)
			}
		}
		if obj.table == policy && r.one("priority") == "2000" && strings.Contains(r.one("match"), c.Service.IP) {
			t.Fatal("service inherited VPC policy")
		}
	}
	// A withdrawn address has no default escape on any port.
	idle := serviceView(t, c, fixture(t, c, tenants()))
	if strings.Contains(idle.plan.proxy.one("options:arp_proxy"), c.Service.IP) {
		t.Fatal("withdrawn VIP still answers ARP")
	}
	for _, obj := range idle.plan.parts {
		if obj.table == route && obj.fields.one("ip_prefix") == c.Service.IP+"/32" ||
			obj.table == policy && obj.fields.one("priority") == "2200" {
			t.Fatal("stale service permissions")
		}
	}
}

func TestServiceGraphRejectsDrift(t *testing.T) {
	c := serviceConfig()
	good := serviceBinding{Owner: "gw1", DC: "gw3", Speaker: "100.70.0.21"}
	named := func(s snapshot, table, name string) row {
		r, _ := s.named(table, name)
		return r
	}
	for name, mutate := range map[string]func(snapshot){
		"wrong anchor":            func(s snapshot) { named(s, router, c.Name+"-ingress")["options:chassis"] = []string{"gw1"} },
		"stolen attachment":       func(s snapshot) { named(s, lsp, c.Service.Port(0))["options:requested-chassis"] = []string{"gw2"} },
		"missing source security": func(s snapshot) { delete(named(s, lsp, c.Service.Port(1)), "port_security") },
		"unexpected DHCP":         func(s snapshot) { named(s, lsp, c.Service.Port(2))["dhcpv4_options"] = []string{"dhcp"} },
		"second switch reference": func(s snapshot) { s[ls]["rival"] = row{"ports": named(s, lsp, c.Service.Port(0))["_uuid"]} },
		"second LRP reference": func(s snapshot) {
			s[router]["rival"] = row{"ports": named(s, lrp, c.serviceSwitch(0)+"-gateway")["_uuid"]}
		},
		"extra patch": func(s snapshot) {
			s[lsp]["rival"] = row{"name": {"rival"}, "type": {"router"}, "options:router-port": {c.serviceSwitch(0) + "-gateway"}}
		},
		"unknown switch port": func(s snapshot) { sw := named(s, ls, c.serviceSwitch(2)); sw["ports"] = append(sw["ports"], "rival") },
		"missing reservation": func(s snapshot) { delete(named(s, lsp, "transit-edge"), serviceKey) },
		"invalid holder": func(s snapshot) {
			named(s, lsp, "transit-edge")[serviceKey] = []string{`{"owner":"bad","dc":"gw3","speaker":"100.70.0.21"}`}
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := fixtureWithService(t, c, tenants(), good)
			mutate(s)
			if _, _, _, err := c.inspect(s); err == nil {
				t.Fatal("compromised service graph accepted")
			}
		})
	}
}
