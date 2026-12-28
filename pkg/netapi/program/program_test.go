package program

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/ovn-kubernetes/libovsdb/ovsdb"
	"github.com/stretchr/testify/require"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/netapitest"
	"github.com/cloudyfolks-io/fabric/pkg/ovs"
	ovsclient "github.com/cloudyfolks-io/fabric/pkg/ovsdb/client"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnsb"
)

var (
	ctx = context.Background()
	eip = netapi.Owner{Kind: "ElasticIP", Namespace: "a", Name: "web", UID: "uid-1"}
	lbo = netapi.Owner{Kind: "LoadBalancer", Namespace: "a", Name: "web", UID: "uid-2"}
)

const (
	router = "a.net.0123456789abcdef"
	subnet = "a.sub.0123456789abcdef"
)

func newNB(t *testing.T) (*ovs.OVNNbClient, *netapitest.Fixture) {
	t.Helper()
	f := netapitest.NewDeps(t)
	require.NoError(t, f.OVN.CreateLogicalRouter(router))
	require.NoError(t, f.OVN.CreateBareLogicalSwitch(subnet))
	return f.OVN, f
}

func newProgrammer(t *testing.T, options ...Option) (netapi.Programmer, *ovs.OVNNbClient, *netapitest.Fixture) {
	t.Helper()
	nb, f := newNB(t)
	return New(nb, f.Deps.Config, options...), nb, f
}

// rows is what the database holds, so that tests compare it before and after.
type rows struct {
	nats   []ovnnb.NAT
	lbs    []ovnnb.LoadBalancer
	checks []ovnnb.LoadBalancerHealthCheck
}

func read(t *testing.T, nb *ovs.OVNNbClient) rows {
	t.Helper()
	var r rows
	all, err := nb.ListNats(router, "", "", nil)
	require.NoError(t, err)
	for _, nat := range all {
		r.nats = append(r.nats, *nat)
	}
	slices.SortFunc(r.nats, func(a, b ovnnb.NAT) int { return strings.Compare(a.Type+a.LogicalIP, b.Type+b.LogicalIP) })
	r.lbs, err = nb.ListLoadBalancers(nil)
	require.NoError(t, err)
	slices.SortFunc(r.lbs, func(a, b ovnnb.LoadBalancer) int { return strings.Compare(a.Name, b.Name) })
	r.checks, err = nb.ListLoadBalancerHealthChecks(nil)
	require.NoError(t, err)
	return r
}

func routerLBs(t *testing.T, nb *ovs.OVNNbClient) []string {
	t.Helper()
	lr, err := nb.GetLogicalRouter(router, false)
	require.NoError(t, err)
	return lr.LoadBalancer
}

func switchLBs(t *testing.T, nb *ovs.OVNNbClient) []string {
	t.Helper()
	ls, err := nb.GetLogicalSwitch(subnet, false)
	require.NoError(t, err)
	return ls.LoadBalancer
}

func fip(logical string) netapi.NAT {
	return netapi.NAT{
		Router: router, Type: ovnnb.NATTypeDNATAndSNAT, ExternalIP: "203.0.113.3", LogicalIP: logical,
		LogicalMAC: "00:00:5e:00:53:01", LogicalPort: "pod.a", ExternalNetwork: "public",
	}
}

func snat(cidr string) netapi.NAT {
	return netapi.NAT{Router: router, Type: ovnnb.NATTypeSNAT, ExternalIP: "203.0.113.4", LogicalIP: cidr, ExternalNetwork: "public"}
}

func balancer(backends ...netapi.Backend) netapi.LB {
	return netapi.LB{Router: router, Switches: []string{subnet}, VIP: "203.0.113.5:80", Protocol: "TCP", Backends: backends}
}

func checked() netapi.LB {
	lb := balancer(
		netapi.Backend{Address: "10.0.0.5", Port: 8080, LogicalPort: "one.a"},
		netapi.Backend{Address: "10.0.0.6", Port: 8080, LogicalPort: "two.a"},
	)
	lb.ClientIPAffinity = true
	lb.Check = &netapi.Check{Interval: 2, Timeout: 10, Success: 1, Failure: 4, SourceIP: map[string]string{"10.0.0.5": "10.0.0.200", "10.0.0.6": "10.0.0.200"}}
	return lb
}

