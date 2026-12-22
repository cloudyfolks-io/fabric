package controller

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	kubevirtv1 "kubevirt.io/api/core/v1"
	"kubevirt.io/client-go/kubecli"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/ovs"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

// standaloneVMIKubevirt serves a running VMI "test-vm" that has no VirtualMachine.
func standaloneVMIKubevirt(t *testing.T) kubecli.KubevirtClient {
	t.Helper()
	mockCtrl := gomock.NewController(t)
	mockVMIs := kubecli.NewMockVirtualMachineInstanceInterface(mockCtrl)
	mockVMs := kubecli.NewMockVirtualMachineInterface(mockCtrl)
	mockKubevirt := kubecli.NewMockKubevirtClient(mockCtrl)
	mockKubevirt.EXPECT().VirtualMachineInstance(metav1.NamespaceDefault).Return(mockVMIs).AnyTimes()
	mockKubevirt.EXPECT().VirtualMachine(metav1.NamespaceDefault).Return(mockVMs).AnyTimes()
	mockVMIs.EXPECT().Get(gomock.Any(), "test-vm", gomock.Any()).Return(&kubevirtv1.VirtualMachineInstance{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{util.LogicalSwitchAnnotation: "subnet-a"}}}, nil).AnyTimes()
	mockVMs.EXPECT().Get(gomock.Any(), "test-vm", gomock.Any()).
		Return(nil, k8serrors.NewNotFound(schema.GroupResource{Resource: "virtualmachines"}, "test-vm")).AnyTimes()
	return mockKubevirt
}

func TestHandleDeletePod_KeepsPortOfStandaloneVMI(t *testing.T) {
	pod, subnet := podEventFixture()
	now := metav1.Now()
	pod.DeletionTimestamp = &now
	pod.OwnerReferences = []metav1.OwnerReference{{APIVersion: kubevirtv1.SchemeGroupVersion.String(), Kind: util.KindVirtualMachineInstance, Name: "test-vm"}}
	portName := ovs.PodNameToPortName("test-vm", pod.Namespace, util.OvnProvider)
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Pods: []*corev1.Pod{pod}, Subnets: []*fabricv1.Subnet{subnet},
		IPs: []*fabricv1.IP{{ObjectMeta: metav1.ObjectMeta{Name: portName}, Spec: fabricv1.IPSpec{PodName: "test-vm", Namespace: pod.Namespace, Subnet: subnet.Name}}},
	})
	require.NoError(t, err)
	c := fc.fakeController
	c.config.EnableKeepVMIP = true
	c.config.KubevirtClient = standaloneVMIKubevirt(t)
	fc.mockOvnClient.EXPECT().ListNormalLogicalSwitchPorts(true, map[string]string{"pod": "default/test-vm"}).Return([]ovnnb.LogicalSwitchPort{{Name: portName}}, nil)
	fc.mockOvnClient.EXPECT().CleanLogicalSwitchPortMigrateOptions(portName).Return(nil)
	fc.mockOvnClient.EXPECT().RemovePortFromPortGroups(portName).Return(nil)
	storeDeletingPod(c, pod)

	require.NoError(t, c.handleDeletePod("default/test-pod"))

	_, err = c.config.FabricClient.FabricV1().IPs().Get(t.Context(), portName, metav1.GetOptions{})
	require.NoError(t, err)
}

func TestCheckIPOwnerExists_StandaloneVMI(t *testing.T) {
	fc := newFakeController(t)
	c := fc.fakeController
	require.NoError(t, c.ipam.AddOrUpdateSubnet("subnet-a", "10.0.0.0/24", "10.0.0.1", nil))
	c.config.KubevirtClient = standaloneVMIKubevirt(t)

	exists, err := c.checkIPOwnerExists(&fabricv1.IP{Spec: fabricv1.IPSpec{
		PodName: "test-vm", Namespace: metav1.NamespaceDefault, Subnet: "subnet-a", PodType: util.KindVirtualMachine,
	}})

	require.NoError(t, err)
	require.True(t, exists)
}
