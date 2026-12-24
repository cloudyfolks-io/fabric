package isolation_test

import (
	"fmt"
	"net/netip"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/feature/isolation"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/netapitest"
	"github.com/cloudyfolks-io/fabric/pkg/ovs"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

const (
	logicalSwitch = "ns-subnet"
	router        = "ns-network"
	routerPort    = logicalSwitch + "-" + router
)

var (
	owner    = netapi.Owner{Kind: "Subnet", Namespace: "ns", Name: "subnet", UID: "uid-1"}
	gateways = []netip.Addr{netip.MustParseAddr("fd00:1::1"), netip.MustParseAddr("10.1.0.1")}
)

func newSwitch(t *testing.T) *ovs.OVNNbClient {
	t.Helper()
	nb := netapitest.NewNB(t)
	require.NoError(t, nb.CreateLogicalRouter(router))
	require.NoError(t, nb.CreateLogicalSwitch(logicalSwitch, router, "10.1.0.0/24,fd00:1::/64", "10.1.0.1,fd00:1::1", "00:00:00:00:00:01", true, false))
	return nb
}

// rows are the ACLs of the switch that the database holds, one line each.
func rows(t *testing.T, nb *ovs.OVNNbClient) []string {
	t.Helper()
	ls, err := nb.GetLogicalSwitch(logicalSwitch, false)
	require.NoError(t, err)
	acls, err := nb.ListAcls("", nil)
	require.NoError(t, err)
	var out []string
	for _, acl := range acls {
		if slices.Contains(ls.ACLs, acl.UUID) {
			out = append(out, fmt.Sprintf("%s %d %s %s", acl.Direction, acl.Priority, acl.Action, acl.Match))
		}
	}
	slices.Sort(out)
	return out
}

func uuids(t *testing.T, nb *ovs.OVNNbClient) []string {
	t.Helper()
	ls, err := nb.GetLogicalSwitch(logicalSwitch, false)
	require.NoError(t, err)
	ids := slices.Clone(ls.ACLs)
	slices.Sort(ids)
	return ids
}

func TestSync(t *testing.T) {
	nb := newSwitch(t)
	ex := netv1.IsolationExceptions{
		From: []string{"192.168.7.9/16", "fd00:aaaa::1/48", "172.16.0.0/12"},
		To:   []string{"10.96.0.0/12", "10.96.0.1/12"},
	}
	require.NoError(t, isolation.Sync(nb, owner, logicalSwitch, gateways, ex))

	want := []string{
		`from-lport 20000 drop ip || arp`,
		`from-lport 20500 allow-related ip4.dst == {10.96.0.0/12}`,
		`from-lport 21000 allow inport == {"ns-subnet-ns-network"}`,
		`from-lport 21000 allow-related arp && (arp.tpa == {10.1.0.1} || arp.spa == {10.1.0.1} || arp.op == 2)`,
		`from-lport 21000 allow-related ip4.dst == {10.1.0.1}`,
		`from-lport 21000 allow-related ip6.dst == {fd00:1::1}`,
		`from-lport 21000 allow-related nd || nd_rs`,
		`from-lport 21000 allow-related udp.src == 546 && udp.dst == 547 && ip6`,
		`from-lport 21000 allow-related udp.src == 68 && udp.dst == 67 && ip4`,
		`to-lport 20000 drop ip || arp`,
		`to-lport 20500 allow-related ip4.src == {172.16.0.0/12, 192.168.0.0/16}`,
		`to-lport 20500 allow-related ip6.src == {fd00:aaaa::/48}`,
		`to-lport 21000 allow outport == {"ns-subnet-ns-network"}`,
		`to-lport 21000 allow-related arp && (arp.tpa == {10.1.0.1} || arp.spa == {10.1.0.1} || arp.op == 2)`,
		`to-lport 21000 allow-related ip4.src == {10.1.0.1}`,
		`to-lport 21000 allow-related ip6.src == {fd00:1::1}`,
		`to-lport 21000 allow-related nd || nd_ra`,
		`to-lport 21000 allow-related udp.src == 547 && udp.dst == 546 && ip6`,
		`to-lport 21000 allow-related udp.src == 67 && udp.dst == 68 && ip4`,
	}
	require.Equal(t, want, rows(t, nb))

	acls, err := nb.ListAcls("", map[string]string{netapi.OwnerKey: owner.Value(netapi.WriterIsolation)})
	require.NoError(t, err)
	require.Len(t, acls, len(want))
	for _, acl := range acls {
		require.Equal(t, util.ConvertSGTierToOvnTier(util.SecurityGroupAPITierMinimum), acl.Tier)
		require.Equal(t, util.VendorTag, acl.ExternalIDs["vendor"])
		// above the rules and the base allows of security groups, below the platform
		require.Greater(t, acl.Priority, netapi.ACLPrioritySecurityGroupBase)
		require.Less(t, acl.Priority, netapi.ACLPriorityPlatformAllow)
	}

	before := uuids(t, nb)
	require.NoError(t, isolation.Sync(nb, owner, logicalSwitch, gateways, ex))
	require.Equal(t, before, uuids(t, nb), "a second run writes nothing")
}

func TestSyncChangesAndOneFamily(t *testing.T) {
	nb := newSwitch(t)
	require.NoError(t, isolation.Sync(nb, owner, logicalSwitch, gateways, netv1.IsolationExceptions{From: []string{"10.0.0.0/8"}}))
	require.NoError(t, isolation.Sync(nb, owner, logicalSwitch, gateways[1:], netv1.IsolationExceptions{}))

	got := rows(t, nb)
	require.Len(t, got, 10)
	for _, row := range got {
		require.NotContains(t, row, "10.0.0.0/8")
		require.NotContains(t, row, "ip6")
		require.NotContains(t, row, "nd")
	}
	acls, err := nb.ListAcls("", nil)
	require.NoError(t, err)
	require.Len(t, acls, 10, "replaced rows are gone")

	// an object restored from a backup has another UID
	restored := owner
	restored.UID = "uid-2"
	require.NoError(t, isolation.Sync(nb, restored, logicalSwitch, gateways[1:], netv1.IsolationExceptions{}))
	require.Equal(t, got, rows(t, nb))
}

func TestInvalidInputKeepsTheRows(t *testing.T) {
	nb := newSwitch(t)
	require.NoError(t, isolation.Sync(nb, owner, logicalSwitch, gateways, netv1.IsolationExceptions{}))
	before := uuids(t, nb)

	require.Error(t, isolation.Sync(nb, owner, logicalSwitch, gateways, netv1.IsolationExceptions{From: []string{"10.0.0.1"}}))
	require.Error(t, isolation.Sync(nb, owner, logicalSwitch, gateways, netv1.IsolationExceptions{To: []string{"x"}}))
	require.Error(t, isolation.Sync(nb, owner, logicalSwitch, nil, netv1.IsolationExceptions{}))
	require.Error(t, isolation.Sync(nb, owner, logicalSwitch, []netip.Addr{{}}, netv1.IsolationExceptions{}))
	require.Equal(t, before, uuids(t, nb))
}

func TestDeleteRemovesOnlyItsRows(t *testing.T) {
	nb := newSwitch(t)
	addEngineACL := func() {
		acl := fabricv1.ACL{Direction: ovnnb.ACLDirectionToLport, Priority: 1001, Match: "ip4", Action: ovnnb.ACLActionAllowRelated}
		require.NoError(t, nb.UpdateLogicalSwitchACL(logicalSwitch, "10.1.0.0/24", []fabricv1.ACL{acl}, false))
	}
	addEngineACL()
	require.NoError(t, isolation.Sync(nb, owner, logicalSwitch, gateways, netv1.IsolationExceptions{}))
	all := len(rows(t, nb))

	// what the engine does on every run of a Subnet record
	require.NoError(t, nb.DeleteAcls(logicalSwitch, ovs.LogicalSwitchKey, "", nil))
	require.Len(t, rows(t, nb), all-1, "only the engine row went")

	addEngineACL()
	require.NoError(t, isolation.Delete(nb, owner, logicalSwitch))
	require.Equal(t, []string{"to-lport 1001 allow-related ip4"}, rows(t, nb))
	require.NoError(t, isolation.Delete(nb, owner, logicalSwitch))
}

func TestPhysicalNetworkPortPasses(t *testing.T) {
	nb := netapitest.NewNB(t)
	require.NoError(t, nb.CreateBareLogicalSwitch(logicalSwitch))
	require.NoError(t, nb.CreateLocalnetLogicalSwitchPort(logicalSwitch, "localnet."+logicalSwitch, "provider", "10.1.0.0/24", 100))
	require.NoError(t, isolation.Sync(nb, owner, logicalSwitch, gateways[1:], netv1.IsolationExceptions{}))
	require.Contains(t, rows(t, nb), `from-lport 21000 allow inport == {"localnet.ns-subnet"}`)
}

// Without a port towards the gateway the switch closes at once, and the caller comes back.
func TestSwitchWithoutUplink(t *testing.T) {
	nb := netapitest.NewNB(t)
	require.NoError(t, nb.CreateBareLogicalSwitch(logicalSwitch))
	require.Error(t, isolation.Sync(nb, owner, logicalSwitch, gateways, netv1.IsolationExceptions{}))
	require.Contains(t, rows(t, nb), "to-lport 20000 drop ip || arp")
}

func TestMissingSwitch(t *testing.T) {
	nb := netapitest.NewNB(t)
	require.Error(t, isolation.Sync(nb, owner, logicalSwitch, gateways, netv1.IsolationExceptions{}))
	require.NoError(t, isolation.Delete(nb, owner, logicalSwitch))
}