func TestApplyWritesTheRowsOfTheOwnerOnce(t *testing.T) {
	p, nb, _ := newProgrammer(t)

	require.NoError(t, p.Apply(ctx, eip, []netapi.NAT{fip("10.0.0.5"), snat("10.0.0.0/24")}, []netapi.LB{checked()}))

	got := read(t, nb)
	require.Len(t, got.nats, 2)
	for _, nat := range got.nats {
		require.Equal(t, eip.Value(netapi.WriterProgram), nat.ExternalIDs[netapi.OwnerKey])
	}
	require.Equal(t, "pod.a", *got.nats[0].LogicalPort)
	require.Equal(t, "00:00:5e:00:53:01", *got.nats[0].ExternalMAC)
	require.Nil(t, got.nats[1].LogicalPort)

	require.Len(t, got.lbs, 1)
	lb := got.lbs[0]
	require.Equal(t, eip.Value(netapi.WriterProgram), lb.ExternalIDs[netapi.OwnerKey])
	require.Equal(t, "tcp", *lb.Protocol)
	require.Equal(t, map[string]string{"203.0.113.5:80": "10.0.0.5:8080,10.0.0.6:8080"}, lb.Vips)
	require.Equal(t, "10800", lb.Options["affinity_timeout"])
	require.ElementsMatch(t, []string{"ip_src", "ipv6_src"}, lb.SelectionFields)
	require.Equal(t, map[string]string{"10.0.0.5": "one.a:10.0.0.200", "10.0.0.6": "two.a:10.0.0.200"}, lb.IPPortMappings)
	require.Len(t, got.checks, 1)
	require.Equal(t, "203.0.113.5:80", got.checks[0].Vip)
	require.Equal(t, map[string]string{"interval": "2", "timeout": "10", "success_count": "1", "failure_count": "4"}, got.checks[0].Options)
	require.Equal(t, []string{got.checks[0].UUID}, lb.HealthCheck)
	require.Equal(t, []string{lb.UUID}, routerLBs(t, nb))
	require.Equal(t, []string{lb.UUID}, switchLBs(t, nb))

	require.NoError(t, p.Apply(ctx, eip, []netapi.NAT{fip("10.0.0.5"), snat("10.0.0.0/24")}, []netapi.LB{checked()}))
	require.Equal(t, got, read(t, nb))
}

func TestApplyChangesRowsInPlace(t *testing.T) {
	p, nb, _ := newProgrammer(t)
	require.NoError(t, p.Apply(ctx, eip, []netapi.NAT{fip("10.0.0.5"), snat("10.0.0.0/24")}, []netapi.LB{checked()}))
	before := read(t, nb)

	moved := fip("10.0.0.9")
	moved.LogicalPort, moved.LogicalMAC = "", ""
	plain := balancer(netapi.Backend{Address: "10.0.0.7", Port: 8080})
	require.NoError(t, p.Apply(ctx, eip, []netapi.NAT{moved}, []netapi.LB{plain}))

	after := read(t, nb)
	require.Len(t, after.nats, 1)
	require.Equal(t, before.nats[0].UUID, after.nats[0].UUID)
	require.Equal(t, "10.0.0.9", after.nats[0].LogicalIP)
	require.Nil(t, after.nats[0].LogicalPort)
	require.Nil(t, after.nats[0].ExternalMAC)
	require.Len(t, after.lbs, 1)
	require.Equal(t, before.lbs[0].UUID, after.lbs[0].UUID)
	require.Equal(t, map[string]string{"203.0.113.5:80": "10.0.0.7:8080"}, after.lbs[0].Vips)
	require.Empty(t, after.lbs[0].Options["affinity_timeout"])
	require.Empty(t, after.lbs[0].SelectionFields)
	require.Empty(t, after.lbs[0].IPPortMappings)
	require.Empty(t, after.lbs[0].HealthCheck)
}

// engineRows makes rows as the handlers of OvnFip, OvnSnatRule and OvnDnatRule do.
func engineRows(t *testing.T, nb *ovs.OVNNbClient) {
	t.Helper()
	require.NoError(t, nb.AddNat(router, ovnnb.NATTypeDNATAndSNAT, "203.0.113.3", "10.0.0.5", "00:00:5e:00:53:01", "pod.a", "", map[string]string{"stateless": "false"}))
	require.NoError(t, nb.AddNat(router, ovnnb.NATTypeSNAT, "203.0.113.4", "10.0.0.0/24", "", "", "", nil))
	require.NoError(t, nb.CreateLoadBalancer("dnat-web", "tcp"))
	require.NoError(t, nb.LoadBalancerAddVip("dnat-web", "203.0.113.5:80", "10.0.0.5:8080"))
	require.NoError(t, nb.LogicalRouterUpdateLoadBalancers(router, "insert", "dnat-web"))
}

func adoptedLB() netapi.LB {
	lb := balancer(netapi.Backend{Address: "10.0.0.5", Port: 8080})
	lb.Switches = nil
	return lb
}

func TestApplyAdoptsTheRowsOfTheEngine(t *testing.T) {
	p, nb, _ := newProgrammer(t)
	engineRows(t, nb)
	before := read(t, nb)

	require.NoError(t, p.Apply(ctx, eip, []netapi.NAT{fip("10.0.0.5"), snat("10.0.0.0/24")}, []netapi.LB{adoptedLB()}))

	after := read(t, nb)
	require.Len(t, after.nats, 2)
	require.Len(t, after.lbs, 1)
	want := before
	owner := eip.Value(netapi.WriterProgram)
	for i := range want.nats {
		want.nats[i].ExternalIDs = map[string]string{netapi.OwnerKey: owner}
	}
	want.lbs[0].ExternalIDs = map[string]string{"vendor": "kube-ovn", netapi.OwnerKey: owner}
	require.Equal(t, want.nats, after.nats)
	require.Equal(t, want.lbs, after.lbs)
}

