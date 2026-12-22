package controller

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
	"k8s.io/utils/keymutex"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	fabricfake "github.com/cloudyfolks-io/fabric/pkg/client/clientset/versioned/fake"
	fabriclister "github.com/cloudyfolks-io/fabric/pkg/client/listers/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/ovs"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

func mockLsp() *ovnnb.LogicalSwitchPort {
	return &ovnnb.LogicalSwitchPort{
		ExternalIDs: map[string]string{
			"associated_sg_default-securitygroup": "false",
			"associated_sg_sg":                    "true",
			"security_groups":                     "sg",
		},
	}
}

func TestSecurityGroupAcknowledgesBothDirectionsForTheCurrentGeneration(t *testing.T) {
	fake := newFakeController(t)
	sg := &fabricv1.SecurityGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "receipt-sg", Generation: 3},
		Status: fabricv1.SecurityGroupStatus{
			ObservedGeneration: 2, IngressLastSyncSuccess: true, EgressLastSyncSuccess: true,
		},
	}
	fail := errors.New("base egress ACL failed")
	for _, baseResult := range []error{fail, nil} {
		gomock.InOrder(
			fake.mockOvnClient.EXPECT().UpdateSgACL(sg, ovnnb.ACLDirectionToLport).Return(nil),
			fake.mockOvnClient.EXPECT().CreateSgBaseACL(sg.Name, ovnnb.ACLDirectionToLport).Return(nil),
			fake.mockOvnClient.EXPECT().UpdateSgACL(sg, ovnnb.ACLDirectionFromLport).Return(nil),
			fake.mockOvnClient.EXPECT().CreateSgBaseACL(sg.Name, ovnnb.ACLDirectionFromLport).Return(baseResult),
		)
		if baseResult != nil {
			require.ErrorIs(t, fake.fakeController.syncSgACLs(sg, false), fail)
			require.EqualValues(t, 2, sg.Status.ObservedGeneration)
			require.False(t, sg.Status.EgressLastSyncSuccess)
			continue
		}
		require.NoError(t, fake.fakeController.syncSgACLs(sg, false))
		require.Equal(t, sg.Generation, sg.Status.ObservedGeneration)
		require.True(t, sg.Status.IngressLastSyncSuccess)
		require.True(t, sg.Status.EgressLastSyncSuccess)
		require.NotEmpty(t, sg.Status.IngressMd5)
		require.NotEmpty(t, sg.Status.EgressMd5)
	}
	status := sg.Status
	require.NoError(t, fake.fakeController.syncSgACLs(sg, false))
	require.Equal(t, status, sg.Status)
}

func TestSecurityGroupReceiptConflictRequiresReconciliation(t *testing.T) {
	sg := &fabricv1.SecurityGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "receipt-sg", ResourceVersion: "17", Generation: 5},
		Status:     fabricv1.SecurityGroupStatus{ObservedGeneration: 5},
	}
	fabricClient := fabricfake.NewSimpleClientset()
	fabricClient.PrependReactor("patch", "security-groups", func(a k8stesting.Action) (bool, runtime.Object, error) {
		action := a.(k8stesting.PatchAction)
		require.Equal(t, "status", action.GetSubresource())
		require.Equal(t, types.MergePatchType, action.GetPatchType())
		var payload fabricv1.SecurityGroup
		require.NoError(t, json.Unmarshal(action.GetPatch(), &payload))
		require.Equal(t, sg.ResourceVersion, payload.ResourceVersion)
		require.Equal(t, sg.Generation, payload.Status.ObservedGeneration)
		return true, nil, k8serrors.NewConflict(a.GetResource().GroupResource(), sg.Name, errors.New("the spec changed"))
	})
	c := &Controller{config: &Configuration{FabricClient: fabricClient}}
	require.True(t, k8serrors.IsConflict(c.patchSgStatus(sg)))
	require.Len(t, fabricClient.Actions(), 1)
}

