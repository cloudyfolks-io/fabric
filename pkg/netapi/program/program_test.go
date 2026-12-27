package program

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/netapitest"
	"github.com/cloudyfolks-io/fabric/pkg/ovs"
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
	row := ovnnb.NAT{Type: ovnnb.NATTypeSNAT, ExternalIP: legacy[0].ExternalIP, LogicalIP: legacy[0].LogicalIP}
	require.True(t, legacyNAT(router, row, legacy))
	require.False(t, legacyNAT("another", row, legacy))
	require.False(t, legacyNAT(router, row, nil))
	for _, change := range []func(*ovnnb.NAT){
		func(r *ovnnb.NAT) { r.Type = ovnnb.NATTypeDNATAndSNAT },
		func(r *ovnnb.NAT) { r.ExternalIP = "203.0.113.5" },
		func(r *ovnnb.NAT) { r.LogicalIP = "10.1.0.0/16" },
		func(r *ovnnb.NAT) { r.ExternalIDs = eip.ExternalIDs(netapi.WriterProgram) },
		func(r *ovnnb.NAT) { r.ExternalIDs = map[string]string{netapi.OwnerKey: "unknown"} },
	} {
		other := row
		change(&other)
		require.False(t, legacyNAT(router, other, legacy), "%+v", other)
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