func TestMigrateSNATRequiresTheExactUnownedTuple(t *testing.T) {
	legacy := []netapi.NAT{snat("10.0.0.0/8")}
	row := ovnnb.NAT{UUID: "old", Type: ovnnb.NATTypeSNAT, ExternalIP: legacy[0].ExternalIP, LogicalIP: legacy[0].LogicalIP}
	matches := func(name string, row ovnnb.NAT, saved []netapi.NAT) bool {
		t.Helper()
		s := state{
			routers: []ovnnb.LogicalRouter{{Name: name, Nat: []string{row.UUID}}},
			nats:    map[string]ovnnb.NAT{row.UUID: row},
		}
		rows, err := s.legacyNATs(saved)
		require.NoError(t, err)
		return rows[row.UUID]
	}
	require.True(t, matches(router, row, legacy))
	require.False(t, matches("another", row, legacy))
	require.False(t, matches(router, row, nil))
	explicit := row
	explicit.Options = map[string]string{"stateless": "false"}
	require.True(t, matches(router, explicit, legacy))
	require.False(t, matches(router, explicit, nil))
	s := state{
		routers: []ovnnb.LogicalRouter{{Name: router, Nat: []string{row.UUID}}},
		nats:    map[string]ovnnb.NAT{row.UUID: explicit},
	}
	_, err := findNAT(&s, &s.routers[0], eip, legacy[0], legacy, nil, nil)
	var refused *netapi.Refusal
	require.ErrorAs(t, err, &refused)
	for _, change := range []func(*ovnnb.NAT){
		func(r *ovnnb.NAT) { r.Type = ovnnb.NATTypeDNATAndSNAT },
		func(r *ovnnb.NAT) { r.ExternalIP = "203.0.113.5" },
		func(r *ovnnb.NAT) { r.LogicalIP = "10.1.0.0/16" },
		func(r *ovnnb.NAT) { r.ExternalIDs = eip.ExternalIDs(netapi.WriterProgram) },
		func(r *ovnnb.NAT) { r.ExternalIDs = eip.ExternalIDs(netapi.WriterSharedServices) },
	} {
		other := row
		change(&other)
		require.False(t, matches(router, other, legacy), "%+v", other)
	}
}

func TestNATAdoptionRequiresAnEngineRule(t *testing.T) {
	port, mac, set := "pod.a", "00:00:5e:00:53:01", "address-set"
	for _, want := range []netapi.NAT{snat("10.0.0.0/24"), fip("10.0.0.5")} {
		for name, change := range map[string]func(*ovnnb.NAT){
			"match":           func(r *ovnnb.NAT) { r.Match = "ip4.dst == 192.0.2.2" },
			"priority":        func(r *ovnnb.NAT) { r.Priority = 10 },
			"allowed":         func(r *ovnnb.NAT) { r.AllowedExtIPs = &set },
			"exempted":        func(r *ovnnb.NAT) { r.ExemptedExtIPs = &set },
			"ports":           func(r *ovnnb.NAT) { r.ExternalPortRange = "1024-2048" },
			"gateway":         func(r *ovnnb.NAT) { r.GatewayPort = &port },
			"MAC only":        func(r *ovnnb.NAT) { r.ExternalMAC = &mac },
			"invalid MAC":     func(r *ovnnb.NAT) { r.LogicalPort, r.ExternalMAC = &port, &port },
			"invalid owner":   func(r *ovnnb.NAT) { r.ExternalIDs = map[string]string{netapi.OwnerKey: "unknown"} },
			"foreign IDs":     func(r *ovnnb.NAT) { r.ExternalIDs = map[string]string{"controller": "other"} },
			"stateless":       func(r *ovnnb.NAT) { r.Options = map[string]string{"stateless": "true"} },
			"foreign options": func(r *ovnnb.NAT) { r.Options = map[string]string{"stateless": "false", "add_route": "true"} },
		} {
			t.Run(want.Type+"/"+name, func(t *testing.T) {
				row := ovnnb.NAT{UUID: "old", Type: want.Type, ExternalIP: want.ExternalIP, LogicalIP: want.LogicalIP}
				change(&row)
				s := state{
					routers: []ovnnb.LogicalRouter{{Name: router, Nat: []string{row.UUID}}},
					nats:    map[string]ovnnb.NAT{row.UUID: row},
				}
				var refused *netapi.Refusal
				_, err := s.legacyNATs([]netapi.NAT{want})
				require.ErrorAs(t, err, &refused)
				// Without saved status the exact-match path must be just as strict.
				_, err = findNAT(&s, &s.routers[0], eip, want, []netapi.NAT{want}, nil, nil)
				require.ErrorAs(t, err, &refused)
			})
		}
	}
	require.False(t, engineNAT(ovnnb.NAT{Type: ovnnb.NATTypeSNAT, LogicalPort: &port}))
	require.False(t, engineNAT(ovnnb.NAT{Type: ovnnb.NATTypeSNAT, LogicalIP: "10.0.0.1/24"}))
	require.False(t, engineNAT(ovnnb.NAT{Type: ovnnb.NATTypeSNAT, Options: map[string]string{"stateless": "false"}}))
	require.True(t, engineNAT(ovnnb.NAT{Type: ovnnb.NATTypeDNATAndSNAT, LogicalPort: &port, Options: map[string]string{"stateless": "false"}}))
}