func Test_getPortSg(t *testing.T) {
	t.Run("only have one sg", func(t *testing.T) {
		c := &Controller{}
		port := mockLsp()
		out, err := c.getPortSg(port)
		require.NoError(t, err)
		require.ElementsMatch(t, []string{"sg"}, out)
	})

	t.Run("have two and more sgs", func(t *testing.T) {
		c := &Controller{}
		port := mockLsp()
		port.ExternalIDs["associated_sg_default-securitygroup"] = "true"
		out, err := c.getPortSg(port)
		require.NoError(t, err)
		require.ElementsMatch(t, []string{"sg", "default-securitygroup"}, out)
	})
}

func newSecurityGroupController(t *testing.T, groups ...*fabricv1.SecurityGroup) *fakeController {
	t.Helper()
	fake := newFakeController(t)
	c := fake.fakeController
	c.sgKeyMutex = keymutex.NewHashed(0)
	c.addOrUpdateSgQueue = newTypedRateLimitingQueue[string](t.Name()+"-groups", nil)
	c.syncSgPortsQueue = newTypedRateLimitingQueue[string](t.Name()+"-ports", nil)
	t.Cleanup(c.addOrUpdateSgQueue.ShutDown)
	t.Cleanup(c.syncSgPortsQueue.ShutDown)
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	for _, group := range groups {
		require.NoError(t, indexer.Add(group))
	}
	c.sgsLister = fabriclister.NewSecurityGroupLister(indexer)
	return fake
}

func requireDenyAllQueued(t *testing.T, c *Controller) {
	t.Helper()
	require.Equal(t, 1, c.addOrUpdateSgQueue.Len())
	key, _ := c.addOrUpdateSgQueue.Get()
	defer c.addOrUpdateSgQueue.Done(key)
	require.Equal(t, util.DenyAllSecurityGroup, key)
}

func TestPortsOfMissingSecurityGroupsAreDenied(t *testing.T) {
	fake := newSecurityGroupController(t)
	fake.mockOvnClient.EXPECT().ListNormalLogicalSwitchPorts(true, map[string]string{sgsKey: ""}).Return([]ovnnb.LogicalSwitchPort{
		{Name: "missing", ExternalIDs: map[string]string{sgsKey: "typo"}},
		{Name: "existing", ExternalIDs: map[string]string{sgsKey: "ready"}},
	}, nil)
	fake.mockOvnClient.EXPECT().PortGroupSetPorts(ovs.GetSgPortGroupName(util.DenyAllSecurityGroup), []string{"missing", "existing"}).Return(nil)

	require.NoError(t, fake.fakeController.updateDenyAllSgPorts())
}

func TestDenyAllIsRefreshedWhenTheGroupIsNotReady(t *testing.T) {
	fake := newSecurityGroupController(t, &fabricv1.SecurityGroup{ObjectMeta: metav1.ObjectMeta{Name: "later"}})
	notReady := errors.New("port group is not ready")
	fake.mockOvnClient.EXPECT().ListLogicalSwitchPorts(false, map[string]string{"associated_sg_later": "true"}, nil).Return([]ovnnb.LogicalSwitchPort{{Name: "early"}}, nil)
	fake.mockOvnClient.EXPECT().PortGroupSetPorts("", []string{"early"}).Return(notReady)

	require.ErrorIs(t, fake.fakeController.syncSgLogicalPort("later"), notReady)
	requireDenyAllQueued(t, fake.fakeController)
}

func TestDenyAllIsRefreshedAfterThePortNamesItsGroups(t *testing.T) {
	fake := newSecurityGroupController(t)
	c := fake.fakeController
	gomock.InOrder(
		fake.mockOvnClient.EXPECT().GetLogicalSwitchPort("port", false).Return(&ovnnb.LogicalSwitchPort{Name: "port"}, nil),
		fake.mockOvnClient.EXPECT().SetLogicalSwitchPortExternalIDs("port", map[string]string{"associated_sg_later": "true"}).Return(nil),
		fake.mockOvnClient.EXPECT().SetLogicalSwitchPortExternalIDs("port", map[string]string{sgsKey: "later"}).DoAndReturn(func(string, map[string]string) error {
			require.Zero(t, c.addOrUpdateSgQueue.Len())
			return nil
		}),
	)

	require.NoError(t, c.reconcilePortSg("port", "later"))
	requireDenyAllQueued(t, c)
}

