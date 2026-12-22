package controller

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

func TestDeletingDnatVipsRemovesTheEmptyLoadBalancer(t *testing.T) {
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Vpcs: []*fabricv1.Vpc{{ObjectMeta: metav1.ObjectMeta{Name: "tenant"}}},
	})
	require.NoError(t, err)
	c := fc.fakeController
	mock := fc.mockOvnClient.EXPECT()
	mock.LoadBalancerExists("web").Return(true, nil)
	mock.LogicalRouterExists("tenant").Return(true, nil)
	mock.LoadBalancerDeleteVip("web", "192.0.2.1:80", true).Return(nil)
	mock.LogicalRouterUpdateLoadBalancers("tenant", gomock.Any(), "web").Return(nil)

	row := func(vendor string, vips map[string]string) *ovnnb.LoadBalancer {
		return &ovnnb.LoadBalancer{Name: "web", Vips: vips, ExternalIDs: map[string]string{"vendor": vendor}}
	}
	mock.DeleteLoadBalancers(gomock.Any()).DoAndReturn(func(filter func(*ovnnb.LoadBalancer) bool) error {
		require.True(t, filter(row(util.VendorTag, nil)))
		require.False(t, filter(row(util.VendorTag, map[string]string{"192.0.2.2:80": "10.0.0.2:80"})))
		require.False(t, filter(row("other", nil)))
		return nil
	})

	require.NoError(t, c.delOvnDnatVips(&fabricv1.OvnDnatRule{
		ObjectMeta: metav1.ObjectMeta{Name: "web"},
		Status:     fabricv1.OvnDnatRuleStatus{Vpc: "tenant", V4Eip: "192.0.2.1", ExternalPort: "80"},
	}))

	// the load balancer of a VPC is never a leftover, even under a rule's name
	require.NoError(t, c.deleteEmptyDnatLoadBalancer(c.GenVpcLoadBalancer("tenant").TCPLoadBalancer))
}