func TestNATAdoptionRequiresASingleRouter(t *testing.T) {
	want := fip("10.0.0.5")
	row := ovnnb.NAT{UUID: "old", Type: want.Type, ExternalIP: want.ExternalIP, LogicalIP: want.LogicalIP}
	s := state{
		routers: []ovnnb.LogicalRouter{
			{UUID: "one", Name: router, Nat: []string{row.UUID}},
			{UUID: "two", Name: "foreign", Nat: []string{row.UUID}},
		},
		nats: map[string]ovnnb.NAT{row.UUID: row},
	}
	_, err := s.legacyNATs([]netapi.NAT{want})
	require.ErrorContains(t, err, "attached to both")
	_, err = findNAT(&s, &s.routers[0], eip, want, []netapi.NAT{want}, nil, nil)
	require.ErrorContains(t, err, "attached to both")
	delete(s.nats, row.UUID)
	_, err = s.legacyNATs([]netapi.NAT{want})
	require.ErrorContains(t, err, "missing NAT")
	_, err = findNAT(&s, &s.routers[0], eip, want, []netapi.NAT{want}, nil, nil)
	require.ErrorContains(t, err, "missing NAT")
}

func TestNATConflictsPreserveTheEntirePlan(t *testing.T) {
	gateway := netapi.Owner{Kind: "InternetGateway", Namespace: "a", Name: "out", UID: "uid-3"}
	for _, tc := range []struct {
		owner     netapi.Owner
		old, next netapi.NAT
	}{
		{gateway, snat("10.0.0.5"), snat("10.1.0.0/24")},
		{eip, fip("10.0.0.5"), fip("10.0.0.7")},
	} {
		for _, kind := range []string{"policy", "duplicate", "duplicate with owner", "duplicate with foreign owner", "duplicate with policy"} {
			t.Run(tc.old.Type+"/"+kind, func(t *testing.T) {
				p, nb, _ := newProgrammer(t)
				row := ovnnb.NAT{UUID: ovsclient.NamedUUID(), Type: tc.old.Type, ExternalIP: tc.old.ExternalIP, LogicalIP: tc.old.LogicalIP}
				if kind == "policy" {
					row.Match = "ip4.dst == 192.0.2.2"
					require.NoError(t, nb.CreateNats(router, &row))
				} else {
					duplicate := row
					duplicate.UUID = ovsclient.NamedUUID()
					duplicate.LogicalIP += "/32"
					switch kind {
					case "duplicate with owner":
						duplicate.ExternalIDs = tc.owner.ExternalIDs(netapi.WriterProgram)
					case "duplicate with foreign owner":
						duplicate.ExternalIDs = lbo.ExternalIDs(netapi.WriterProgram)
					case "duplicate with policy":
						duplicate.Priority = 10
					}
					require.NoError(t, nb.CreateNats(router, &row, &duplicate))
				}
				before := read(t, nb)
				old := []netapi.NAT{tc.old}
				for _, plan := range []netapi.NATPlan{
					{Wanted: old},
					{Legacy: old, Wanted: old},
					{Legacy: old, Wanted: []netapi.NAT{tc.next}},
					{Legacy: old, DryRun: true},
					{Legacy: old},
				} {
					var refused *netapi.Refusal
					require.ErrorAs(t, p.ApplyNATs(ctx, tc.owner, plan), &refused, "%+v", plan)
					require.Equal(t, netv1.ReasonAddressInUse, refused.Reason)
					require.Equal(t, before, read(t, nb))
				}
			})
		}
	}
}