func TestSecurityGroupIsRetriedWhenItsRemoteGroupAppears(t *testing.T) {
	refers := func(name, remote string, observed int64) *fabricv1.SecurityGroup {
		sg := &fabricv1.SecurityGroup{ObjectMeta: metav1.ObjectMeta{Name: name, Generation: 1}}
		sg.Spec.IngressRules = []fabricv1.SecurityGroupRule{{RemoteType: fabricv1.SgRemoteTypeSg, RemoteSecurityGroup: remote}}
		if observed != 0 {
			sg.Status = fabricv1.SecurityGroupStatus{ObservedGeneration: observed, PortGroup: name}
		}
		return sg
	}
	remote := &fabricv1.SecurityGroup{ObjectMeta: metav1.ObjectMeta{Name: "remote", Generation: 1}}
	c := newSecurityGroupController(t, remote, refers("waiting", "remote", 0), refers("applied", "remote", 1), refers("unrelated", "other", 0)).fakeController

	c.enqueueAddSg(remote)

	var queued []string
	for c.addOrUpdateSgQueue.Len() != 0 {
		key, _ := c.addOrUpdateSgQueue.Get()
		c.addOrUpdateSgQueue.Done(key)
		queued = append(queued, key)
	}
	require.ElementsMatch(t, []string{"remote", "waiting"}, queued)
}

func TestPodSecurityGroupsIgnoresWhiteSpace(t *testing.T) {
	for annotation, want := range map[string]string{
		"": "", "sg-a": "sg-a", " sg-a ": "sg-a", "sg-a\n": "sg-a", "sg-a, sg-b": "sg-a,sg-b", "sg-a,,\tsg-b,": "sg-a,sg-b",
	} {
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{"net1.cloudyfolks.io/security_groups": annotation}}}
		require.Equal(t, want, podSecurityGroups(pod, "net1"), "%q", annotation)
	}
}

func TestInvalidStoredSecurityGroupDoesNotStopTheStartupSync(t *testing.T) {
	invalid := &fabricv1.SecurityGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "invalid"},
		Spec: fabricv1.SecurityGroupSpec{IngressRules: []fabricv1.SecurityGroupRule{{
			IPVersion: "ipv4", Priority: 1, RemoteType: fabricv1.SgRemoteTypeAddress, RemoteAddress: "0.0.0.0/0",
			Protocol: "sctp", Policy: fabricv1.SgPolicyAllow,
		}}},
	}
	valid := &fabricv1.SecurityGroup{ObjectMeta: metav1.ObjectMeta{Name: "valid"}}
	fake := newSecurityGroupController(t, invalid, valid)
	fake.mockOvnClient.EXPECT().SGLostACL(valid).Return(false, nil)

	require.NoError(t, fake.fakeController.syncSecurityGroup())
}

