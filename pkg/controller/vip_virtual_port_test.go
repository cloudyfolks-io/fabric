package controller

import (
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/cache"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	fabriclister "github.com/cloudyfolks-io/fabric/pkg/client/listers/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

func TestDualStackVipHasOneVirtualPortPerAddressOnTheParentNode(t *testing.T) {
	vip := &fabricv1.Vip{
		ObjectMeta: metav1.ObjectMeta{Name: "ha"},
		Spec:       fabricv1.VipSpec{Namespace: "default", Subnet: util.DefaultSubnet, Selector: []string{"app: x"}},
		Status:     fabricv1.VipStatus{V4ip: "10.16.0.9", V6ip: "fd00::9", Mac: "02:00:00:00:00:09"},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "a", Namespace: "default", Labels: map[string]string{"app": "x"},
			Annotations: map[string]string{util.AAPsAnnotation: "ha", util.LogicalSwitchAnnotation: util.DefaultSubnet},
		},
		Spec: corev1.PodSpec{NodeName: "node-a"},
	}
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Pods: []*corev1.Pod{pod},
		Subnets: []*fabricv1.Subnet{{
			ObjectMeta: metav1.ObjectMeta{Name: util.DefaultSubnet},
			Spec:       fabricv1.SubnetSpec{Provider: util.OvnProvider, Vpc: util.DefaultVpc, GatewayType: fabricv1.GWDistributedType},
		}},
	})
	require.NoError(t, err)
	c := fc.fakeController
	c.virtualIpsLister = newVipLister(t, vip)
	c.updatePodSecurityQueue = newTypedRateLimitingQueue[string]("UpdatePodSecurity", nil)
	t.Cleanup(c.updatePodSecurityQueue.ShutDown)

	mock := fc.mockOvnClient.EXPECT()
	mock.ListPortGroups(map[string]string{"subnet": util.DefaultSubnet, "node": "", networkPolicyKey: ""}).Return([]ovnnb.PortGroup{
		{Name: "pg-a", ExternalIDs: map[string]string{"node": "node-a"}},
		{Name: "pg-b", ExternalIDs: map[string]string{"node": "node-b"}},
	}, nil)
	for name, ip := range map[string]string{"ha": "10.16.0.9", "vip:ha:ipv6": "fd00::9"} {
		mock.CreateVirtualLogicalSwitchPort(name, util.DefaultSubnet, ip).Return(nil)
		mock.SetVirtualLogicalSwitchPortVirtualParents(name, "a.default").Return(nil)
		mock.SetVirtualLogicalSwitchPortAddresses(name, "02:00:00:00:00:09 "+ip).Return(nil)
		mock.PortGroupAddPorts("pg-a", name).Return(nil)
		mock.RemovePortFromPortGroups(name, "pg-b").Return(nil)
	}

	require.NoError(t, c.handleUpdateVirtualParents("ha"))
}

func TestVipStatusAndRestartQueueTheVirtualPorts(t *testing.T) {
	fc, err := newFakeControllerWithOptions(t, nil)
	require.NoError(t, err)
	c := fc.fakeController
	c.updateVirtualParentsQueue = newTypedRateLimitingQueue[string]("UpdateVirtualParents", nil)
	t.Cleanup(c.updateVirtualParentsQueue.ShutDown)
	pending := &fabricv1.Vip{ObjectMeta: metav1.ObjectMeta{Name: "ha"}, Spec: fabricv1.VipSpec{Namespace: "default"}}
	allocated := pending.DeepCopy()
	allocated.Status = fabricv1.VipStatus{V4ip: "10.16.0.9", Mac: "02:00:00:00:00:09"}
	drain := func() string {
		require.Equal(t, 1, c.updateVirtualParentsQueue.Len())
		key, _ := c.updateVirtualParentsQueue.Get()
		c.updateVirtualParentsQueue.Done(key)
		return key
	}

	c.enqueueUpdateVirtualIP(pending, allocated)
	require.Equal(t, "ha", drain())

	c.virtualIpsLister = newVipLister(t, allocated)
	require.NoError(t, c.handleAddVirtualIP("ha"))
	require.Equal(t, "ha", drain())
}

func newVipLister(t *testing.T, vips ...*fabricv1.Vip) fabriclister.VipLister {
	t.Helper()
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	for _, vip := range vips {
		require.NoError(t, indexer.Add(vip))
	}
	return fabriclister.NewVipLister(indexer)
}

func TestADeletingVipGetsNoVirtualPorts(t *testing.T) {
	fc, err := newFakeControllerWithOptions(t, nil)
	require.NoError(t, err)
	now := metav1.Now()
	fc.fakeController.virtualIpsLister = newVipLister(t, &fabricv1.Vip{
		ObjectMeta: metav1.ObjectMeta{Name: "ha", DeletionTimestamp: &now},
		Spec:       fabricv1.VipSpec{Namespace: "default", Subnet: util.DefaultSubnet},
		Status:     fabricv1.VipStatus{V4ip: "10.16.0.9", Mac: "02:00:00:00:00:09"},
	})

	require.NoError(t, fc.fakeController.handleUpdateVirtualParents("ha"))
}

func TestAFinishedPodIsNoVirtualParent(t *testing.T) {
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Pods: []*corev1.Pod{{
			ObjectMeta: metav1.ObjectMeta{
				Name: "done", Namespace: "default", Labels: map[string]string{"app": "x"},
				Annotations: map[string]string{util.AAPsAnnotation: "ha", util.LogicalSwitchAnnotation: util.DefaultSubnet},
			},
			Spec:   corev1.PodSpec{NodeName: "node-a", RestartPolicy: corev1.RestartPolicyNever},
			Status: corev1.PodStatus{Phase: corev1.PodSucceeded},
		}},
		Subnets: []*fabricv1.Subnet{{
			ObjectMeta: metav1.ObjectMeta{Name: util.DefaultSubnet},
			Spec:       fabricv1.SubnetSpec{Provider: util.OvnProvider, Vpc: util.DefaultVpc},
		}},
	})
	require.NoError(t, err)
	c := fc.fakeController
	c.virtualIpsLister = newVipLister(t, &fabricv1.Vip{
		ObjectMeta: metav1.ObjectMeta{Name: "ha"},
		Spec:       fabricv1.VipSpec{Namespace: "default", Subnet: util.DefaultSubnet, Selector: []string{"app: x"}},
		Status:     fabricv1.VipStatus{V4ip: "10.16.0.9"},
	})
	c.updatePodSecurityQueue = newTypedRateLimitingQueue[string]("UpdatePodSecurity", nil)
	t.Cleanup(c.updatePodSecurityQueue.ShutDown)
	mock := fc.mockOvnClient.EXPECT()
	mock.CreateVirtualLogicalSwitchPort("ha", util.DefaultSubnet, "10.16.0.9").Return(nil)
	mock.SetVirtualLogicalSwitchPortVirtualParents("ha", "").Return(nil)

	require.NoError(t, c.handleUpdateVirtualParents("ha"))
}