func TestNATAdoptionLeavesSharedServicesWithTheNetwork(t *testing.T) {
	p, nb, f := newProgrammer(t)
	network := netapi.Owner{Kind: "Network", Namespace: "a", Name: "net", UID: "uid-3"}
	gateway := netapi.Owner{Kind: "InternetGateway", Namespace: "a", Name: "out", UID: "uid-4"}
	shared := snat("10.0.0.0/8")
	shared.ExternalIP, shared.ExternalNetwork = "10.241.0.10", "shared"
	require.NoError(t, nb.CreateLogicalRouterPort(router, router+"-shared", "00:00:5e:00:53:01", []string{"10.241.0.2/24"}))
	port, err := nb.GetLogicalRouterPort(router+"-shared", false)
	require.NoError(t, err)
	require.NoError(t, nb.AddNat(router, shared.Type, shared.ExternalIP, shared.LogicalIP, "", "", port.UUID, nil))
	before := read(t, nb)
	for range 2 {
		require.NoError(t, p.Apply(ctx, network, []netapi.NAT{shared}, nil))
		p = New(nb, f.Deps.Config)
	}
	after := read(t, nb)
	require.Len(t, after.nats, 1)
	require.Equal(t, before.nats[0].UUID, after.nats[0].UUID)
	require.Equal(t, &port.UUID, after.nats[0].GatewayPort)
	require.Equal(t, network.Value(netapi.WriterProgram), after.nats[0].ExternalIDs[netapi.OwnerKey])
	plan := netapi.NATPlan{Legacy: []netapi.NAT{shared}}
	require.NoError(t, p.ApplyNATs(ctx, gateway, plan))
	plan.Wanted = []netapi.NAT{shared}
	require.Error(t, p.ApplyNATs(ctx, gateway, plan))
	require.Equal(t, after, read(t, nb))
}

type failingNATDatabase struct {
	*ovs.OVNNbClient
	calls int
}

func (db *failingNATDatabase) Transact(method string, ops []ovsdb.Operation) error {
	db.calls++
	if db.calls == 1 {
		// Abort the transaction after the server has processed the NAT changes.
		ops = append(ops, ovsdb.Operation{
			Op: ovsdb.OperationWait, Table: ovnnb.LogicalRouterTable, Timeout: new(0),
			Where:   []ovsdb.Condition{ovsdb.NewCondition("name", ovsdb.ConditionEqual, router)},
			Columns: []string{"name"}, Until: string(ovsdb.WaitConditionNotEqual), Rows: []ovsdb.Row{{"name": router}},
		})
	}
	return db.OVNNbClient.Transact(method, ops)
}

func TestNATMigrationRetriesAFailedTransaction(t *testing.T) {
	gateway := netapi.Owner{Kind: "InternetGateway", Namespace: "a", Name: "out", UID: "uid-3"}
	for _, tc := range []struct {
		owner       netapi.Owner
		old, wanted []netapi.NAT
	}{
		{gateway, []netapi.NAT{snat("10.0.0.0/8"), snat("10.1.0.0/24")}, []netapi.NAT{snat("10.1.0.0/24")}},
		{eip, []netapi.NAT{fip("10.0.0.5")}, []netapi.NAT{fip("10.0.0.7")}},
	} {
		t.Run(tc.owner.Kind, func(t *testing.T) {
			nb, f := newNB(t)
			for _, old := range tc.old {
				// ovn-nbctl writes the explicit default for both types. The
				// broad SNAT and the retained one must both be recognized.
				options := map[string]string{"stateless": "false"}
				require.NoError(t, nb.AddNat(router, old.Type, old.ExternalIP, old.LogicalIP, old.LogicalMAC, old.LogicalPort, "", options))
			}
			before := read(t, nb)
			db := &failingNATDatabase{OVNNbClient: nb}
			p := New(db, f.Deps.Config)
			plan := netapi.NATPlan{Legacy: tc.old, Wanted: tc.wanted}
			require.ErrorContains(t, p.ApplyNATs(ctx, tc.owner, plan), "write the rows")
			require.Equal(t, 1, db.calls)
			require.Equal(t, before, read(t, nb))
			require.NoError(t, p.ApplyNATs(ctx, tc.owner, plan))
			after := read(t, nb)
			require.Len(t, after.nats, 1)
			require.Equal(t, before.nats[len(before.nats)-1].UUID, after.nats[0].UUID)
			require.Equal(t, tc.wanted[0].LogicalIP, after.nats[0].LogicalIP)
			require.Equal(t, tc.owner.Value(netapi.WriterProgram), after.nats[0].ExternalIDs[netapi.OwnerKey])
			// A restart before the status update sees the old evidence again.
			p = New(db, f.Deps.Config)
			require.NoError(t, p.ApplyNATs(ctx, tc.owner, plan))
			require.Equal(t, 2, db.calls)
			require.Equal(t, after, read(t, nb))
		})
	}
}

