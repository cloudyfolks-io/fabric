package controller

import (
	"context"
	"errors"
	"testing"

	"github.com/ovn-kubernetes/libovsdb/ovsdb"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/utils/keymutex"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/netapitest"
	"github.com/cloudyfolks-io/fabric/pkg/ovs"
	ovsclient "github.com/cloudyfolks-io/fabric/pkg/ovsdb/client"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

const (
	transitAB = `inport == "hub-a" && outport == "hub-b" && ip4`
	transitBA = `inport == "hub-b" && outport == "hub-a" && ip4`
	transitAC = `inport == "hub-a" && outport == "hub-c" && ip4`
	transitCA = `inport == "hub-c" && outport == "hub-a" && ip4`
)

type vpcTransitNB struct {
	*ovs.OVNNbClient
	writes, abortWrite int
	failAdd, failDel   bool
	skipAdd, skipDel   bool
	skipPortDel        bool
	beforePeer         func()
	beforeTransact     func()
	loseReply          bool
	staleRouter        *ovnnb.LogicalRouter
	stalePolicies      []*ovnnb.LogicalRouterPolicy
}

func (nb *vpcTransitNB) Transact(method string, ops []ovsdb.Operation) error {
	if f := nb.beforeTransact; f != nil {
		nb.beforeTransact = nil
		f()
	}
	if method != "vpc-transit-drops" {
		return nb.OVNNbClient.Transact(method, ops)
	}
	nb.writes++
	if nb.writes == nb.abortWrite {
		// Fail the last operation after OVN has processed the mutations.
		ops = append(ops, ovsdb.Operation{
			Op: ovsdb.OperationWait, Table: ovnnb.LogicalRouterTable, Timeout: new(0),
			Where:   []ovsdb.Condition{ovsdb.NewCondition("name", ovsdb.ConditionEqual, "hub")},
			Columns: []string{"name"}, Until: string(ovsdb.WaitConditionNotEqual), Rows: []ovsdb.Row{{"name": "hub"}},
		})
	}
	if !nb.loseReply {
		return nb.OVNNbClient.Transact(method, ops)
	}
	// Freeze the monitor at the last state before OVN commits. The next
	// reconciliation plans against it, then sends its operations to live OVN.
	router, err := nb.OVNNbClient.GetLogicalRouter("hub", false)
	if err != nil {
		return err
	}
	policies, err := nb.OVNNbClient.ListLogicalRouterPolicies("hub", -1, nil, true)
	if err != nil {
		return err
	}
	if err := nb.OVNNbClient.Transact(method, ops); err != nil {
		return err
	}
	nb.loseReply = false
	nb.staleRouter, nb.stalePolicies = router, policies
	return errors.New("committed, reply lost")
}

func (nb *vpcTransitNB) GetLogicalRouter(name string, ignoreNotFound bool) (*ovnnb.LogicalRouter, error) {
	if nb.staleRouter != nil && name == nb.staleRouter.Name {
		return nb.staleRouter, nil
	}
	lr, err := nb.OVNNbClient.GetLogicalRouter(name, ignoreNotFound)
	if err != nil || lr == nil || (len(lr.Policies) < 2 && len(lr.Ports) < 2 && len(lr.StaticRoutes) < 2) {
		return lr, err
	}
	// The in-memory server compares UUID sets as ordered slices in wait.
	// The monitor applies deltas in a different order. Reproduce OVN's set
	// semantics only for equivalent sets, never changing membership or
	// refreshing the frozen monitor used in the lost-reply test.
	ctx, cancel := context.WithTimeout(context.Background(), nb.Timeout)
	defer cancel()
	results, err := nb.Client.Transact(ctx, ovsdb.Operation{
		Op: ovsdb.OperationSelect, Table: ovnnb.LogicalRouterTable,
		Where: []ovsdb.Condition{ovsdb.NewCondition("_uuid", ovsdb.ConditionEqual, ovsdb.UUID{GoUUID: lr.UUID})},
	})
	if err != nil {
		return nil, err
	}
	if len(results) != 1 || len(results[0].Rows) != 1 {
		return nil, errors.New("expected one router from the in-memory server")
	}
	var live ovnnb.LogicalRouter
	db := nb.Cache().DatabaseModel()
	info, err := db.NewModelInfo(&live)
	if err != nil {
		return nil, err
	}
	if err := db.Mapper.GetRowData(&results[0].Rows[0], info); err != nil {
		return nil, err
	}
	order := func(ids *[]string, server []string) {
		if sets.New((*ids)...).Equal(sets.New(server...)) {
			*ids = server
		}
	}
	order(&lr.Policies, live.Policies)
	order(&lr.Ports, live.Ports)
	order(&lr.StaticRoutes, live.StaticRoutes)
	return lr, nil
}

func (nb *vpcTransitNB) ListLogicalRouterPolicies(name string, priority int, ids map[string]string, ignoreEmpty bool) ([]*ovnnb.LogicalRouterPolicy, error) {
	if nb.staleRouter != nil && name == nb.staleRouter.Name && priority == -1 && ids == nil {
		return nb.stalePolicies, nil
	}
	return nb.OVNNbClient.ListLogicalRouterPolicies(name, priority, ids, ignoreEmpty)
}

func (nb *vpcTransitNB) CreatePeerRouterPort(local, remote, address string) error {
	if nb.beforePeer != nil {
		nb.beforePeer()
	}
	return nb.OVNNbClient.CreatePeerRouterPort(local, remote, address)
}

func (nb *vpcTransitNB) AddLogicalRouterStaticRoute(name, table, policy, prefix string, bfd *string, ids map[string]string, hops ...string) error {
	if nb.failAdd {
		return errors.New("route add failed")
	}
	if nb.skipAdd {
		return nil
	}
	return nb.OVNNbClient.AddLogicalRouterStaticRoute(name, table, policy, prefix, bfd, ids, hops...)
}

func (nb *vpcTransitNB) DeleteLogicalRouterStaticRoute(name string, table, policy *string, prefix, hop string) error {
	if nb.failDel {
		return errors.New("route delete failed")
	}
	if nb.skipDel {
		return nil
	}
	return nb.OVNNbClient.DeleteLogicalRouterStaticRoute(name, table, policy, prefix, hop)
}

func (nb *vpcTransitNB) DeleteLogicalRouterPort(name string) error {
	if nb.skipPortDel {
		return nil
	}
	return nb.OVNNbClient.DeleteLogicalRouterPort(name)
}

func transitDrop(match string) *fabricv1.PolicyRoute {
	return &fabricv1.PolicyRoute{Priority: netapi.RouterPolicyPriorityPeeringTransit, Match: match, Action: fabricv1.PolicyRouteActionDrop}
}

func transitController(t *testing.T, nb *vpcTransitNB, spec fabricv1.VpcSpec) *Controller {
	t.Helper()
	// No status or last-policy history survives a restart in these tests.
	vpc := &fabricv1.Vpc{
		ObjectMeta: metav1.ObjectMeta{Name: "hub", Finalizers: []string{util.FabricControllerFinalizer}},
		Spec:       spec,
	}
	fake, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Vpcs: []*fabricv1.Vpc{vpc}})
	require.NoError(t, err)
	c := fake.fakeController
	c.vpcKeyMutex = keymutex.NewHashed(1)
	c.OVNNbClient = nb
	return c
}

