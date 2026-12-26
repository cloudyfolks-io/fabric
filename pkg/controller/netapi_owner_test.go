package controller

import (
	"context"
	"slices"
	"testing"

	"github.com/ovn-kubernetes/libovsdb/model"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/netapitest"
	"github.com/cloudyfolks-io/fabric/pkg/ovs"
	ovsclient "github.com/cloudyfolks-io/fabric/pkg/ovsdb/client"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

// Each table gets two rows that no record knows, one of them with an owner. Every
// cleanup must remove the other one and keep the owned one.
var testOwner = netapi.Owner{Kind: "ElasticIP", Namespace: "ns", Name: "ip", UID: "uid"}

func ids(owned bool, extra ...string) map[string]string {
	out := map[string]string{"vendor": util.VendorTag}
	for i := 0; i+1 < len(extra); i += 2 {
		out[extra[i]] = extra[i+1]
	}
	if owned {
		out[netapi.OwnerKey] = testOwner.Value(netapi.WriterProgram)
	}
	return out
}

func transact(t *testing.T, nb *ovs.OVNNbClient, rows ...model.Model) {
	t.Helper()
	var ops []ovsdb.Operation
	for _, row := range rows {
		op, err := nb.Create(row)
		require.NoError(t, err)
		ops = append(ops, op...)
	}
	require.NoError(t, nb.Transact("test", ops))
}

func rowNames[T any](t *testing.T, nb *ovs.OVNNbClient, name func(T) string) []string {
	t.Helper()
	var rows []T
	require.NoError(t, nb.List(context.Background(), &rows))
	out := make([]string, 0, len(rows))
	for _, row := range rows {
		out = append(out, name(row))
	}
	slices.Sort(out)
	return out
}

func gcController(t *testing.T) (*Controller, *ovs.OVNNbClient) {
	t.Helper()
	fake, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Vpcs: []*fabricv1.Vpc{{ObjectMeta: metav1.ObjectMeta{Name: util.DefaultVpc}}},
	})
	require.NoError(t, err)
	c := fake.fakeController
	nb := netapitest.NewNB(t)
	c.OVNNbClient = nb
	c.config.ClusterRouter = util.DefaultVpc
	return c, nb
}

func TestGCKeepsOwnedRows(t *testing.T) {
	c, nb := gcController(t)
	peer := "somewhere"

	var rows []model.Model
	router := &ovnnb.LogicalRouter{UUID: ovsclient.NamedUUID(), Name: util.DefaultVpc}
	sw := &ovnnb.LogicalSwitch{UUID: ovsclient.NamedUUID(), Name: "node-switch", ExternalIDs: ids(true)}
	for _, owned := range []bool{true, false} {
		name := map[bool]string{true: "owned", false: "stray"}[owned]
		address := map[bool]string{true: "10.9.0.10", false: "10.9.0.11"}[owned]

		lrp := &ovnnb.LogicalRouterPort{UUID: ovsclient.NamedUUID(), Name: name, Peer: &peer, MAC: "00:00:00:00:00:01", Networks: []string{"10.0.0.1/24"}, ExternalIDs: ids(owned)}
		policy := &ovnnb.LogicalRouterPolicy{UUID: ovsclient.NamedUUID(), Priority: util.NorthGatewayRoutePolicyPriority, Match: "ip4.src == " + address, Action: ovnnb.LogicalRouterPolicyActionAllow, ExternalIDs: ids(owned)}
		nodePolicy := &ovnnb.LogicalRouterPolicy{UUID: ovsclient.NamedUUID(), Priority: util.NodeRouterPolicyPriority, Match: name, Action: ovnnb.LogicalRouterPolicyActionAllow, ExternalIDs: ids(owned, "node", "gone")}
		router.Ports = append(router.Ports, lrp.UUID)
		router.Policies = append(router.Policies, policy.UUID, nodePolicy.UUID)

		lsp := &ovnnb.LogicalSwitchPort{UUID: ovsclient.NamedUUID(), Name: name, ExternalIDs: ids(owned)}
		sw.Ports = append(sw.Ports, lsp.UUID)

		rows = append(rows, lrp, policy, nodePolicy, lsp,
			&ovnnb.LogicalSwitch{Name: name, ExternalIDs: ids(owned)},
			&ovnnb.LogicalRouter{Name: name, ExternalIDs: ids(owned)},
			&ovnnb.LoadBalancer{Name: "vpc-" + name + "-tcp-load", ExternalIDs: ids(owned)},
			&ovnnb.AddressSet{Name: "as_" + name, ExternalIDs: ids(owned, sgKey, "gone")},
			&ovnnb.PortGroup{Name: "sg_" + name, ExternalIDs: ids(owned, sgKey, "gone")},
			&ovnnb.PortGroup{Name: "np_" + name, ExternalIDs: ids(owned, networkPolicyKey, "ns/"+name)},
			&ovnnb.DNS{ExternalIDs: ids(owned, "dns-zone", name)},
		)
	}
	transact(t, nb, append(rows, router, sw)...)

	require.NoError(t, c.gcLogicalRouterPort())
	require.NoError(t, c.gcRoutePolicy())
	require.NoError(t, c.gcNode())
	require.NoError(t, c.gcNetworkPolicy())
	require.NoError(t, c.gcSecurityGroup())
	require.NoError(t, c.gcAddressSet())
	require.NoError(t, c.gcLoadBalancer())
	// A port goes on the second run that finds it without a workload.
	lastNoPodLSP.Clear()
	require.NoError(t, c.markAndCleanLSP())
	require.NoError(t, c.markAndCleanLSP())
	require.NoError(t, c.gcLogicalSwitch())
	require.NoError(t, c.gcCustomLogicalRouter())

	require.Equal(t, []string{"owned"}, rowNames(t, nb, func(r ovnnb.LogicalRouterPort) string { return r.Name }))
	require.Equal(t, []string{"ip4.src == 10.9.0.10", "owned"}, rowNames(t, nb, func(r ovnnb.LogicalRouterPolicy) string { return r.Match }))
	require.Equal(t, []string{"owned"}, rowNames(t, nb, func(r ovnnb.LogicalSwitchPort) string { return r.Name }))
	require.Equal(t, []string{"node-switch", "owned"}, rowNames(t, nb, func(r ovnnb.LogicalSwitch) string { return r.Name }))
	require.Equal(t, []string{util.DefaultVpc, "owned"}, rowNames(t, nb, func(r ovnnb.LogicalRouter) string { return r.Name }))
	require.Equal(t, []string{"vpc-owned-tcp-load"}, rowNames(t, nb, func(r ovnnb.LoadBalancer) string { return r.Name }))
	require.Equal(t, []string{"as_owned"}, rowNames(t, nb, func(r ovnnb.AddressSet) string { return r.Name }))
	require.Equal(t, []string{"np_owned", "sg_owned"}, rowNames(t, nb, func(r ovnnb.PortGroup) string { return r.Name }))

	zones, err := nb.ListDNSZoneNames()
	require.NoError(t, err)
	require.Equal(t, []string{"stray"}, zones)
}

