package controller

import (
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

func handoffAdmissionFixture(t *testing.T) (*Controller, *fabricv1.Subnet) {
	t.Helper()
	t.Setenv("FABRIC_HANDOFF_PROVIDER", "public")
	t.Setenv("FABRIC_HANDOFF_TRANSIT_SWITCH", "transit")
	t.Setenv("FABRIC_HANDOFF_DC_SWITCH", "carrier")
	t.Setenv("FABRIC_HANDOFF_EDGE_ROUTER", "outside")
	t.Setenv("FABRIC_HANDOFF_TRANSIT_VLAN", "30")
	t.Setenv("FABRIC_HANDOFF_CONTROL_VLAN", "31")
	t.Setenv("FABRIC_HANDOFF_DC_VLAN", "101")
	t.Setenv("FABRIC_HANDOFF_NEXT_HOP", "100.65.0.1")
	s := &fabricv1.Subnet{
		ObjectMeta: metav1.ObjectMeta{Name: "transit"},
		Spec: fabricv1.SubnetSpec{
			Provider: util.OvnProvider, Vpc: util.DefaultVpc, Vlan: "inside", CIDRBlock: "100.65.0.0/16", Gateway: "100.65.0.1",
		},
	}
	f, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Vpcs:    []*fabricv1.Vpc{handoffVPC(), {ObjectMeta: metav1.ObjectMeta{Name: "ordinary"}}},
		Subnets: []*fabricv1.Subnet{s, {ObjectMeta: metav1.ObjectMeta{Name: "workload"}}},
		Vlans: []*fabricv1.Vlan{
			{ObjectMeta: metav1.ObjectMeta{Name: "inside"}, Spec: fabricv1.VlanSpec{ID: 30, Provider: "public"}},
			{ObjectMeta: metav1.ObjectMeta{Name: "control"}, Spec: fabricv1.VlanSpec{ID: 31, Provider: "public"}},
			{ObjectMeta: metav1.ObjectMeta{Name: "dc"}, Spec: fabricv1.VlanSpec{ID: 101, Provider: "public"}},
			{ObjectMeta: metav1.ObjectMeta{Name: "other"}, Spec: fabricv1.VlanSpec{ID: 31, Provider: "private"}},
		},
		ProviderNetworks: []*fabricv1.ProviderNetwork{
			{ObjectMeta: metav1.ObjectMeta{Name: "public"}, Status: fabricv1.ProviderNetworkStatus{Vlans: []string{"inside", "control", "dc"}}},
			{ObjectMeta: metav1.ObjectMeta{Name: "private"}, Status: fabricv1.ProviderNetworkStatus{Vlans: []string{"other"}}},
		},
		Namespaces: []*corev1.Namespace{{ObjectMeta: metav1.ObjectMeta{
			Name: "test", Annotations: map[string]string{util.LogicalSwitchAnnotation: "transit,workload"},
		}}},
	})
	require.NoError(t, err)
	return f.fakeController, s
}