func TestMigrateSNATRetriesWithoutReplacingAdoptedRules(t *testing.T) {
	p, nb, _ := newProgrammer(t)
	g := netapi.Owner{Kind: "InternetGateway", Namespace: "a", Name: "out", UID: "uid-3"}
	broad, exact := snat("10.0.0.0/8"), snat("10.1.0.0/24")
	legacy := []netapi.NAT{broad, exact}
	for _, old := range legacy {
		require.NoError(t, nb.AddNat(router, old.Type, old.ExternalIP, old.LogicalIP, "", "", "", nil))
	}
	before := read(t, nb)
	bad := exact
	bad.Router = "missing"
	require.Error(t, p.ApplyNATs(ctx, g, netapi.NATPlan{Wanted: []netapi.NAT{exact, bad}, Legacy: legacy}))
	require.Equal(t, before, read(t, nb))
	for range 2 {
		require.NoError(t, p.ApplyNATs(ctx, g, netapi.NATPlan{Wanted: []netapi.NAT{exact}, Legacy: legacy}))
		after := read(t, nb)
		require.Len(t, after.nats, 1)
		require.Equal(t, before.nats[1].UUID, after.nats[0].UUID)
		require.Equal(t, g.Value(netapi.WriterProgram), after.nats[0].ExternalIDs[netapi.OwnerKey])
	}
	require.NoError(t, p.Remove(ctx, g))
	require.Empty(t, read(t, nb).nats)
}

func TestNATPlanKeepsItsModeAcrossConfigReloads(t *testing.T) {
	p, nb, f := newProgrammer(t)
	old, next := fip("10.0.0.6"), fip("10.0.0.7")
	require.NoError(t, nb.AddNat(router, old.Type, old.ExternalIP, old.LogicalIP, "", "", "", nil))
	before := read(t, nb)
	plan := netapi.NATPlan{Legacy: []netapi.NAT{old}, Wanted: []netapi.NAT{next}, DryRun: true}
	require.NoError(t, p.ApplyNATs(ctx, eip, plan))
	require.Equal(t, before, read(t, nb))
	cfg := netapi.DefaultConfig()
	cfg.DryRun = true
	f.SetConfig(cfg)
	plan.DryRun = false
	require.Error(t, p.ApplyNATs(ctx, lbo, plan))
	require.Equal(t, before, read(t, nb))
	for range 2 {
		require.NoError(t, p.ApplyNATs(ctx, eip, plan))
		rows := read(t, nb).nats
		require.Len(t, rows, 1)
		require.Equal(t, before.nats[0].UUID, rows[0].UUID)
		require.Equal(t, next.LogicalIP, rows[0].LogicalIP)
		require.Equal(t, eip.Value(netapi.WriterProgram), rows[0].ExternalIDs[netapi.OwnerKey])
	}
}

func TestMigratingFloatingIPLeavesOtherOwnersAndWrongTuplesAlone(t *testing.T) {
	p, nb, _ := newProgrammer(t)
	old := fip("10.0.0.6")
	other := netapi.Owner{Kind: "ElasticIP", Namespace: "b", Name: "foreign", UID: "other"}
	require.NoError(t, p.Apply(ctx, other, []netapi.NAT{old}, nil))
	plan := netapi.NATPlan{Legacy: []netapi.NAT{old}}
	before := read(t, nb)
	require.NoError(t, p.ApplyNATs(ctx, eip, plan))
	require.Equal(t, before, read(t, nb))
	plan.Wanted = []netapi.NAT{fip("10.0.0.7")}
	require.Error(t, p.ApplyNATs(ctx, eip, plan))
	require.Equal(t, before, read(t, nb))
	require.NoError(t, p.Remove(ctx, other))
	require.NoError(t, nb.AddNat(router, old.Type, old.ExternalIP, "10.0.0.9", "", "", "", nil))
	before = read(t, nb)
	plan.Wanted = nil
	require.NoError(t, p.ApplyNATs(ctx, eip, plan))
	require.Equal(t, before, read(t, nb))
}

func TestApplyInDryRunWritesNothing(t *testing.T) {
	p, nb, f := newProgrammer(t)
	engineRows(t, nb)
	cfg := netapi.DefaultConfig()
	cfg.DryRun = true
	f.SetConfig(cfg)
	before := read(t, nb)

	more := checked()
	more.VIP = "203.0.113.6:80"
	require.NoError(t, p.Apply(ctx, eip, []netapi.NAT{fip("10.0.0.5"), snat("10.0.1.0/24")}, []netapi.LB{adoptedLB(), more}))
	require.NoError(t, p.Remove(ctx, eip))

	require.Equal(t, before, read(t, nb))
}

func TestApplyLeavesRowsOfServicesAlone(t *testing.T) {
	p, nb, _ := newProgrammer(t)
	const name = "vpc-a.net-tcp-load"
	require.NoError(t, nb.CreateLoadBalancer(name, "tcp"))
	require.NoError(t, nb.LoadBalancerClaimVip(name, "203.0.113.5:80", ovs.LoadBalancerVipClaim{Owner: "a/rlr-web", UID: "svc", Backends: []string{"10.0.0.5:8080"}}))
	require.NoError(t, nb.LogicalRouterUpdateLoadBalancers(router, "insert", name))
	service, err := nb.GetLoadBalancer(name, false)
	require.NoError(t, err)

	require.NoError(t, p.Apply(ctx, lbo, nil, []netapi.LB{adoptedLB()}))

	got, err := nb.GetLoadBalancer(name, false)
	require.NoError(t, err)
	require.Equal(t, service, got)
	require.Len(t, read(t, nb).lbs, 2)

	require.NoError(t, p.Remove(ctx, lbo))
	require.Len(t, read(t, nb).lbs, 1)
}