func TestSecurityGroupRulesThatOVNWouldMisreadAreRejected(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*fabricv1.SecurityGroupRule)
		want   string
	}{
		"valid":                   {change: func(*fabricv1.SecurityGroupRule) {}},
		"empty protocol":          {change: func(r *fabricv1.SecurityGroupRule) { r.Protocol = "" }},
		"one address":             {change: func(r *fabricv1.SecurityGroupRule) { r.RemoteAddress = "10.0.0.1" }},
		"IPv6":                    {change: func(r *fabricv1.SecurityGroupRule) { r.IPVersion, r.RemoteAddress = "ipv6", "fd00::/64" }},
		"uppercase protocol":      {change: func(r *fabricv1.SecurityGroupRule) { r.Protocol = "TCP" }, want: "invalid security group protocol"},
		"unsupported protocol":    {change: func(r *fabricv1.SecurityGroupRule) { r.Protocol = "sctp" }, want: "invalid security group protocol"},
		"remote address list":     {change: func(r *fabricv1.SecurityGroupRule) { r.RemoteAddress = "10.0.0.1/32,10.0.0.2/32" }, want: "remote address: invalid IP or CIDR"},
		"local address list":      {change: func(r *fabricv1.SecurityGroupRule) { r.LocalAddress = "10.0.0.1/32,10.0.0.2/32" }, want: "local address: invalid IP or CIDR"},
		"IPv6 address, IPv4 rule": {change: func(r *fabricv1.SecurityGroupRule) { r.RemoteAddress = "fd00::1" }, want: "is not an ipv4 address"},
		"IPv4-mapped, IPv4 rule":  {change: func(r *fabricv1.SecurityGroupRule) { r.RemoteAddress = "::ffff:10.0.0.1" }, want: "is not an ipv4 address"},
		"IPv4 address, IPv6 rule": {change: func(r *fabricv1.SecurityGroupRule) { r.IPVersion = "ipv6" }, want: "is not an ipv6 address"},
	} {
		t.Run(name, func(t *testing.T) {
			rule := fabricv1.SecurityGroupRule{
				IPVersion: "ipv4", Priority: 1, RemoteType: fabricv1.SgRemoteTypeAddress, RemoteAddress: "10.0.0.0/8",
				Protocol: fabricv1.SgProtocolICMP, Policy: fabricv1.SgPolicyDrop,
			}
			tc.change(&rule)
			for _, spec := range []fabricv1.SecurityGroupSpec{
				{IngressRules: []fabricv1.SecurityGroupRule{rule}},
				{EgressRules: []fabricv1.SecurityGroupRule{rule}},
			} {
				err := (&Controller{}).validateSgRule(&fabricv1.SecurityGroup{Spec: spec})
				if tc.want == "" {
					require.NoError(t, err)
				} else {
					require.ErrorContains(t, err, tc.want)
				}
			}
		})
	}
}