func (nb *vpcTransitNB) checkDrops(t *testing.T, want ...string) {
	t.Helper()
	policies, err := nb.OVNNbClient.ListLogicalRouterPolicies("hub", netapi.RouterPolicyPriorityPeeringTransit, nil, true)
	require.NoError(t, err)
	var got []string
	for _, p := range policies {
		if p.ExternalIDs["vendor"] == util.VendorTag && len(p.ExternalIDs) == 1 {
			require.Equal(t, ovnnb.LogicalRouterPolicyActionDrop, p.Action)
			got = append(got, p.Match)
		}
	}
	require.ElementsMatch(t, want, got)
}

func TestVpcTransitAtomicReplacement(t *testing.T) {
	nb := &vpcTransitNB{OVNNbClient: netapitest.NewNB(t), abortWrite: 1}
	require.NoError(t, nb.CreateLogicalRouter("hub"))
	const (
		old  = transitAB + ".src != 10.1.0.0/16"
		next = transitAB + ".src != 10.1.0.0/24"
	)
	spec := fabricv1.VpcSpec{
		VpcPeerings: []*fabricv1.VpcPeering{
			{RemoteVpc: "a", LocalConnectIP: "100.96.0.1/30"},
			{RemoteVpc: "b", LocalConnectIP: "100.96.0.5/30"},
		},
		PolicyRoutes: []*fabricv1.PolicyRoute{transitDrop(next), transitDrop(transitBA)},
	}
	for _, peer := range spec.VpcPeerings {
		require.NoError(t, nb.CreatePeerRouterPort("hub", peer.RemoteVpc, peer.LocalConnectIP))
	}
	priority := netapi.RouterPolicyPriorityPeeringTransit
	vendor := map[string]string{"vendor": util.VendorTag}
	for _, match := range []string{old, transitBA} {
		require.NoError(t, nb.AddLogicalRouterPolicy("hub", priority, match, "drop", nil, nil, vendor))
	}
	// Even an identical drop owned by another reconciler must keep its UUID
	// and external IDs through replacement and cleanup.
	for _, ids := range []map[string]string{
		{"vendor": util.VendorTag, netapi.OwnerKey: "gateway/Network/ns/hub/uid"},
		{"vendor": util.VendorTag, "subnet": "s"},
		{"vendor": util.VendorTag, "isU2ORoutePolicy": "true"},
		{"vendor": "another-writer"},
	} {
		require.NoError(t, nb.CreateLogicalRouterPolicies("hub", &ovnnb.LogicalRouterPolicy{
			UUID: ovsclient.NamedUUID(), Priority: priority, Match: old, Action: "drop", ExternalIDs: ids,
		}))
	}
	before, err := nb.ListLogicalRouterPolicies("hub", priority, nil, true)
	require.NoError(t, err)
	c := transitController(t, nb, spec)
	require.ErrorContains(t, c.handleAddOrUpdateVpc("hub"), "replace transit drops")
	nb.checkDrops(t, old, transitBA)
	require.NoError(t, c.handleAddOrUpdateVpc("hub"))
	nb.checkDrops(t, next, transitBA)
	require.Equal(t, 2, nb.writes, "one failed and one successful transaction")
	after, err := nb.ListLogicalRouterPolicies("hub", priority, nil, true)
	require.NoError(t, err)
	for _, p := range before {
		if p.Match != old || len(p.ExternalIDs) != 1 || p.ExternalIDs["vendor"] != util.VendorTag {
			require.Contains(t, after, p)
		}
	}
	require.NoError(t, c.handleAddOrUpdateVpc("hub"))
	require.Equal(t, 2, nb.writes, "steady state")
}