func TestApplyRefusesRowsOfAnotherOwner(t *testing.T) {
	p, nb, _ := newProgrammer(t)
	require.NoError(t, p.Apply(ctx, eip, []netapi.NAT{fip("10.0.0.5")}, nil))
	before := read(t, nb)

	other := netapi.Owner{Kind: "ElasticIP", Namespace: "b", Name: "web", UID: "uid-3"}
	for _, nat := range []netapi.NAT{fip("10.0.0.5"), fip("10.0.0.6")} {
		err := p.Apply(ctx, other, []netapi.NAT{nat}, nil)
		var refused *netapi.Refusal
		require.True(t, errors.As(err, &refused), "got %v", err)
		require.Equal(t, netv1.ReasonAddressInUse, refused.Reason)
	}
	require.Equal(t, before, read(t, nb))
}

func TestApplyKeepsTheRowsOfAnObjectWithANewUID(t *testing.T) {
	p, nb, _ := newProgrammer(t)
	require.NoError(t, p.Apply(ctx, eip, []netapi.NAT{fip("10.0.0.5")}, []netapi.LB{adoptedLB()}))
	before := read(t, nb)

	restored := eip
	restored.UID = "uid-9"
	require.NoError(t, p.Apply(ctx, restored, []netapi.NAT{fip("10.0.0.5")}, []netapi.LB{adoptedLB()}))

	after := read(t, nb)
	require.Equal(t, before.nats[0].UUID, after.nats[0].UUID)
	require.Equal(t, before.lbs[0].UUID, after.lbs[0].UUID)
	require.Equal(t, restored.Value(netapi.WriterProgram), after.nats[0].ExternalIDs[netapi.OwnerKey])
}

func TestRemoveDeletesOnlyTheRowsOfTheOwner(t *testing.T) {
	p, nb, _ := newProgrammer(t)
	engineRows(t, nb)
	other := netapi.Owner{Kind: "InternetGateway", Namespace: "a", Name: "out", UID: "uid-4"}
	require.NoError(t, p.Apply(ctx, other, []netapi.NAT{snat("10.0.1.0/24")}, nil))
	before := read(t, nb)
	own := checked()
	own.VIP = "203.0.113.6:80"
	require.NoError(t, p.Apply(ctx, eip, []netapi.NAT{snat("10.0.2.0/24")}, []netapi.LB{own}))

	require.NoError(t, p.Remove(ctx, eip))
	require.NoError(t, p.Remove(ctx, eip))

	after := read(t, nb)
	require.Equal(t, before.nats, after.nats)
	require.Equal(t, before.lbs, after.lbs)
	require.Len(t, routerLBs(t, nb), 1)
	require.Empty(t, switchLBs(t, nb))

	owners, err := Owners(nb)
	require.NoError(t, err)
	require.Equal(t, []netapi.Owner{other}, owners)
}

func TestApplyScopesEgressGatewayNATToItsExternalPort(t *testing.T) {
	p, nb, _ := newProgrammer(t, WithGatewayPort(func(_, _ string) (string, error) {
		return "", errors.New("no Vpc record for an EgressGateway router")
	}))
	owner := netapi.Owner{Kind: "EgressGateway", Name: "edge", UID: "uid-3"}
	const edge = "egw.edge"
	require.NoError(t, nb.CreateLogicalRouter(edge, owner.ExternalIDs(netapi.WriterRouterPorts)))
	want := snat("10.0.0.0/24")
	want.Router = edge
	// A transit port may be outside the pool that supplied the SNAT address.
	want.ExternalNetwork = "transit"
	require.Error(t, p.Apply(ctx, owner, []netapi.NAT{want}, nil))
	require.NoError(t, nb.CreateLogicalRouterPort(edge, edge+"-shared", "00:00:5e:00:53:01", []string{"100.66.0.2/16"}))
	require.NoError(t, nb.CreateLogicalRouterPort(edge, edge+"-transit", "00:00:5e:00:53:02", []string{"192.0.2.2/29"}))
	lrp, err := nb.GetLogicalRouterPort(edge+"-transit", false)
	require.NoError(t, err)
	require.NoError(t, p.Apply(ctx, owner, []netapi.NAT{want}, nil))
	nats, err := nb.ListNats(edge, "", "", nil)
	require.NoError(t, err)
	require.Len(t, nats, 1)
	require.Equal(t, &lrp.UUID, nats[0].GatewayPort)
}