func TestHandoffAdmissionVlanAndSubnet(t *testing.T) {
	c, transit := handoffAdmissionFixture(t)
	require.NoError(t, c.validateSubnetVlan(transit))
	dc, err := c.vlansLister.Get("dc")
	require.NoError(t, err)
	require.ErrorContains(t, c.checkVlanConflict(dc), "reserved")
	control, err := c.vlansLister.Get("control")
	require.NoError(t, err)
	require.ErrorContains(t, c.checkVlanConflict(control), "reserved")
	operator := transit.DeepCopy()
	operator.Spec.Provider = "transit.kube-system.fabric"
	require.NoError(t, c.validateSubnetVlan(operator))

	for _, modify := range []func(*fabricv1.Subnet){
		func(s *fabricv1.Subnet) { s.Name = "other" },
		func(s *fabricv1.Subnet) { s.Spec.Vlan = "other" },
		func(s *fabricv1.Subnet) { s.Spec.Vlan = "dc" },
		func(s *fabricv1.Subnet) { s.Name, s.Spec.Vlan = "rogue", "control" },
		func(s *fabricv1.Subnet) { s.Spec.Provider = "tenant.default.fabric" },
		func(s *fabricv1.Subnet) { s.Spec.Gateway = "100.65.0.2" },
		func(s *fabricv1.Subnet) { s.Spec.U2OInterconnection = true },
		func(s *fabricv1.Subnet) { s.Spec.LogicalGateway = true },
		func(s *fabricv1.Subnet) { s.Spec.Namespaces = []string{"tenant"} },
		func(s *fabricv1.Subnet) { s.Spec.Vips = []string{"100.65.0.2"} },
	} {
		s := transit.DeepCopy()
		modify(s)
		require.Error(t, c.validateSubnetVlan(s))
		require.Error(t, c.reconcileVlan(s)) // no OVN mutation expected
	}
	other := transit.DeepCopy()
	other.Name, other.Spec.Vlan = "other", "other"
	require.NoError(t, c.validateSubnetVlan(other))
	require.NoError(t, c.checkHandoffAttachment(other, ""))
	for _, name := range []string{"carrier", "transit"} {
		s := &fabricv1.Subnet{ObjectMeta: metav1.ObjectMeta{Name: name}}
		require.Error(t, c.validateSubnetVlan(s))
		require.Error(t, c.handleDeleteLogicalSwitch(name))
	}
	// The old localnet might still refer to the public provider.
	require.NoError(t, c.setLocalnetTag("other", 31))
	require.NoError(t, c.setLocalnetTag("other", 101))
	require.NoError(t, c.setLocalnetTag("transit", 20))
	t.Setenv("FABRIC_HANDOFF_PROVIDER", "")
	require.NoError(t, c.checkVlanConflict(dc))
	require.NoError(t, c.checkHandoffAttachment(transit, ""))
}

func TestHandoffAdmissionPorts(t *testing.T) {
	c, transit := handoffAdmissionFixture(t)
	require.NoError(t, c.checkHandoffAttachment(transit, "vpc-a"))
	require.Error(t, c.checkHandoffAttachment(transit, "ordinary"))
	require.Error(t, c.checkHandoffAttachment(transit, util.DefaultVpc))
	require.Error(t, c.handleAddVpcExternalSubnet("vpc", "transit"))
	require.Error(t, c.handleAddVpcExternalSubnet("vpc-a-2", "transit"))
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pod", Namespace: "test"}}
	for _, kind := range []providerType{providerTypeOriginal, providerTypeIPAM} {
		_, _, _, _, err := c.acquireAddress(pod, &fabricNet{Type: kind, Subnet: transit})
		require.ErrorContains(t, err, "reserved")
	}
	candidates, err := c.getNsAvailableSubnets(pod, &fabricNet{Subnet: &fabricv1.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "workload"}}})
	require.NoError(t, err)
	require.Len(t, candidates, 1)
	require.Equal(t, "workload", candidates[0].Subnet.Name)

	h := handoffPolicy()
	vpc := handoffVPC()
	require.NoError(t, h.checkVpc(vpc))
	vpc.Name = "another-vpc"
	require.NoError(t, h.checkVpc(vpc))
	for _, mutate := range []func(*fabricv1.VpcSpec){
		func(s *fabricv1.VpcSpec) { s.DynamicRouting = nil },
		func(s *fabricv1.VpcSpec) { s.DynamicRouting.ExternalSubnet = "services" },
		func(s *fabricv1.VpcSpec) { s.DynamicRouting.LocalOnly = false },
		func(s *fabricv1.VpcSpec) { s.DynamicRouting.MaintainVrf = true },
		func(s *fabricv1.VpcSpec) {
			s.DynamicRouting.Redistribute = []fabricv1.RedistributeType{fabricv1.RedistributeConnected}
		},
		func(s *fabricv1.VpcSpec) { s.DynamicRouting.Redistribute = nil },
		func(s *fabricv1.VpcSpec) { s.DynamicRouting.VrfID = 0 },
		func(s *fabricv1.VpcSpec) { s.EnableExternal = false },
	} {
		changed := vpc.DeepCopy()
		mutate(&changed.Spec)
		require.Error(t, h.checkVpc(changed))
	}
	vpc.Spec.ExtraExternalSubnets = []string{"carrier"}
	require.Error(t, h.checkVpc(vpc))
	vpc.Spec.DynamicRouting = nil
	vpc.Spec.ExtraExternalSubnets = nil
	vpc.Spec.VpcPeerings = []*fabricv1.VpcPeering{{RemoteVpc: "outside"}}
	require.Error(t, h.checkVpc(vpc))
	vpc.Spec.VpcPeerings = nil
	vpc.Name = "outside"
	require.Error(t, h.checkVpc(vpc))
	require.Error(t, c.handleDelVpc(vpc))
}