func TestVpcTransitFirstInstallFailsClosed(t *testing.T) {
	nb := &vpcTransitNB{OVNNbClient: netapitest.NewNB(t), abortWrite: 1}
	require.NoError(t, nb.CreateLogicalRouter("hub"))
	spec := fabricv1.VpcSpec{
		VpcPeerings: []*fabricv1.VpcPeering{
			{RemoteVpc: "a", LocalConnectIP: "100.96.0.1/30"},
			{RemoteVpc: "b", LocalConnectIP: "100.96.0.5/30"},
		},
		StaticRoutes: []*fabricv1.StaticRoute{{Policy: fabricv1.PolicyDst, CIDR: "0.0.0.0/0", NextHopIP: "100.96.0.6"}},
		PolicyRoutes: []*fabricv1.PolicyRoute{transitDrop(transitAB), transitDrop(transitBA)},
	}
	priority := netapi.RouterPolicyPriorityPeeringTransit
	foreign := map[string]string{"vendor": util.VendorTag, "subnet": "s"}
	require.NoError(t, nb.AddLogicalRouterPolicy("hub", priority, transitAB, "allow", nil, nil, foreign))
	c := transitController(t, nb, spec)
	require.ErrorContains(t, c.handleAddOrUpdateVpc("hub"), "another writer")
	existing, err := nb.GetLogicalRouterPolicy("hub", priority, transitAB, false)
	require.NoError(t, err)
	require.Len(t, existing, 1)
	require.Equal(t, foreign, existing[0].ExternalIDs)
	require.Equal(t, "allow", existing[0].Action)
	require.Zero(t, nb.writes)
	require.NoError(t, nb.DeleteLogicalRouterPolicyByUUID("hub", existing[0].UUID))

	require.ErrorContains(t, c.handleAddOrUpdateVpc("hub"), "replace transit drops")
	router, err := nb.GetLogicalRouter("hub", false)
	require.NoError(t, err)
	require.Empty(t, router.Ports)
	require.Empty(t, router.StaticRoutes)
	require.Empty(t, router.Policies)
	nb.beforePeer = func() { nb.checkDrops(t, transitAB, transitBA) }
	require.NoError(t, c.handleAddOrUpdateVpc("hub"))
	router, err = nb.GetLogicalRouter("hub", false)
	require.NoError(t, err)
	require.Len(t, router.Ports, 2)
	require.Len(t, router.StaticRoutes, 1)
	nb.checkDrops(t, transitAB, transitBA)
}