func TestApplyScopesNATToTheGatewayPort(t *testing.T) {
	var asked []string
	var gatewayPort string
	p, nb, _ := newProgrammer(t, WithGatewayPort(func(r, external string) (string, error) {
		asked = append(asked, r+" "+external)
		return gatewayPort, nil
	}))
	require.NoError(t, nb.CreateLogicalRouterPort(router, router+"-public", "00:00:5e:00:53:02", []string{"203.0.113.2/29"}))
	lrp, err := nb.GetLogicalRouterPort(router+"-public", false)
	require.NoError(t, err)
	gatewayPort = lrp.UUID
	engineRows(t, nb)
	before := read(t, nb)

	require.NoError(t, p.Apply(ctx, eip, []netapi.NAT{snat("10.0.0.0/24")}, nil))

	require.Equal(t, []string{router + " public"}, asked)
	after := read(t, nb)
	require.Equal(t, before.nats[1].UUID, after.nats[1].UUID)
	require.Equal(t, gatewayPort, *after.nats[1].GatewayPort)
}

func TestHandoffMigratesNATOnExistingTransitPort(t *testing.T) {
	t.Setenv("FABRIC_HANDOFF_TRANSIT_SWITCH", "public-transit")
	var gateway string
	p, nb, _ := newProgrammer(t, WithGatewayPort(func(name, external string) (string, error) {
		require.Equal(t, router, name)
		require.Equal(t, "public-transit", external)
		return gateway, nil
	}))
	require.NoError(t, nb.CreateLogicalRouterPort(router, router+"-public-transit", "00:00:5e:00:53:02", []string{"100.65.1.11/16"}))
	port, err := nb.GetLogicalRouterPort(router+"-public-transit", false)
	require.NoError(t, err)
	want := fip("10.0.0.5")
	require.NoError(t, nb.AddNat(router, want.Type, want.ExternalIP, want.LogicalIP, want.LogicalMAC, want.LogicalPort, "", map[string]string{"stateless": "true", "other": "keep"}))
	// Only the owner may repair a stateless rule. The migration must
	// continue to reject unowned rows with unknown options.
	existing, err := nb.GetNat(router, want.Type, want.ExternalIP, want.LogicalIP, false)
	require.NoError(t, err)
	existing.ExternalIDs = eip.ExternalIDs(netapi.WriterProgram)
	require.NoError(t, nb.UpdateNat(existing, &existing.ExternalIDs))
	before := read(t, nb)
	want.LogicalPort, want.LogicalMAC, want.ExternalNetwork = "", "", "public-transit"
	require.Error(t, p.Apply(ctx, eip, []netapi.NAT{want}, nil))
	require.Equal(t, before, read(t, nb))
	require.NoError(t, nb.CreateLogicalRouterPort(router, router+"-services", "00:00:5e:00:53:03", []string{"100.66.1.11/16"}))
	other, err := nb.GetLogicalRouterPort(router+"-services", false)
	require.NoError(t, err)
	gateway = other.UUID
	require.Error(t, p.Apply(ctx, eip, []netapi.NAT{want}, nil), "an attached service port is not a public gateway")
	gateway = port.UUID
	require.NoError(t, p.Apply(ctx, eip, []netapi.NAT{want}, nil))
	got := read(t, nb)
	require.Len(t, got.nats, 1)
	require.Equal(t, before.nats[0].UUID, got.nats[0].UUID)
	require.Equal(t, &gateway, got.nats[0].GatewayPort)
	require.Nil(t, got.nats[0].LogicalPort)
	require.Nil(t, got.nats[0].ExternalMAC)
	require.Equal(t, map[string]string{"other": "keep"}, got.nats[0].Options)
}

type monitors []ovnsb.ServiceMonitor

func (m monitors) ListServiceMonitors() ([]ovnsb.ServiceMonitor, error) { return m, nil }

func TestHealthCountsTheBackends(t *testing.T) {
	online, offline := ovnsb.ServiceMonitorStatusOnline, ovnsb.ServiceMonitorStatusOffline
	tcp := ovnsb.ServiceMonitorProtocolTCP
	p, _, _ := newProgrammer(t, WithMonitors(monitors{
		{IP: "10.0.0.5", Port: 8080, Protocol: &tcp, LogicalPort: "one.a", SrcIP: "10.0.0.200", Status: &online},
		{IP: "10.0.0.6", Port: 8080, Protocol: &tcp, LogicalPort: "two.a", SrcIP: "10.0.0.200", Status: &offline},
	}))
	unchecked := balancer(netapi.Backend{Address: "10.0.0.7", Port: 8080})
	unchecked.VIP = "203.0.113.6:80"
	require.NoError(t, p.Apply(ctx, lbo, nil, []netapi.LB{checked(), unchecked}))

	got, err := p.Health(ctx, lbo)

	require.NoError(t, err)
	require.Equal(t, map[string]netapi.HealthCount{
		"203.0.113.5:80/TCP": {Healthy: 1, Total: 2},
		"203.0.113.6:80/TCP": {Healthy: 1, Total: 1},
	}, got)
}
