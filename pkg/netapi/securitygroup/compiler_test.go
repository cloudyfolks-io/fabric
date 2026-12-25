package securitygroup_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/feature/secgroup"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/netapitest"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/securitygroup"
	"github.com/cloudyfolks-io/fabric/pkg/ovs"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
)

// The ACLs in the northbound database with the real compiler, also after the engine wrote
// its own ACLs on the port group of the same record.
func TestACLs(t *testing.T) {
	api := netapitest.Start(t)
	f := netapitest.NewDeps(t)
	if errors.Is(secgroup.Delete(f.OVN, "ovn.sg.probe"), netapi.ErrNotBuilt) {
		t.Skip("pkg/feature/secgroup is not built")
	}
	api.Run(t, f.Deps, securitygroup.Setup)

	group := netapitest.SecurityGroup(api.Namespace(t), "web")
	group.Spec.Egress = nil
	group.Spec.Ingress = []netv1.IngressRule{
		{RuleMatch: netv1.RuleMatch{Priority: 10}, From: netv1.Peer{CIDR: "10.0.0.0/8"}},
		{RuleMatch: netv1.RuleMatch{Priority: 10, Action: netv1.RuleDeny}, From: netv1.Peer{CIDR: "10.0.0.0/8"}},
	}
	api.Create(t, group)
	name := netv1.SecurityGroupRecordName(group.Namespace, group.Name)
	portGroup := ovs.GetSgPortGroupName(name)

	type acl struct {
		direction string
		priority  int
		action    string
	}
	allow := netapi.SecurityGroupRulePriority(10, false)
	compiled := func(c *assert.CollectT) {
		acls, err := f.OVN.ListAcls("", map[string]string{"parent": portGroup})
		require.NoError(c, err)
		var got []acl
		for _, a := range acls {
			assert.True(c, netapi.Owned(a.ExternalIDs), "ACL without owner: %s", a.Match)
			if a.Priority == netapi.ACLPrioritySecurityGroupDrop || a.Priority == allow || a.Priority == allow+1 {
				got = append(got, acl{a.Direction, a.Priority, a.Action})
			}
		}
		assert.ElementsMatch(c, []acl{
			{ovnnb.ACLDirectionToLport, netapi.ACLPrioritySecurityGroupDrop, ovnnb.ACLActionDrop},
			{ovnnb.ACLDirectionFromLport, netapi.ACLPrioritySecurityGroupDrop, ovnnb.ACLActionDrop},
			{ovnnb.ACLDirectionToLport, allow, ovnnb.ACLActionAllowRelated},
			{ovnnb.ACLDirectionToLport, allow + 1, ovnnb.ACLActionDrop},
		}, got)
	}
	require.EventuallyWithT(t, compiled, 10*time.Second, 50*time.Millisecond)

	// The engine adds its base ACLs and writes the port group without the owner.
	require.NoError(t, f.OVN.CreatePortGroup(portGroup, map[string]string{"type": "security_group", "sg": name}))
	require.NoError(t, f.OVN.CreateSgBaseACL(name, ovnnb.ACLDirectionToLport))
	record := &fabricv1.SecurityGroup{}
	record.Name = name
	api.Eventually(t, record, func() bool { return record.Generation > 0 })
	record.Status.ObservedGeneration = record.Generation
	record.Status.PortGroup = portGroup
	require.NoError(t, api.Client.Status().Update(context.Background(), record))

	require.EventuallyWithT(t, compiled, 10*time.Second, 50*time.Millisecond)
	pg, err := f.OVN.GetPortGroup(portGroup, false)
	require.NoError(t, err)
	require.True(t, netapi.Owned(pg.ExternalIDs))

	require.NoError(t, api.Client.Delete(context.Background(), group))
	require.Eventually(t, func() bool {
		pg, err := f.OVN.GetPortGroup(portGroup, true)
		return err == nil && pg == nil
	}, 10*time.Second, 50*time.Millisecond)
}
