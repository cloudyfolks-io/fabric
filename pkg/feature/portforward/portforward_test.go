package portforward

import (
	"net/netip"
	"slices"
	"testing"

	"github.com/ovn-kubernetes/libovsdb/ovsdb"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/netapitest"
	"github.com/cloudyfolks-io/fabric/pkg/ovs"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

var (
	owner    = netapi.Owner{Kind: "ElasticIP", Namespace: "ns", Name: "web", UID: "uid-1"}
	other    = netapi.Owner{Kind: "ElasticIP", Namespace: "ns", Name: "db", UID: "uid-2"}
	outside4 = netip.MustParseAddr("203.0.113.10")
	outside6 = netip.MustParseAddr("2001:db8::10")
	pod4     = netip.MustParseAddr("10.0.0.5")
	pod6     = netip.MustParseAddr("fd00::5")
)

// counted records the writes.
type counted struct {
	*ovs.OVNNbClient
	writes int
}

func (c *counted) Transact(method string, ops []ovsdb.Operation) error {
	if len(ops) != 0 {
		c.writes++
	}
	return c.OVNNbClient.Transact(method, ops)
}

func newNB(t *testing.T, routers ...string) *counted {
	t.Helper()
	nb := netapitest.NewNB(t)
	for _, r := range routers {
		require.NoError(t, nb.CreateLogicalRouter(r))
	}
	return &counted{OVNNbClient: nb}
}

func tcp(port, target int32, backend netip.Addr) Rule {
	return Rule{Protocol: netv1.ProtocolTCP, Port: port, TargetPort: target, Backend: backend}
}

func udp(port, target int32, backend netip.Addr) Rule {
	return Rule{Protocol: netv1.ProtocolUDP, Port: port, TargetPort: target, Backend: backend}
}

// rows returns the load balancers of a router by name.
func rows(t *testing.T, nb *counted, router string) map[string]ovnnb.LoadBalancer {
	t.Helper()
	lr, err := nb.GetLogicalRouter(router, false)
	require.NoError(t, err)
	all, err := nb.ListLoadBalancers(nil)
	require.NoError(t, err)
	out := map[string]ovnnb.LoadBalancer{}
	for _, lb := range all {
		for _, uuid := range lr.LoadBalancer {
			if lb.UUID == uuid {
				out[lb.Name] = lb
			}
		}
	}
	return out
}

func count(t *testing.T, nb *counted) int {
	t.Helper()
	all, err := nb.ListLoadBalancers(nil)
	require.NoError(t, err)
	return len(all)
}

// dnat creates what an OvnDnatRule leaves behind.
func dnat(t *testing.T, nb *counted, name, router, protocol string, vips map[string]string) string {
	t.Helper()
	require.NoError(t, nb.CreateLoadBalancer(name, protocol))
	if protocol == "udp" {
		require.NoError(t, nb.SetLoadBalancerCtFlush(name, true))
	}
	for vip, backend := range vips {
		require.NoError(t, nb.LoadBalancerAddVip(name, vip, backend))
	}
	require.NoError(t, nb.LogicalRouterUpdateLoadBalancers(router, ovsdb.MutateOperationInsert, name))
	lb, err := nb.GetLoadBalancer(name, false)
	require.NoError(t, err)
	return lb.UUID
}

func TestSync(t *testing.T) {
	nb := newNB(t, "r1")
	rules := []Rule{tcp(80, 8080, pod4), tcp(443, 0, pod4), udp(53, 5353, pod4)}
	require.NoError(t, Sync(nb, owner, "r1", outside4, rules, nil))
	require.Equal(t, 1, nb.writes)

	got := rows(t, nb, "r1")
	require.Len(t, got, 2)
	web := got["portforward/ns/web/tcp"]
	assert.Equal(t, map[string]string{"203.0.113.10:80": "10.0.0.5:8080", "203.0.113.10:443": "10.0.0.5:443"}, web.Vips)
	assert.Equal(t, "tcp", *web.Protocol)
	assert.Equal(t, "true", web.Options["ct_flush"])
	assert.Equal(t, owner.Value(netapi.WriterPortForward), web.ExternalIDs[netapi.OwnerKey])
	assert.Equal(t, util.VendorTag, web.ExternalIDs["vendor"])
	assert.Empty(t, web.HealthCheck)
	dns := got["portforward/ns/web/udp"]
	assert.Equal(t, map[string]string{"203.0.113.10:53": "10.0.0.5:5353"}, dns.Vips)
	assert.Equal(t, "udp", *dns.Protocol)
	assert.Equal(t, "true", dns.Options["ct_flush"])

	require.NoError(t, Sync(nb, owner, "r1", outside4, rules, nil))
	assert.Equal(t, 1, nb.writes, "a second run writes nothing")

	require.NoError(t, Sync(nb, owner, "r1", outside4, []Rule{tcp(80, 9090, pod4)}, nil))
	got = rows(t, nb, "r1")
	require.Len(t, got, 1)
	assert.Equal(t, map[string]string{"203.0.113.10:80": "10.0.0.5:9090"}, got["portforward/ns/web/tcp"].Vips)
	assert.Equal(t, web.UUID, got["portforward/ns/web/tcp"].UUID)
	assert.Equal(t, 1, count(t, nb))

	require.NoError(t, Sync(nb, owner, "r1", outside4, nil, nil))
	assert.Empty(t, rows(t, nb, "r1"))
	assert.Zero(t, count(t, nb))
}

func TestSyncKeepsTheOtherFamily(t *testing.T) {
	nb := newNB(t, "r1")
	require.NoError(t, Sync(nb, owner, "r1", outside4, []Rule{tcp(80, 80, pod4)}, nil))
	require.NoError(t, Sync(nb, owner, "r1", outside6, []Rule{tcp(80, 80, pod6)}, nil))
	got := rows(t, nb, "r1")
	require.Len(t, got, 1)
	assert.Equal(t, map[string]string{
		"203.0.113.10:80":   "10.0.0.5:80",
		"[2001:db8::10]:80": "[fd00::5]:80",
	}, got["portforward/ns/web/tcp"].Vips)

	require.NoError(t, Sync(nb, owner, "r1", outside4, nil, nil))
	assert.Equal(t, map[string]string{"[2001:db8::10]:80": "[fd00::5]:80"}, rows(t, nb, "r1")["portforward/ns/web/tcp"].Vips)
}

func TestSyncMovesToTheRouter(t *testing.T) {
	nb := newNB(t, "r1", "r2")
	rules := []Rule{tcp(80, 80, pod4)}
	require.NoError(t, Sync(nb, owner, "r1", outside4, rules, nil))
	require.NoError(t, Sync(nb, owner, "r2", outside4, rules, nil))
	assert.Empty(t, rows(t, nb, "r1"))
	assert.Len(t, rows(t, nb, "r2"), 1)
}

// onSwitches returns the switches that hold the load balancer.
func onSwitches(t *testing.T, nb *counted, uuid string) []string {
	t.Helper()
	switches, err := nb.ListLogicalSwitch(false, nil)
	require.NoError(t, err)
	out := []string{}
	for _, ls := range switches {
		if slices.Contains(ls.LoadBalancer, uuid) {
			out = append(out, ls.Name)
		}
	}
	return out
}

func subnet(t *testing.T, nb *counted, router, name, cidr string, chassis ...string) {
	t.Helper()
	require.NoError(t, nb.CreateBareLogicalSwitch(name))
	require.NoError(t, nb.CreateLogicalPatchPort(name, router, name+"-"+router, router+"-"+name, cidr, "", chassis...))
}

func TestSyncCoversTheInternalSwitches(t *testing.T) {
	nb := newNB(t, "r1", "r2")
	subnet(t, nb, "r1", "s1", "10.0.0.1/24")
	subnet(t, nb, "r1", "external", "203.0.113.1/24", "chassis-1")
	subnet(t, nb, "r1", "underlay", "10.0.9.1/24")
	require.NoError(t, nb.CreateLocalnetLogicalSwitchPort("underlay", "localnet-underlay", "provider", "10.0.9.0/24", 0))
	subnet(t, nb, "r2", "of-r2", "10.0.0.1/24")
	require.NoError(t, nb.CreateBareLogicalSwitch("lonely"))
	rules := []Rule{tcp(80, 80, pod4)}

	require.NoError(t, Sync(nb, owner, "r1", outside4, rules, nil))
	uuid := rows(t, nb, "r1")["portforward/ns/web/tcp"].UUID
	assert.Equal(t, []string{"s1"}, onSwitches(t, nb, uuid))

	// A new Subnet gets the forwards with the next run.
	subnet(t, nb, "r1", "s2", "10.0.1.1/24")
	require.NoError(t, Sync(nb, owner, "r1", outside4, rules, nil))
	assert.ElementsMatch(t, []string{"s1", "s2"}, onSwitches(t, nb, uuid))
	writes := nb.writes
	require.NoError(t, Sync(nb, owner, "r1", outside4, rules, nil))
	assert.Equal(t, writes, nb.writes)

	require.NoError(t, Sync(nb, owner, "r2", outside4, rules, nil))
	assert.Equal(t, []string{"of-r2"}, onSwitches(t, nb, uuid))

	require.NoError(t, Delete(nb, owner))
	assert.Empty(t, onSwitches(t, nb, uuid))
}

func TestSyncLeavesASharedSwitch(t *testing.T) {
	nb := newNB(t, "r1", "r2")
	subnet(t, nb, "r1", "s1", "10.0.0.1/24")
	subnet(t, nb, "r2", "of-r2", "10.0.0.1/24")
	subnet(t, nb, "r1", "transit", "100.112.255.1/16")
	rules := []Rule{tcp(80, 80, pod4)}
	require.NoError(t, Sync(nb, owner, "r1", outside4, rules, nil))
	uuid := rows(t, nb, "r1")["portforward/ns/web/tcp"].UUID
	assert.ElementsMatch(t, []string{"s1", "transit"}, onSwitches(t, nb, uuid))

	// A second router on the switch takes it off with the next run.
	require.NoError(t, nb.CreateLogicalPatchPort("transit", "r2", "transit-r2", "r2-transit", "100.112.255.2/16", ""))
	require.NoError(t, Sync(nb, owner, "r1", outside4, rules, nil))
	assert.Equal(t, []string{"s1"}, onSwitches(t, nb, uuid))

	require.NoError(t, Sync(nb, other, "r2", outside4, rules, nil))
	assert.Equal(t, []string{"of-r2"}, onSwitches(t, nb, rows(t, nb, "r2")["portforward/ns/db/tcp"].UUID))
}

func TestSyncRefusesAPortOfAnotherOwner(t *testing.T) {
	nb := newNB(t, "r1")
	require.NoError(t, Sync(nb, other, "r1", outside4, []Rule{tcp(80, 80, pod4)}, nil))
	dnat(t, nb, "hand-made", "r1", "udp", map[string]string{"203.0.113.10:53": "10.0.0.9:53"})
	writes := nb.writes

	for _, rule := range []Rule{tcp(80, 80, pod4), udp(53, 53, pod4)} {
		err := Sync(nb, owner, "r1", outside4, []Rule{tcp(22, 22, pod4), rule}, nil)
		var refusal *netapi.Refusal
		require.ErrorAs(t, err, &refusal)
		assert.Equal(t, netv1.ReasonAddressInUse, refusal.Reason)
	}
	assert.Equal(t, writes, nb.writes, "nothing is written")

	// The same number of another protocol, and the same port of another address, are free.
	require.NoError(t, Sync(nb, owner, "r1", outside4, []Rule{udp(80, 80, pod4)}, nil))
	require.NoError(t, Sync(nb, owner, "r1", outside6, []Rule{tcp(80, 80, pod6)}, nil))
}

func TestSyncTakesOverOldRowsInOneTransaction(t *testing.T) {
	nb := newNB(t, "r1")
	http := dnat(t, nb, "http", "r1", "tcp", map[string]string{
		"203.0.113.10:80":   "10.0.0.5:8080",
		"[2001:db8::10]:80": "[fd00::5]:8080",
	})
	dnat(t, nb, "https", "r1", "tcp", map[string]string{"203.0.113.10:443": "10.0.0.5:443"})
	dns := dnat(t, nb, "dns", "r1", "udp", map[string]string{"203.0.113.10:53": "10.0.0.5:53"})
	writes := nb.writes
	replaces := []string{"http", "https", "dns", "gone"}
	rules := []Rule{tcp(80, 8080, pod4), tcp(443, 443, pod4), udp(53, 53, pod4)}

	require.NoError(t, Sync(nb, owner, "r1", outside4, rules, replaces))
	assert.Equal(t, writes+1, nb.writes)
	got := rows(t, nb, "r1")
	require.Len(t, got, 2)
	assert.Equal(t, 2, count(t, nb))
	web := got["portforward/ns/web/tcp"]
	assert.Equal(t, http, web.UUID, "the old row stays, so no connection is cut")
	assert.Equal(t, map[string]string{
		"203.0.113.10:80":   "10.0.0.5:8080",
		"203.0.113.10:443":  "10.0.0.5:443",
		"[2001:db8::10]:80": "[fd00::5]:8080",
	}, web.Vips, "the other family waits for its own call")
	assert.Equal(t, dns, got["portforward/ns/web/udp"].UUID)
	assert.Equal(t, owner.Value(netapi.WriterPortForward), web.ExternalIDs[netapi.OwnerKey])

	require.NoError(t, Sync(nb, owner, "r1", outside6, []Rule{tcp(80, 8080, pod6)}, replaces))
	require.NoError(t, Sync(nb, owner, "r1", outside4, rules, replaces))
	assert.Equal(t, writes+1, nb.writes)
}

func TestSyncDoesNotTakeARowOfAnotherOwner(t *testing.T) {
	nb := newNB(t, "r1")
	require.NoError(t, Sync(nb, other, "r1", outside4, []Rule{tcp(80, 80, pod4)}, nil))
	err := Sync(nb, owner, "r1", outside4, []Rule{tcp(81, 81, pod4)}, []string{"portforward/ns/db/tcp"})
	require.Error(t, err)
	assert.Equal(t, 1, nb.writes)
}

func TestSyncAdoptsTheRowsOfARecreatedObject(t *testing.T) {
	nb := newNB(t, "r1")
	rules := []Rule{tcp(80, 80, pod4)}
	require.NoError(t, Sync(nb, owner, "r1", outside4, rules, nil))
	again := owner
	again.UID = "uid-3"
	require.NoError(t, Sync(nb, again, "r1", outside4, rules, nil))
	got := rows(t, nb, "r1")
	require.Len(t, got, 1)
	assert.Equal(t, again.Value(netapi.WriterPortForward), got["portforward/ns/web/tcp"].ExternalIDs[netapi.OwnerKey])
}

func TestSyncRefusesBadInput(t *testing.T) {
	nb := newNB(t, "r1")
	require.Error(t, Sync(nb, owner, "r1", outside4, []Rule{tcp(80, 80, pod6)}, nil), "family")
	require.Error(t, Sync(nb, owner, "missing", outside4, []Rule{tcp(80, 80, pod4)}, nil), "router")
	assert.Zero(t, nb.writes)
}

func TestDelete(t *testing.T) {
	nb := newNB(t, "r1")
	require.NoError(t, Sync(nb, owner, "r1", outside4, []Rule{tcp(80, 80, pod4), udp(53, 53, pod4)}, nil))
	require.NoError(t, Sync(nb, other, "r1", outside4, []Rule{tcp(81, 81, pod4)}, nil))
	dnat(t, nb, "hand-made", "r1", "tcp", map[string]string{"203.0.113.11:80": "10.0.0.9:80"})

	require.NoError(t, Delete(nb, owner))
	got := rows(t, nb, "r1")
	assert.Len(t, got, 2)
	assert.Contains(t, got, "portforward/ns/db/tcp")
	assert.Contains(t, got, "hand-made")
	assert.Equal(t, 2, count(t, nb))

	writes := nb.writes
	require.NoError(t, Delete(nb, owner))
	assert.Equal(t, writes, nb.writes)
}

// The one Network on a transit switch puts no load balancer on it.
func TestSyncLeavesATransitSwitch(t *testing.T) {
	nb := newNB(t, "r1")
	subnet(t, nb, "r1", "s1", "10.0.0.1/24")
	subnet(t, nb, "r1", "transit", "100.112.255.1/16")
	require.NoError(t, nb.LogicalSwitchUpdateOtherConfig("transit", ovsdb.MutateOperationInsert, map[string]string{util.TransitSwitchKey: "true"}))

	require.NoError(t, Sync(nb, owner, "r1", outside4, []Rule{tcp(80, 80, pod4)}, nil))
	assert.Equal(t, []string{"s1"}, onSwitches(t, nb, rows(t, nb, "r1")["portforward/ns/web/tcp"].UUID))
}

func TestHandoffPortForwardPlacement(t *testing.T) {
	nb := newNB(t, "r1")
	subnet(t, nb, "r1", "s1", "10.0.0.1/24")
	rules := []Rule{tcp(443, 8443, pod4)}
	require.NoError(t, Sync(nb, owner, "r1", outside4, rules, nil))
	row := rows(t, nb, "r1")["portforward/ns/web/tcp"]
	require.Equal(t, []string{"s1"}, onSwitches(t, nb, row.UUID))
	require.NoError(t, SyncRouted(nb, owner, "r1", outside4, rules, nil))
	require.Equal(t, row.UUID, rows(t, nb, "r1")["portforward/ns/web/tcp"].UUID)
	require.Empty(t, onSwitches(t, nb, row.UUID))
	require.NoError(t, SyncRouted(nb, owner, "r1", outside4, rules, nil))
	require.Equal(t, 2, nb.writes)
	require.NoError(t, Sync(nb, owner, "r1", outside4, rules, nil))
	require.Equal(t, []string{"s1"}, onSwitches(t, nb, row.UUID))
}
