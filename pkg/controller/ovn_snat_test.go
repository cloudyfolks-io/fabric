package controller

import (
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
)

func TestHandleAddOvnSnatRule_ConvergesGatewayPortWhenReady(t *testing.T) {
	vpc := &fabricv1.Vpc{
		ObjectMeta: metav1.ObjectMeta{Name: "vpc-h"},
		Spec: fabricv1.VpcSpec{
			ExtraExternalSubnets: []string{"transit", "services"},
			DynamicRouting:       &fabricv1.VpcDynamicRouting{Enabled: true, ExternalSubnet: "transit"},
		},
	}
	eip := &fabricv1.OvnEip{
		ObjectMeta: metav1.ObjectMeta{Name: "eip-services"},
		Spec:       fabricv1.OvnEipSpec{ExternalSubnet: "services"},
		Status:     fabricv1.OvnEipStatus{V4Ip: "100.67.128.4"},
	}
	snat := &fabricv1.OvnSnatRule{
		ObjectMeta: metav1.ObjectMeta{Name: "snat-ready"},
		Spec:       fabricv1.OvnSnatRuleSpec{OvnEip: "eip-services"},
		Status: fabricv1.OvnSnatRuleStatus{
			Ready: true, Vpc: "vpc-h", V4Eip: "100.67.128.4", V4IpCidr: "10.0.0.0/8",
		},
	}
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Vpcs: []*fabricv1.Vpc{vpc}, OvnEips: []*fabricv1.OvnEip{eip}, OvnSnatRules: []*fabricv1.OvnSnatRule{snat},
	})
	require.NoError(t, err)
	fc.mockOvnClient.EXPECT().GetLogicalRouterPort("vpc-h-services", true).Return(&ovnnb.LogicalRouterPort{UUID: "services-lrp-uuid"}, nil)
	fc.mockOvnClient.EXPECT().EnsureNatGatewayPort("vpc-h", ovnnb.NATTypeSNAT, "100.67.128.4", "10.0.0.0/8", "services-lrp-uuid").Return(nil)

	require.NoError(t, fc.fakeController.handleAddOvnSnatRule("snat-ready"))
}

func TestHandleAddOvnFip_ConvergesGatewayPortWhenReady(t *testing.T) {
	vpc := &fabricv1.Vpc{
		ObjectMeta: metav1.ObjectMeta{Name: "vpc-h"},
		Spec: fabricv1.VpcSpec{
			ExtraExternalSubnets: []string{"transit", "services"},
			DynamicRouting:       &fabricv1.VpcDynamicRouting{Enabled: true, ExternalSubnet: "transit"},
		},
	}
	eip := &fabricv1.OvnEip{
		ObjectMeta: metav1.ObjectMeta{Name: "eip-pool"},
		Spec:       fabricv1.OvnEipSpec{ExternalSubnet: "public-pool"},
		Status:     fabricv1.OvnEipStatus{V4Ip: "91.246.31.42"},
	}
	fip := &fabricv1.OvnFip{
		ObjectMeta: metav1.ObjectMeta{Name: "fip-ready"},
		Spec:       fabricv1.OvnFipSpec{OvnEip: "eip-pool"},
		Status: fabricv1.OvnFipStatus{
			Ready: true, Vpc: "vpc-h", V4Eip: "91.246.31.42", V4Ip: "10.0.0.11",
		},
	}
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Vpcs: []*fabricv1.Vpc{vpc}, OvnEips: []*fabricv1.OvnEip{eip}, OvnFipRules: []*fabricv1.OvnFip{fip},
	})
	require.NoError(t, err)
	fc.mockOvnClient.EXPECT().GetLogicalRouterPort("vpc-h-public-pool", true).Return(nil, nil)
	fc.mockOvnClient.EXPECT().GetLogicalRouterPort("vpc-h-transit", false).Return(&ovnnb.LogicalRouterPort{UUID: "transit-lrp-uuid"}, nil)
	fc.mockOvnClient.EXPECT().EnsureNatGatewayPort("vpc-h", ovnnb.NATTypeDNATAndSNAT, "91.246.31.42", "10.0.0.11", "transit-lrp-uuid").Return(nil)
	// A VPC with dynamic routing NATs on its gateway chassis: a distributed rule of an earlier
	// version is made centralized.
	fc.mockOvnClient.EXPECT().EnsureNatCentralized("vpc-h", "91.246.31.42", "10.0.0.11").Return(nil)

	require.NoError(t, fc.fakeController.handleAddOvnFip("fip-ready"))
}