func TestHandoffServiceAdmission(t *testing.T) {
	c, transit := handoffAdmissionFixture(t)
	t.Setenv("FABRIC_HANDOFF_EDGE_ROUTER", "public-edge")
	h := handoffPolicy()
	for _, name := range []string{"public-edge-ingress", "public-edge-vip-link", "public-edge-vip-1", "public-edge-vip-63"} {
		s := &fabricv1.Subnet{ObjectMeta: metav1.ObjectMeta{Name: name}}
		require.Error(t, c.validateSubnetVlan(s))
		require.Error(t, c.handleDeleteLogicalSwitch(name))
		require.Error(t, c.checkHandoffAttachment(s, ""))
		require.Error(t, c.checkHandoffAttachment(s, "vpc-a"))
		vpc := handoffVPC()
		vpc.Spec.ExtraExternalSubnets = append(vpc.Spec.ExtraExternalSubnets, name)
		require.ErrorContains(t, h.checkVpc(vpc), name)
		vpc = handoffVPC()
		vpc.Name = name
		require.ErrorContains(t, h.checkVpc(vpc), name)
		require.Error(t, c.handleDelVpc(vpc))
	}
	vpc := handoffVPC()
	vpc.Status.Router = "public-edge-ingress"
	require.Error(t, h.checkVpc(vpc))
	vpc = handoffVPC()
	vpc.Spec.VpcPeerings = []*fabricv1.VpcPeering{{RemoteVpc: "public-edge-ingress"}}
	require.Error(t, h.checkVpc(vpc))
	vpc = handoffVPC()
	vpc.Spec.ExtraExternalSubnets = nil
	vpc.Spec.DynamicRouting.ExternalSubnet = "public-edge-vip-1"
	require.Error(t, h.checkVpc(vpc))
	require.NoError(t, h.checkVpc(handoffVPC()))
	require.NoError(t, c.checkHandoffAttachment(transit, "vpc-a"))
	s := &fabricv1.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "public-edge-vip-web"}}
	require.NoError(t, c.validateSubnetVlan(s))
	s.Spec.Vpc = "public-edge-ingress"
	require.Error(t, c.validateSubnetVlan(s))
	t.Setenv("FABRIC_HANDOFF_PROVIDER", "")
	s.Name = "public-edge-vip-1"
	require.NoError(t, c.validateSubnetVlan(s))
	require.NoError(t, handoffPolicy().checkVpc(vpc))
}

func TestHandoffAdmissionUpgrade(t *testing.T) {
	c, transit := handoffAdmissionFixture(t)
	c.config.EnableLb = true
	transit = transit.DeepCopy()
	transit.Spec.Provider = "transit.kube-system.fabric"
	transit.Spec.Vpc = ""
	transit.Spec.EnableLb = new(true)
	s, err := c.formatSubnet(transit)
	require.NoError(t, err)
	require.Equal(t, c.config.ClusterRouter, s.Spec.Vpc)
	require.Equal(t, "transit.kube-system.fabric", s.Spec.Provider)
	require.True(t, s.Spec.Transit)
	require.True(t, s.Spec.DisableGatewayCheck)
	require.False(t, *s.Spec.EnableLb)
	require.NoError(t, c.validateSubnetVlan(s))
}