func TestVpcTransitGuardsPeerAndRouteChangesAcrossRestarts(t *testing.T) {
	nb := &vpcTransitNB{OVNNbClient: netapitest.NewNB(t), abortWrite: 1}
	require.NoError(t, nb.CreateLogicalRouter("hub"))
	require.NoError(t, nb.CreatePeerRouterPort("hub", "a", "100.96.0.1/30"))
	require.NoError(t, nb.CreatePeerRouterPort("hub", "b", "100.96.0.5/30"))
	vendor := map[string]string{"vendor": util.VendorTag}
	for _, match := range []string{transitAB, transitBA} {
		require.NoError(t, nb.AddLogicalRouterPolicy("hub", netapi.RouterPolicyPriorityPeeringTransit, match, "drop", nil, nil, vendor))
	}
	require.NoError(t, nb.AddLogicalRouterStaticRoute("hub", "", "dst-ip", "0.0.0.0/0", nil, vendor, "100.96.0.6"))
	spec := fabricv1.VpcSpec{
		VpcPeerings: []*fabricv1.VpcPeering{
			{RemoteVpc: "a", LocalConnectIP: "100.96.0.1/30"},
			{RemoteVpc: "c", LocalConnectIP: "100.96.0.5/30"},
		},
		StaticRoutes: []*fabricv1.StaticRoute{{Policy: fabricv1.PolicyDst, CIDR: "10.3.0.0/16", NextHopIP: "100.96.0.6"}},
		PolicyRoutes: []*fabricv1.PolicyRoute{transitDrop(transitAC), transitDrop(transitCA)},
	}
	reconcile := func() error { return transitController(t, nb, spec).handleAddOrUpdateVpc("hub") }
	checkPort := func(name string, want bool) {
		t.Helper()
		got, err := nb.LogicalRouterPortExists(name)
		require.NoError(t, err)
		require.Equal(t, want, got, name)
	}
	checkRoute := func(prefix string, want bool) {
		t.Helper()
		got, err := nb.LogicalRouterStaticRouteExists("hub", "", "dst-ip", prefix, "100.96.0.6")
		require.NoError(t, err)
		require.Equal(t, want, got, prefix)
	}
	nb.beforePeer = func() {
		checkPort("hub-b", false)
		checkRoute("0.0.0.0/0", false)
		nb.checkDrops(t, transitAB, transitBA, transitAC, transitCA)
	}
	require.ErrorContains(t, reconcile(), "replace transit drops")
	nb.checkDrops(t, transitAB, transitBA)
	checkPort("hub-b", true)
	checkPort("hub-c", false)
	checkRoute("0.0.0.0/0", true)
	checkRoute("10.3.0.0/16", false)

	nb.failAdd = true
	require.ErrorContains(t, reconcile(), "route add failed")
	nb.checkDrops(t, transitAB, transitBA, transitAC, transitCA)
	checkPort("hub-c", true)
	checkRoute("10.3.0.0/16", false)

	nb.failAdd = false
	nb.skipAdd = true
	require.ErrorContains(t, reconcile(), "static routes of VPC hub have not converged")
	checkRoute("10.3.0.0/16", false)
	nb.checkDrops(t, transitAB, transitBA, transitAC, transitCA)

	nb.skipAdd = false
	nb.abortWrite = nb.writes + 1
	require.ErrorContains(t, reconcile(), "replace transit drops")
	checkRoute("10.3.0.0/16", true)
	nb.checkDrops(t, transitAB, transitBA, transitAC, transitCA)

	nb.beforePeer = nil
	require.NoError(t, reconcile())
	nb.checkDrops(t, transitAC, transitCA)

	// Remove the last transit path. A failed route withdrawal must leave
	// the drops in place even with an empty target and empty VPC status.
	spec = fabricv1.VpcSpec{VpcPeerings: spec.VpcPeerings[:1]}
	nb.failDel = true
	require.ErrorContains(t, reconcile(), "route delete failed")
	checkPort("hub-c", false)
	checkRoute("10.3.0.0/16", true)
	nb.checkDrops(t, transitAC, transitCA)
	nb.failDel = false
	require.NoError(t, reconcile())
	checkRoute("10.3.0.0/16", false)
	nb.checkDrops(t)
}

