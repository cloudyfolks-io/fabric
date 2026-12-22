package controller

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
)

func TestDeleteSubnetKeepsTheRoutesOfASameCIDRSuccessor(t *testing.T) {
	subnet := func(name, cidr, gateway string) *fabricv1.Subnet {
		return &fabricv1.Subnet{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec:       fabricv1.SubnetSpec{Vpc: "tenant", CIDRBlock: cidr, Gateway: gateway},
		}
	}
	deleted := subnet("old", "10.0.0.0/24,fd00::/64", "10.0.0.1,fd00::1")

	for _, tc := range []struct {
		name           string
		successor      *fabricv1.Subnet
		policy, static string
	}{
		{name: "none", successor: subnet("new", "10.1.0.0/24", "10.1.0.1"), policy: "10.0.0.0/24,fd00::/64", static: "10.0.0.0/24,fd00::/64"},
		{name: "same CIDR and gateway", successor: subnet("new", "10.0.0.0/24", "10.0.0.1"), policy: "fd00::/64", static: "fd00::/64"},
		{name: "same CIDR, other gateway", successor: subnet("new", "10.0.0.0/24", "10.0.0.254"), policy: "fd00::/64", static: "10.0.0.0/24,fd00::/64"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			subnets := []*fabricv1.Subnet{deleted, tc.successor}
			require.Equal(t, tc.policy, withoutSuccessorCIDRs(deleted, subnets, false).Spec.CIDRBlock)
			require.Equal(t, tc.static, withoutSuccessorCIDRs(deleted, subnets, true).Spec.CIDRBlock)
		})
	}
}

func TestHandleDeleteSubnetKeepsSuccessorRoutes(t *testing.T) {
	spec := fabricv1.SubnetSpec{Vpc: "tenant", CIDRBlock: "10.0.0.0/24", Gateway: "10.0.0.1"}
	deleted := &fabricv1.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "old"}, Spec: spec}
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Subnets: []*fabricv1.Subnet{{ObjectMeta: metav1.ObjectMeta{Name: "new"}, Spec: spec}},
		Vpcs:    []*fabricv1.Vpc{{ObjectMeta: metav1.ObjectMeta{Name: "tenant"}, Status: fabricv1.VpcStatus{Router: "tenant"}}},
	})
	require.NoError(t, err)
	fc.fakeController.updateVpcStatusQueue = newTypedRateLimitingQueue[string]("UpdateVpcStatus", nil)
	mock := fc.mockOvnClient.EXPECT()
	// Neither the static nor the policy routes of the VPC may be touched.
	mock.ListLogicalRouterPolicies(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
	mock.LogicalRouterExists(gomock.Any()).Return(true, nil).AnyTimes()
	mock.GetLogicalRouter(gomock.Any(), gomock.Any()).Return(&ovnnb.LogicalRouter{Name: "tenant"}, nil).AnyTimes()
	mock.CreateAddressSet(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	mock.AddressSetUpdateAddress(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	mock.LogicalSwitchExists("old").Return(false, nil)
	mock.RemoveLogicalPatchPort("old-tenant", "tenant-old").Return(nil)

	require.NoError(t, fc.fakeController.handleDeleteSubnet(deleted))
}