func Test_validateSgRule(t *testing.T) {
	t.Parallel()

	ctrl := &Controller{}
	baseSG := func(rules ...fabricv1.SecurityGroupRule) *fabricv1.SecurityGroup {
		return &fabricv1.SecurityGroup{
			ObjectMeta: metav1.ObjectMeta{Name: "test-sg"},
			Spec: fabricv1.SecurityGroupSpec{
				Tier:         util.SecurityGroupAPITierMinimum,
				IngressRules: rules,
			},
		}
	}

	t.Run("valid local address as CIDR", func(t *testing.T) {
		t.Parallel()

		sg := baseSG(fabricv1.SecurityGroupRule{
			IPVersion:     "ipv4",
			Priority:      1,
			RemoteType:    fabricv1.SgRemoteTypeAddress,
			RemoteAddress: "10.0.0.0/8",
			LocalAddress:  "192.168.1.0/24",
			Protocol:      "all",
			Policy:        fabricv1.SgPolicy(ovnnb.ACLActionAllow),
		})
		err := ctrl.validateSgRule(sg)
		require.NoError(t, err)
	})

	t.Run("valid local address as IP", func(t *testing.T) {
		t.Parallel()

		sg := baseSG(fabricv1.SecurityGroupRule{
			IPVersion:     "ipv4",
			Priority:      1,
			RemoteType:    fabricv1.SgRemoteTypeAddress,
			RemoteAddress: "10.0.0.1",
			LocalAddress:  "192.168.1.100",
			Protocol:      "all",
			Policy:        fabricv1.SgPolicy(ovnnb.ACLActionAllow),
		})
		err := ctrl.validateSgRule(sg)
		require.NoError(t, err)
	})

	t.Run("invalid local address CIDR", func(t *testing.T) {
		t.Parallel()

		sg := baseSG(fabricv1.SecurityGroupRule{
			IPVersion:     "ipv4",
			Priority:      1,
			RemoteType:    fabricv1.SgRemoteTypeAddress,
			RemoteAddress: "10.0.0.1",
			LocalAddress:  "999.999.999.0/24",
			Protocol:      "all",
			Policy:        fabricv1.SgPolicy(ovnnb.ACLActionAllow),
		})
		err := ctrl.validateSgRule(sg)
		require.ErrorContains(t, err, "invalid IP or CIDR")
	})

	t.Run("invalid local address IP", func(t *testing.T) {
		t.Parallel()

		sg := baseSG(fabricv1.SecurityGroupRule{
			IPVersion:     "ipv4",
			Priority:      1,
			RemoteType:    fabricv1.SgRemoteTypeAddress,
			RemoteAddress: "10.0.0.1",
			LocalAddress:  "not-an-ip",
			Protocol:      "all",
			Policy:        fabricv1.SgPolicy(ovnnb.ACLActionAllow),
		})
		err := ctrl.validateSgRule(sg)
		require.ErrorContains(t, err, "invalid IP or CIDR")
	})

	t.Run("valid local port range with TCP and local address", func(t *testing.T) {
		t.Parallel()

		sg := baseSG(fabricv1.SecurityGroupRule{
			IPVersion:          "ipv4",
			Priority:           1,
			RemoteType:         fabricv1.SgRemoteTypeAddress,
			RemoteAddress:      "10.0.0.1",
			LocalAddress:       "192.168.1.100",
			Protocol:           "tcp",
			Policy:             fabricv1.SgPolicy(ovnnb.ACLActionAllow),
			PortRangeMin:       80,
			PortRangeMax:       443,
			SourcePortRangeMin: 1024,
			SourcePortRangeMax: 65535,
		})
		err := ctrl.validateSgRule(sg)
		require.NoError(t, err)
	})

	t.Run("invalid local port range out of bounds", func(t *testing.T) {
		t.Parallel()

		sg := baseSG(fabricv1.SecurityGroupRule{
			IPVersion:          "ipv4",
			Priority:           1,
			RemoteType:         fabricv1.SgRemoteTypeAddress,
			RemoteAddress:      "10.0.0.1",
			LocalAddress:       "192.168.1.100",
			Protocol:           "tcp",
			Policy:             fabricv1.SgPolicy(ovnnb.ACLActionAllow),
			PortRangeMin:       80,
			PortRangeMax:       443,
			SourcePortRangeMin: 0,
			SourcePortRangeMax: 65535,
		})
		err := ctrl.validateSgRule(sg)
		require.ErrorContains(t, err, "sourcePortRange is out of range")
	})

	t.Run("invalid local port range min greater than max", func(t *testing.T) {
		t.Parallel()

		sg := baseSG(fabricv1.SecurityGroupRule{
			IPVersion:          "ipv4",
			Priority:           1,
			RemoteType:         fabricv1.SgRemoteTypeAddress,
			RemoteAddress:      "10.0.0.1",
			LocalAddress:       "192.168.1.100",
			Protocol:           "udp",
			Policy:             fabricv1.SgPolicy(ovnnb.ACLActionAllow),
			PortRangeMin:       80,
			PortRangeMax:       443,
			SourcePortRangeMin: 9000,
			SourcePortRangeMax: 8000,
		})
		err := ctrl.validateSgRule(sg)
		require.ErrorContains(t, err, "range Minimum value greater than maximum value")
	})
}

func TestSecurityGroupAddressSetsHoldVipsWithoutPortSecurity(t *testing.T) {
	sg := &fabricv1.SecurityGroup{ObjectMeta: metav1.ObjectMeta{Name: "web"}, Status: fabricv1.SecurityGroupStatus{PortGroup: "pg"}}
	fake := newSecurityGroupController(t, sg)
	fake.mockOvnClient.EXPECT().ListLogicalSwitchPorts(false, map[string]string{"associated_sg_web": "true"}, nil).Return([]ovnnb.LogicalSwitchPort{{
		Name:        "port",
		Addresses:   []string{"00:00:00:00:00:01 10.0.0.10"},
		ExternalIDs: map[string]string{"vips": "10.0.0.100,fd00::100,broken"},
	}}, nil)
	fake.mockOvnClient.EXPECT().PortGroupSetPorts("pg", []string{"port"}).Return(nil)
	fake.mockOvnClient.EXPECT().AddressSetUpdateAddress(ovs.GetSgV4AssociatedName("web"), "10.0.0.10", "10.0.0.100").Return(nil)
	fake.mockOvnClient.EXPECT().AddressSetUpdateAddress(ovs.GetSgV6AssociatedName("web"), "fd00::100").Return(nil)

	require.NoError(t, fake.fakeController.syncSgLogicalPort("web"))
}
