package controller

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	fabricfake "github.com/cloudyfolks-io/fabric/pkg/client/clientset/versioned/fake"
	"github.com/cloudyfolks-io/fabric/pkg/internal"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

const hangingSubnet = "tenant-subnet"

// The state found on a live cluster: a terminating subnet whose only user is a probe VIP from
// before the user annotation.
func hangingSubnetFixture(t *testing.T, mutate func(*fabricv1.Vip), ips ...*fabricv1.IP) (*fakeController, *fabricv1.Vip, *[]metav1.DeleteOptions) {
	t.Helper()
	now := metav1.Now()
	subnet := &fabricv1.Subnet{
		ObjectMeta: metav1.ObjectMeta{Name: hangingSubnet, DeletionTimestamp: &now, Finalizers: []string{util.FabricControllerFinalizer}},
		Spec:       fabricv1.SubnetSpec{Vpc: "tenant", CIDRBlock: "10.0.0.0/24", Protocol: fabricv1.ProtocolIPv4},
		Status:     fabricv1.SubnetStatus{V4UsingIPs: internal.NewBigInt(1), V4UsingIPRange: "10.0.0.10"},
	}
	vip := &fabricv1.Vip{
		ObjectMeta: metav1.ObjectMeta{
			Name: hangingSubnet, UID: "vip-uid", ResourceVersion: "7",
			Labels:     map[string]string{util.SubnetNameLabel: hangingSubnet, util.IPReservedLabel: ""},
			Finalizers: []string{util.FabricControllerFinalizer},
		},
		Spec:   fabricv1.VipSpec{Subnet: hangingSubnet},
		Status: fabricv1.VipStatus{V4ip: "10.0.0.10", Mac: "02:00:00:00:00:10"},
	}
	mutate(vip)
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Subnets: []*fabricv1.Subnet{subnet}, IPs: ips})
	require.NoError(t, err)
	c := fc.fakeController
	c.virtualIpsLister = newVipLister(t, vip)
	client := c.config.FabricClient.(*fabricfake.Clientset)
	_, err = client.FabricV1().Vips().Create(context.Background(), vip, metav1.CreateOptions{})
	require.NoError(t, err)

	// the fake client ignores finalizers, so only record what a delete asks for
	deletes := &[]metav1.DeleteOptions{}
	client.PrependReactor("delete", "vips", func(action k8stesting.Action) (bool, runtime.Object, error) {
		*deletes = append(*deletes, action.(k8stesting.DeleteActionImpl).DeleteOptions)
		return true, nil, nil
	})
	return fc, vip, deletes
}

func TestDeletingSubnetRemovesItsUnmarkedProbeVIP(t *testing.T) {
	ctx := context.Background()
	fc, vip, deletes := hangingSubnetFixture(t, func(*fabricv1.Vip) {})
	c := fc.fakeController
	mock := fc.mockOvnClient.EXPECT()
	mock.ListLoadBalancerHealthChecks(gomock.Any()).Return(nil, nil)

	require.NoError(t, c.handleAddOrUpdateSubnet(hangingSubnet))
	require.Len(t, *deletes, 1)
	require.Equal(t, vip.UID, *(*deletes)[0].Preconditions.UID)
	require.Equal(t, vip.ResourceVersion, *(*deletes)[0].Preconditions.ResourceVersion)

	// the VIP's own delete handler releases the address and the finalizer
	terminating := vip.DeepCopy()
	terminating.DeletionTimestamp = new(metav1.Now())
	_, err := c.config.FabricClient.FabricV1().Vips().Update(ctx, terminating, metav1.UpdateOptions{})
	require.NoError(t, err)
	c.virtualIpsLister = newVipLister(t, terminating)
	mock.DeleteLogicalSwitchPort(gomock.Any()).Return(nil).Times(2)
	require.NoError(t, c.handleUpdateVirtualIP(hangingSubnet))
	released, err := c.config.FabricClient.FabricV1().Vips().Get(ctx, hangingSubnet, metav1.GetOptions{})
	if !k8serrors.IsNotFound(err) {
		require.NoError(t, err)
		require.Empty(t, released.Finalizers)
	}

	// then the usage drops and the subnet finishes
	c.virtualIpsLister = newVipLister(t)
	require.NoError(t, c.handleUpdateSubnetStatus(hangingSubnet))
	current, err := c.config.FabricClient.FabricV1().Subnets().Get(ctx, hangingSubnet, metav1.GetOptions{})
	require.NoError(t, err)
	require.True(t, current.Status.V4UsingIPs.EqualInt64(0))
	require.NoError(t, fc.fakeInformers.subnetInformer.Informer().GetStore().Update(current))
	require.NoError(t, c.handleAddOrUpdateSubnet(hangingSubnet))
	current, err = c.config.FabricClient.FabricV1().Subnets().Get(ctx, hangingSubnet, metav1.GetOptions{})
	require.NoError(t, err)
	require.Empty(t, current.Finalizers)
}

func TestDeletingSubnetKeepsVipsThatAreNotProbeVIPs(t *testing.T) {
	for name, mutate := range map[string]func(*fabricv1.Vip){
		"namespace":         func(vip *fabricv1.Vip) { vip.Spec.Namespace = "default" },
		"type":              func(vip *fabricv1.Vip) { vip.Spec.Type = util.SwitchLBRuleVip },
		"other name":        func(vip *fabricv1.Vip) { vip.Name = "reserved" },
		"selector":          func(vip *fabricv1.Vip) { vip.Spec.Selector = []string{"app: x"} },
		"reserved by a pod": func(vip *fabricv1.Vip) { vip.Labels[util.IPReservedLabel] = "web.default" },
	} {
		t.Run(name, func(t *testing.T) {
			fc, _, deletes := hangingSubnetFixture(t, mutate)
			require.NoError(t, fc.fakeController.handleAddOrUpdateSubnet(hangingSubnet))
			require.Empty(t, *deletes)
		})
	}

	t.Run("a workload is the one user and the VIP is not counted", func(t *testing.T) {
		fc, _, deletes := hangingSubnetFixture(t, func(vip *fabricv1.Vip) { delete(vip.Labels, util.IPReservedLabel) },
			&fabricv1.IP{ObjectMeta: metav1.ObjectMeta{Name: "web.default"}, Spec: fabricv1.IPSpec{Subnet: hangingSubnet}})
		require.NoError(t, fc.fakeController.handleAddOrUpdateSubnet(hangingSubnet))
		require.Empty(t, *deletes)
	})

	t.Run("a health check still refers to the subnet", func(t *testing.T) {
		fc, _, deletes := hangingSubnetFixture(t, func(*fabricv1.Vip) {})
		c := fc.fakeController
		c.addOrUpdateSubnetQueue = newTypedRateLimitingQueue[string]("AddSubnet", nil)
		t.Cleanup(c.addOrUpdateSubnetQueue.ShutDown)
		fc.mockOvnClient.EXPECT().ListLoadBalancerHealthChecks(gomock.Any()).
			DoAndReturn(func(filter func(*ovnnb.LoadBalancerHealthCheck) bool) ([]ovnnb.LoadBalancerHealthCheck, error) {
				check := ovnnb.LoadBalancerHealthCheck{ExternalIDs: map[string]string{util.SwitchLBRuleSubnet: hangingSubnet}}
				require.True(t, filter(&check))
				return []ovnnb.LoadBalancerHealthCheck{check}, nil
			})

		require.NoError(t, c.handleAddOrUpdateSubnet(hangingSubnet))
		require.Empty(t, *deletes)
	})
}
