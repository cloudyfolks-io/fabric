package controller

import (
	"testing"

	"github.com/scylladb/go-set/strset"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/ovs"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

func TestMarkAndCleanLSP_ReleasesOnlyTheDeletedNic(t *testing.T) {
	const podKey, orphan, other = "default/vm", "vm.default.net1.default.ovn", "vm.default"
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{IPs: []*fabricv1.IP{{
		ObjectMeta: metav1.ObjectMeta{Name: orphan},
		Spec:       fabricv1.IPSpec{Subnet: "subnet-a"},
	}}})
	require.NoError(t, err)
	c := fc.fakeController
	require.NoError(t, c.ipam.AddOrUpdateSubnet("subnet-a", "10.0.0.0/24", "10.0.0.1", nil))
	for nic, ip := range map[string]string{orphan: "10.0.0.11", other: "10.0.0.12"} {
		_, _, _, err = c.ipam.GetStaticAddress(podKey, nic, ip, nil, "subnet-a", true)
		require.NoError(t, err)
	}
	lastNoPodLSP = strset.New(orphan)
	t.Cleanup(func() { lastNoPodLSP = strset.New() })
	fc.mockOvnClient.EXPECT().ListNormalLogicalSwitchPorts(false, nil).Return([]ovnnb.LogicalSwitchPort{{Name: orphan, ExternalIDs: map[string]string{"pod": podKey}}}, nil)
	fc.mockOvnClient.EXPECT().DeleteLogicalSwitchPort(orphan).Return(nil)

	require.NoError(t, c.markAndCleanLSP())

	addresses := c.ipam.GetPodAddress(podKey)
	require.Len(t, addresses, 1)
	require.Equal(t, "10.0.0.12", addresses[0].IP)
}

func TestMarkAndCleanLSP_EnqueuesANodeWhoseLSPIsMissing(t *testing.T) {
	allocated := func(name string) *corev1.Node {
		return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Annotations: map[string]string{util.AllocatedAnnotation: "true"}}}
	}
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Nodes: []*corev1.Node{
		allocated("lost"), allocated("present"), {ObjectMeta: metav1.ObjectMeta{Name: "joining"}},
	}})
	require.NoError(t, err)
	c := fc.fakeController
	c.addNodeQueue = newTypedRateLimitingQueue[string]("AddNode", nil)
	t.Cleanup(c.addNodeQueue.ShutDown)
	fc.mockOvnClient.EXPECT().ListNormalLogicalSwitchPorts(false, nil).Return([]ovnnb.LogicalSwitchPort{{Name: util.NodeLspName("present")}}, nil)

	require.NoError(t, c.markAndCleanLSP())

	require.Equal(t, 1, c.addNodeQueue.Len())
	key, _ := c.addNodeQueue.Get()
	require.Equal(t, "lost", key)
}

func TestHandleDeletePod_ReleasesAllocationWithoutIPCR(t *testing.T) {
	pod, subnet := podEventFixture()
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Pods: []*corev1.Pod{pod}, Subnets: []*fabricv1.Subnet{subnet}})
	require.NoError(t, err)
	c := fc.fakeController
	portName := ovs.PodNameToPortName(pod.Name, pod.Namespace, util.OvnProvider)
	require.NoError(t, c.ipam.AddOrUpdateSubnet(subnet.Name, subnet.Spec.CIDRBlock, subnet.Spec.Gateway, nil))
	_, _, _, err = c.ipam.GetStaticAddress("default/test-pod", portName, "10.0.0.11", nil, subnet.Name, true)
	require.NoError(t, err)
	fc.mockOvnClient.EXPECT().ListNormalLogicalSwitchPorts(true, map[string]string{"pod": "default/test-pod"}).Return(nil, nil)
	storeDeletingPod(c, pod)

	require.NoError(t, c.handleDeletePod("default/test-pod"))

	require.Empty(t, c.ipam.GetPodAddress("default/test-pod"))
}