func TestGCKeepsOwnedLoadBalancersWithLB(t *testing.T) {
	c, nb := gcController(t)
	c.config.EnableLb = true
	transact(t, nb,
		&ovnnb.LoadBalancer{Name: "vpc-owned-tcp-load", ExternalIDs: ids(true)},
		&ovnnb.LoadBalancer{Name: "vpc-stray-tcp-load", ExternalIDs: ids(false)},
	)
	require.NoError(t, c.gcLoadBalancer())
	require.Equal(t, []string{"vpc-owned-tcp-load"}, rowNames(t, nb, func(r ovnnb.LoadBalancer) string { return r.Name }))
}

func TestACLCleanupKeepsOwnedRows(t *testing.T) {
	_, nb := gcController(t)
	sw := &ovnnb.LogicalSwitch{Name: "s"}
	acl := func(match string, priority, tier int, externalIDs map[string]string) *ovnnb.ACL {
		a := &ovnnb.ACL{
			UUID: ovsclient.NamedUUID(), Action: ovnnb.ACLActionAllowRelated, Direction: ovnnb.ACLDirectionToLport,
			Match: match, Priority: priority, Tier: tier, ExternalIDs: externalIDs,
		}
		sw.ACLs = append(sw.ACLs, a.UUID)
		return a
	}
	rows := []model.Model{
		acl("owned", 2000, 0, ids(true, "parent", "s")),
		acl("plain", 2000, 0, ids(false, "parent", "s")),
		acl("owned-orphan", 2000, 2, ids(true)),
		acl("plain-orphan", 2000, 2, ids(false)),
	}
	transact(t, nb, append(rows, sw)...)
	tiers := func() []string {
		return rowNames(t, nb, func(a ovnnb.ACL) string {
			if a.Tier == 0 {
				return a.Match
			}
			return a.Match + " migrated"
		})
	}

	require.NoError(t, nb.MigrateACLTier())
	require.Equal(t, []string{"owned", "owned-orphan migrated", "plain migrated", "plain-orphan migrated"}, tiers())
	require.NoError(t, nb.CleanNoParentKeyAcls())
	require.Equal(t, []string{"owned", "owned-orphan migrated", "plain migrated"}, tiers())
	require.NoError(t, nb.DeleteAcls("s", ovs.LogicalSwitchKey, "", nil))
	require.Equal(t, []string{"owned", "owned-orphan migrated"}, tiers())
	require.NoError(t, nb.DeleteAcls("s", ovs.LogicalSwitchKey, "", testOwner.ExternalIDs(netapi.WriterProgram)))
	require.Equal(t, []string{"owned-orphan migrated"}, tiers())
}

func TestVpcDiffsKeepOwnedRows(t *testing.T) {
	policies, _ := diffPolicyRouteWithLogical([]*ovnnb.LogicalRouterPolicy{
		{Match: "owned", ExternalIDs: ids(true)},
		{Match: "stray", ExternalIDs: ids(false)},
	}, nil)
	require.Len(t, policies, 1)
	require.Equal(t, "stray", policies[0].Match)

	routes, _ := diffStaticRoute([]*ovnnb.LogicalRouterStaticRoute{
		{IPPrefix: "10.0.0.0/24", ExternalIDs: ids(true)},
		{IPPrefix: "10.0.1.0/24", ExternalIDs: ids(false)},
	}, nil)
	require.Len(t, routes, 1)
	require.Equal(t, "10.0.1.0/24", routes[0].CIDR)
}