func TestResyncDynamicRoutingOvnFips_EnqueuesReadyFipsOfDynamicRoutingVpcs(t *testing.T) {
	vpcs := []*fabricv1.Vpc{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "vpc-bgp"},
			Spec:       fabricv1.VpcSpec{DynamicRouting: &fabricv1.VpcDynamicRouting{Enabled: true, ExternalSubnet: "transit"}},
		},
		{ObjectMeta: metav1.ObjectMeta{Name: "vpc-l2"}},
	}
	fips := []*fabricv1.OvnFip{
		{ObjectMeta: metav1.ObjectMeta{Name: "fip-bgp"}, Status: fabricv1.OvnFipStatus{Ready: true, Vpc: "vpc-bgp", V4Eip: "192.0.2.6", V4Ip: "10.0.0.22"}},
		{ObjectMeta: metav1.ObjectMeta{Name: "fip-l2"}, Status: fabricv1.OvnFipStatus{Ready: true, Vpc: "vpc-l2", V4Eip: "192.0.2.7", V4Ip: "10.0.0.23"}},
		{ObjectMeta: metav1.ObjectMeta{Name: "fip-pending"}, Status: fabricv1.OvnFipStatus{Vpc: "vpc-bgp"}},
	}
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Vpcs: vpcs, OvnFipRules: fips})
	require.NoError(t, err)
	fc.fakeController.addOvnFipQueue = newTypedRateLimitingQueue[string]("AddOvnFip", nil)

	fc.fakeController.resyncDynamicRoutingOvnFips()

	require.Equal(t, 1, fc.fakeController.addOvnFipQueue.Len())
	key, _ := fc.fakeController.addOvnFipQueue.Get()
	require.Equal(t, "fip-bgp", key)
}

func TestHandleAddOvnFip_KeepsDistributedNatWithoutDynamicRouting(t *testing.T) {
	vpc := &fabricv1.Vpc{ObjectMeta: metav1.ObjectMeta{Name: "vpc-l2"}}
	eip := &fabricv1.OvnEip{
		ObjectMeta: metav1.ObjectMeta{Name: "eip-public"},
		Spec:       fabricv1.OvnEipSpec{ExternalSubnet: "public"},
		Status:     fabricv1.OvnEipStatus{V4Ip: "192.0.2.7"},
	}
	fip := &fabricv1.OvnFip{
		ObjectMeta: metav1.ObjectMeta{Name: "fip-l2"},
		Spec:       fabricv1.OvnFipSpec{OvnEip: "eip-public"},
		Status:     fabricv1.OvnFipStatus{Ready: true, Vpc: "vpc-l2", V4Eip: "192.0.2.7", V4Ip: "10.0.0.12"},
	}
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Vpcs: []*fabricv1.Vpc{vpc}, OvnEips: []*fabricv1.OvnEip{eip}, OvnFipRules: []*fabricv1.OvnFip{fip},
	})
	require.NoError(t, err)
	fc.mockOvnClient.EXPECT().EnsureNatGatewayPort("vpc-l2", ovnnb.NATTypeDNATAndSNAT, "192.0.2.7", "10.0.0.12", "").Return(nil)

	require.NoError(t, fc.fakeController.handleAddOvnFip("fip-l2"))
}

func TestHandleAddOvnFip_CreatesCentralizedNatWithDynamicRouting(t *testing.T) {
	vpc := &fabricv1.Vpc{
		ObjectMeta: metav1.ObjectMeta{Name: "vpc-h"},
		Spec: fabricv1.VpcSpec{
			ExtraExternalSubnets: []string{"transit"},
			DynamicRouting:       &fabricv1.VpcDynamicRouting{Enabled: true, ExternalSubnet: "transit"},
		},
	}
	subnet := &fabricv1.Subnet{
		ObjectMeta: metav1.ObjectMeta{Name: "web"},
		Spec:       fabricv1.SubnetSpec{Vpc: "vpc-h", CIDRBlock: "10.0.0.0/24"},
	}
	ip := &fabricv1.IP{
		ObjectMeta: metav1.ObjectMeta{Name: "vm1.web"},
		Spec:       fabricv1.IPSpec{Subnet: "web", V4IPAddress: "10.0.0.11", MacAddress: "aa:bb:cc:dd:ee:01"},
	}
	eip := &fabricv1.OvnEip{
		ObjectMeta: metav1.ObjectMeta{Name: "eip-pool"},
		Spec:       fabricv1.OvnEipSpec{ExternalSubnet: "public-pool"},
		Status:     fabricv1.OvnEipStatus{V4Ip: "91.246.31.42"},
	}
	fip := &fabricv1.OvnFip{
		ObjectMeta: metav1.ObjectMeta{Name: "fip-new"},
		Spec:       fabricv1.OvnFipSpec{OvnEip: "eip-pool", IPName: "vm1.web"},
	}
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Vpcs: []*fabricv1.Vpc{vpc}, Subnets: []*fabricv1.Subnet{subnet}, IPs: []*fabricv1.IP{ip},
		OvnEips: []*fabricv1.OvnEip{eip}, OvnFipRules: []*fabricv1.OvnFip{fip},
	})
	require.NoError(t, err)
	fc.mockOvnClient.EXPECT().GetLogicalRouterPort("vpc-h-public-pool", true).Return(nil, nil)
	fc.mockOvnClient.EXPECT().GetLogicalRouterPort("vpc-h-transit", false).Return(&ovnnb.LogicalRouterPort{UUID: "transit-lrp-uuid"}, nil)
	// No logical port and no external MAC: the gateway chassis does the NAT.
	fc.mockOvnClient.EXPECT().AddNat("vpc-h", ovnnb.NATTypeDNATAndSNAT, "91.246.31.42", "10.0.0.11", "", "", "transit-lrp-uuid",
		map[string]string{"stateless": "false"}).Return(nil)

	_ = fc.fakeController.handleAddOvnFip("fip-new")
}
