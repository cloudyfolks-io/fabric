package controller

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/feature/secgroup"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/netapitest"
	"github.com/cloudyfolks-io/fabric/pkg/ovs"
)

// A public SecurityGroup takes over a record that still has the rules of an earlier release,
// and the controller restarts.
func TestRestartAfterTakeoverKeepsTheCompiledACLs(t *testing.T) {
	record := &fabricv1.SecurityGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "taken", Generation: 1, Labels: map[string]string{netv1.LabelOwnerUID: "u1"}},
		Spec: fabricv1.SecurityGroupSpec{IngressRules: []fabricv1.SecurityGroupRule{{
			IPVersion: "ipv4", Priority: 100, RemoteType: fabricv1.SgRemoteTypeAddress,
			RemoteAddress: "0.0.0.0/0", Policy: fabricv1.SgPolicyAllow,
		}}},
	}
	fake := newSecurityGroupController(t, record)
	nb := netapitest.NewNB(t)
	c := fake.fakeController
	c.OVNNbClient = nb
	_, err := c.config.FabricClient.FabricV1().SecurityGroups().Create(context.Background(), record, metav1.CreateOptions{})
	require.NoError(t, err)

	portGroup := ovs.GetSgPortGroupName(record.Name)
	owner := netapi.Owner{Kind: "SecurityGroup", Namespace: "ns", Name: "taken", UID: "u1"}
	deny := netv1.SecurityGroupSpec{Ingress: []netv1.IngressRule{{
		RuleMatch: netv1.RuleMatch{Action: netv1.RuleDeny, Priority: 1},
		From:      netv1.Peer{CIDR: "10.0.0.9/32"},
	}}}
	require.NoError(t, secgroup.Sync(nb, owner, portGroup, deny, func(string) (string, bool) { return "", false }))
	before, err := nb.ListAcls("", map[string]string{"parent": portGroup})
	require.NoError(t, err)

	require.NoError(t, c.syncSecurityGroup())

	after, err := nb.ListAcls("", map[string]string{"parent": portGroup})
	require.NoError(t, err)
	require.ElementsMatch(t, before, after)
	group, err := nb.GetPortGroup(portGroup, false)
	require.NoError(t, err)
	require.Equal(t, owner.Value(netapi.WriterSecurityGroup), group.ExternalIDs[netapi.OwnerKey])

	// The engine still reports the record and keeps its members.
	patched, err := c.config.FabricClient.FabricV1().SecurityGroups().Get(context.Background(), record.Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, portGroup, patched.Status.PortGroup)
	require.True(t, patched.Status.IngressLastSyncSuccess && patched.Status.EgressLastSyncSuccess)
	require.Equal(t, 1, c.syncSgPortsQueue.Len())
}

// The record keeps the rules of the earlier release, which may name a group that is gone.
// The engine still has to report the record, or the SecurityGroup never gets Ready.
func TestTakenOverRecordSyncsWithRulesThatNoLongerResolve(t *testing.T) {
	record := &fabricv1.SecurityGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "taken", Generation: 1, Labels: map[string]string{netv1.LabelOwnerUID: "u1"}},
		Spec: fabricv1.SecurityGroupSpec{IngressRules: []fabricv1.SecurityGroupRule{{
			IPVersion: "ipv4", Priority: 100, RemoteType: fabricv1.SgRemoteTypeSg,
			RemoteSecurityGroup: "gone", Policy: fabricv1.SgPolicyAllow,
		}}},
	}
	fake := newSecurityGroupController(t, record)
	c := fake.fakeController
	c.OVNNbClient = netapitest.NewNB(t)
	_, err := c.config.FabricClient.FabricV1().SecurityGroups().Create(context.Background(), record, metav1.CreateOptions{})
	require.NoError(t, err)

	require.NoError(t, c.handleAddOrUpdateSg(record.Name, false))

	patched, err := c.config.FabricClient.FabricV1().SecurityGroups().Get(context.Background(), record.Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.True(t, patched.Status.IngressLastSyncSuccess && patched.Status.EgressLastSyncSuccess)
}