func TestVpcTransitRequiresWithdrawalBeforeReusingNextHop(t *testing.T) {
	for _, port := range []bool{false, true} {
		name := "obsolete route"
		if port {
			name = "obsolete peer"
		}
		t.Run(name, func(t *testing.T) {
			nb := &vpcTransitNB{OVNNbClient: netapitest.NewNB(t), skipPortDel: port, skipDel: !port}
			require.NoError(t, nb.CreateLogicalRouter("hub"))
			require.NoError(t, nb.CreatePeerRouterPort("hub", "b", "100.96.0.5/30"))
			vendor := map[string]string{"vendor": util.VendorTag}
			require.NoError(t, nb.AddLogicalRouterStaticRoute("hub", "", "dst-ip", "0.0.0.0/0", nil, vendor, "100.96.0.6"))
			// A single peer does not need transit drops. It still must not
			// inherit the previous peer's default on the same connection range.
			spec := fabricv1.VpcSpec{
				VpcPeerings: []*fabricv1.VpcPeering{{RemoteVpc: "c", LocalConnectIP: "100.96.0.5/30"}},
				StaticRoutes: []*fabricv1.StaticRoute{{
					Policy: fabricv1.PolicyDst, CIDR: "10.3.0.0/16", NextHopIP: "100.96.0.6",
				}},
			}
			reconcile := func() error { return transitController(t, nb, spec).handleAddOrUpdateVpc("hub") }
			nb.beforePeer = func() { t.Fatal("activated a replacement peer before withdrawal") }
			require.ErrorContains(t, reconcile(), "withdrawal")
			exists, err := nb.LogicalRouterPortExists("hub-c")
			require.NoError(t, err)
			require.False(t, exists)
			nb.skipPortDel, nb.skipDel, nb.beforePeer = false, false, nil
			require.NoError(t, reconcile())
			exists, err = nb.LogicalRouterPortExists("hub-c")
			require.NoError(t, err)
			require.True(t, exists)
			lr, err := nb.GetLogicalRouter("hub", false)
			require.NoError(t, err)
			require.Len(t, lr.Ports, 1)
			require.Len(t, lr.StaticRoutes, 1)
			found, err := nb.LogicalRouterStaticRouteExists("hub", "", "dst-ip", "10.3.0.0/16", "100.96.0.6")
			require.NoError(t, err)
			require.True(t, found)
		})
	}
}

func TestVpcTransitWithdrawalCommittedReplyLost(t *testing.T) {
	for _, tc := range []struct {
		name string
		addC bool
	}{
		{"restore B with unchanged drops", false},
		{"restore B and add C", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			nb := &vpcTransitNB{OVNNbClient: netapitest.NewNB(t)}
			spec := fabricv1.VpcSpec{
				VpcPeerings: []*fabricv1.VpcPeering{
					{RemoteVpc: "a", LocalConnectIP: "100.96.0.1/30"},
					{RemoteVpc: "b", LocalConnectIP: "100.96.0.5/30"},
				},
				PolicyRoutes: []*fabricv1.PolicyRoute{transitDrop(transitAB), transitDrop(transitBA)},
			}
			reconcile := func(spec fabricv1.VpcSpec) error {
				return transitController(t, nb, spec).handleAddOrUpdateVpc("hub")
			}
			require.NoError(t, reconcile(spec))
			nb.checkDrops(t, transitAB, transitBA)
			nb.loseReply = true
			require.ErrorContains(t, reconcile(fabricv1.VpcSpec{VpcPeerings: spec.VpcPeerings[:1]}), "committed, reply lost")
			nb.checkDrops(t)
			require.Len(t, nb.staleRouter.Policies, 2)

			want := []string{transitAB, transitBA}
			if tc.addC {
				spec.VpcPeerings = append(spec.VpcPeerings, &fabricv1.VpcPeering{RemoteVpc: "c", LocalConnectIP: "100.96.0.9/30"})
				for _, match := range []string{
					transitAC, transitCA,
					`inport == "hub-b" && outport == "hub-c" && ip4`,
					`inport == "hub-c" && outport == "hub-b" && ip4`,
				} {
					want = append(want, match)
					spec.PolicyRoutes = append(spec.PolicyRoutes, transitDrop(match))
				}
			}
			nb.beforePeer = func() { t.Fatal("activated a peer using a stale monitor") }
			if tc.addC {
				require.ErrorContains(t, reconcile(spec), "replace transit drops")
			} else {
				require.ErrorContains(t, reconcile(spec), "verify transit snapshot")
			}
			nb.checkDrops(t)
			live, err := nb.OVNNbClient.GetLogicalRouter("hub", false)
			require.NoError(t, err)
			require.Len(t, live.Ports, 1)

			// A partial monitor refresh is insufficient too.
			nb.stalePolicies = nil
			require.ErrorContains(t, reconcile(spec), "inconsistent transit snapshot")
			nb.checkDrops(t)

			// A refreshed monitor must permit recovery, with every pair
			// already protected at the first peer activation.
			nb.staleRouter, nb.stalePolicies = nil, nil
			nb.beforePeer = func() { nb.checkDrops(t, want...) }
			require.NoError(t, reconcile(spec))
			nb.checkDrops(t, want...)
			live, err = nb.GetLogicalRouter("hub", false)
			require.NoError(t, err)
			require.Len(t, live.Ports, len(spec.VpcPeerings))
		})
	}
}

func TestVpcTransitRejectsChangesAfterPlanning(t *testing.T) {
	vendor := map[string]string{"vendor": util.VendorTag}
	for _, tc := range []struct {
		name   string
		change func(*testing.T, *ovs.OVNNbClient)
	}{
		{"policy ownership", func(t *testing.T, db *ovs.OVNNbClient) {
			ps, err := db.ListLogicalRouterPolicies("hub", -1, nil, true)
			require.NoError(t, err)
			require.Len(t, ps, 2)
			ps[0].ExternalIDs["subnet"] = "foreign"
			require.NoError(t, db.UpdateLogicalRouterPolicy(ps[0], &ps[0].ExternalIDs))
		}},
		{"policy action", func(t *testing.T, db *ovs.OVNNbClient) {
			ps, err := db.ListLogicalRouterPolicies("hub", -1, nil, true)
			require.NoError(t, err)
			require.Len(t, ps, 2)
			ps[0].Action = "allow"
			require.NoError(t, db.UpdateLogicalRouterPolicy(ps[0], &ps[0].Action))
		}},
		{"peer networks", func(t *testing.T, db *ovs.OVNNbClient) {
			require.NoError(t, db.CreatePeerRouterPort("hub", "a", "100.96.0.9/30"))
		}},
		{"route next hop", func(t *testing.T, db *ovs.OVNNbClient) {
			rs, err := db.ListLogicalRouterStaticRoutes("hub", nil, nil, "", nil)
			require.NoError(t, err)
			require.Len(t, rs, 1)
			rs[0].Nexthop = "100.96.0.6"
			require.NoError(t, db.UpdateLogicalRouterStaticRoute(rs[0], &rs[0].Nexthop))
		}},
		{"additional peer reference", func(t *testing.T, db *ovs.OVNNbClient) {
			require.NoError(t, db.CreatePeerRouterPort("hub", "c", "100.96.0.9/30"))
		}},
		{"additional route reference", func(t *testing.T, db *ovs.OVNNbClient) {
			require.NoError(t, db.AddLogicalRouterStaticRoute("hub", "", "dst-ip", "10.1.0.0/16", nil, vendor, "100.96.0.6"))
		}},
		{"peer name on different router", func(t *testing.T, db *ovs.OVNNbClient) {
			require.NoError(t, db.CreateLogicalRouter("other"))
			p := &ovnnb.LogicalRouterPort{UUID: ovsclient.NamedUUID(), Name: "hub-b", MAC: util.GenerateMac(), Networks: []string{"100.96.0.13/30"}}
			ops, err := db.CreateLogicalRouterPortOp(p, "other")
			require.NoError(t, err)
			require.NoError(t, db.Transact("add-other-port", ops))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			nb := &vpcTransitNB{OVNNbClient: netapitest.NewNB(t)}
			require.NoError(t, nb.CreateLogicalRouter("hub"))
			require.NoError(t, nb.CreatePeerRouterPort("hub", "a", "100.96.0.1/30"))
			require.NoError(t, nb.AddLogicalRouterStaticRoute("hub", "", "dst-ip", "0.0.0.0/0", nil, vendor, "100.96.0.2"))
			for _, match := range []string{transitAB, transitBA} {
				require.NoError(t, nb.AddLogicalRouterPolicy("hub", netapi.RouterPolicyPriorityPeeringTransit, match, "drop", nil, nil, vendor))
			}
			spec := fabricv1.VpcSpec{
				VpcPeerings: []*fabricv1.VpcPeering{
					{RemoteVpc: "a", LocalConnectIP: "100.96.0.1/30"},
					{RemoteVpc: "b", LocalConnectIP: "100.96.0.5/30"},
				},
				StaticRoutes: []*fabricv1.StaticRoute{{Policy: fabricv1.PolicyDst, CIDR: "0.0.0.0/0", NextHopIP: "100.96.0.2"}},
				PolicyRoutes: []*fabricv1.PolicyRoute{transitDrop(transitAB), transitDrop(transitBA)},
			}
			nb.beforeTransact = func() { tc.change(t, nb.OVNNbClient) }
			nb.beforePeer = func() { t.Fatal("activated a peer after a change to the checked topology") }
			require.ErrorContains(t, transitController(t, nb, spec).handleAddOrUpdateVpc("hub"), "verify transit snapshot")
			require.Nil(t, nb.beforeTransact)
		})
	}
}
