package controller

import (
	"errors"
	"fmt"
	"sort"
	"testing"

	nadv1 "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"
	"github.com/puzpuzpuz/xsync/v4"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/cache"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	ovs "github.com/cloudyfolks-io/fabric/pkg/ovs"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnsb"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

func TestFabricAnnotationsChanged(t *testing.T) {
	tests := []struct {
		name           string
		oldAnnotations map[string]string
		newAnnotations map[string]string
		expected       bool
	}{
		{
			name:           "no annotations",
			oldAnnotations: map[string]string{},
			newAnnotations: map[string]string{},
			expected:       false,
		},
		{
			name:           "fabric annotation added",
			oldAnnotations: map[string]string{},
			newAnnotations: map[string]string{
				util.AllocatedAnnotation: "true",
			},
			expected: true,
		},
		{
			name: "fabric annotation removed",
			oldAnnotations: map[string]string{
				util.AllocatedAnnotation: "true",
			},
			newAnnotations: map[string]string{},
			expected:       true,
		},
		{
			name: "fabric annotation value changed",
			oldAnnotations: map[string]string{
				util.IPAddressAnnotation: "10.0.0.1",
			},
			newAnnotations: map[string]string{
				util.IPAddressAnnotation: "10.0.0.2",
			},
			expected: true,
		},
		{
			name: "fabric annotation unchanged",
			oldAnnotations: map[string]string{
				util.IPAddressAnnotation: "10.0.0.1",
			},
			newAnnotations: map[string]string{
				util.IPAddressAnnotation: "10.0.0.1",
			},
			expected: false,
		},
		{
			name: "non-fabric annotation changed",
			oldAnnotations: map[string]string{
				"other.io/annotation": "value1",
			},
			newAnnotations: map[string]string{
				"other.io/annotation": "value2",
			},
			expected: false,
		},
		{
			name: "mixed annotations, only non-fabric changed",
			oldAnnotations: map[string]string{
				util.IPAddressAnnotation: "10.0.0.1",
				"other.io/annotation":    "value1",
			},
			newAnnotations: map[string]string{
				util.IPAddressAnnotation: "10.0.0.1",
				"other.io/annotation":    "value2",
			},
			expected: false,
		},
		{
			name: "mixed annotations, fabric changed",
			oldAnnotations: map[string]string{
				util.IPAddressAnnotation: "10.0.0.1",
				"other.io/annotation":    "value1",
			},
			newAnnotations: map[string]string{
				util.IPAddressAnnotation: "10.0.0.2",
				"other.io/annotation":    "value2",
			},
			expected: true,
		},
		{
			name: "multiple fabric annotations unchanged",
			oldAnnotations: map[string]string{
				util.IPAddressAnnotation:  "10.0.0.1",
				util.MacAddressAnnotation: "00:11:22:33:44:55",
				util.AllocatedAnnotation:  "true",
			},
			newAnnotations: map[string]string{
				util.IPAddressAnnotation:  "10.0.0.1",
				util.MacAddressAnnotation: "00:11:22:33:44:55",
				util.AllocatedAnnotation:  "true",
			},
			expected: false,
		},
		{
			name: "multiple fabric annotations, one changed",
			oldAnnotations: map[string]string{
				util.IPAddressAnnotation:  "10.0.0.1",
				util.MacAddressAnnotation: "00:11:22:33:44:55",
			},
			newAnnotations: map[string]string{
				util.IPAddressAnnotation:  "10.0.0.1",
				util.MacAddressAnnotation: "00:11:22:33:44:56",
			},
			expected: true,
		},
		{
			name: "provider network annotation changed",
			oldAnnotations: map[string]string{
				fmt.Sprintf(util.ProviderNetworkTemplate, "net1"): "provider1",
			},
			newAnnotations: map[string]string{
				fmt.Sprintf(util.ProviderNetworkTemplate, "net1"): "provider2",
			},
			expected: true,
		},
		{
			name: "annotation with kubernetes.io in value not key",
			oldAnnotations: map[string]string{
				"some.annotation": "value.kubernetes.io",
			},
			newAnnotations: map[string]string{
				"some.annotation": "changed.kubernetes.io",
			},
			expected: false,
		},
		{
			name:           "empty to fabric annotations",
			oldAnnotations: map[string]string{},
			newAnnotations: map[string]string{
				util.IPAddressAnnotation:  "10.0.0.1",
				util.MacAddressAnnotation: "00:11:22:33:44:55",
				util.ChassisAnnotation:    "node1",
			},
			expected: true,
		},
		{
			name: "fabric annotations to empty",
			oldAnnotations: map[string]string{
				util.IPAddressAnnotation:  "10.0.0.1",
				util.MacAddressAnnotation: "00:11:22:33:44:55",
			},
			newAnnotations: map[string]string{},
			expected:       true,
		},
		{
			name: "non-fabric added and removed",
			oldAnnotations: map[string]string{
				util.IPAddressAnnotation: "10.0.0.1",
				"old.annotation":         "value",
			},
			newAnnotations: map[string]string{
				util.IPAddressAnnotation: "10.0.0.1",
				"new.annotation":         "value",
			},
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := fabricAnnotationsChanged(tt.oldAnnotations, tt.newAnnotations)
			if result != tt.expected {
				t.Errorf("fabricAnnotationsChanged() = %v, expected %v", result, tt.expected)
			}
		})
	}
}

func newBFDPortVpc(name string, selector map[string]string) *fabricv1.Vpc {
	return &fabricv1.Vpc{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: fabricv1.VpcSpec{
			BFDPort: &fabricv1.BFDPort{
				Enabled: true,
				IP:      "169.254.0.1/32",
				NodeSelector: &metav1.LabelSelector{
					MatchLabels: selector,
				},
			},
		},
	}
}

func prepareNodeQueueTestController(t *testing.T, vpcs ...*fabricv1.Vpc) *Controller {
	t.Helper()

	fakeCtrl, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Vpcs: vpcs})
	require.NoError(t, err)

	ctrl := fakeCtrl.fakeController
	ctrl.addNodeQueue = newTypedRateLimitingQueue[string]("AddNode", nil)
	ctrl.updateNodeQueue = newTypedRateLimitingQueue[string]("UpdateNode", nil)
	ctrl.deleteNodeQueue = newTypedRateLimitingQueue[string]("DeleteNode", nil)
	ctrl.deletingNodeObjMap = xsync.NewMap[string, *corev1.Node]()
	ctrl.addOrUpdateVpcQueue = newTypedRateLimitingQueue[string]("AddOrUpdateVpc", nil)
	return ctrl
}

func drainVpcQueue(t *testing.T, ctrl *Controller) []string {
	t.Helper()

	keys := make([]string, 0, ctrl.addOrUpdateVpcQueue.Len())
	for ctrl.addOrUpdateVpcQueue.Len() > 0 {
		key, shutdown := ctrl.addOrUpdateVpcQueue.Get()
		require.False(t, shutdown)
		keys = append(keys, key)
		ctrl.addOrUpdateVpcQueue.Done(key)
	}
	sort.Strings(keys)
	return keys
}

func TestEnqueueAddNodeEnqueuesMatchingVpcBFDPort(t *testing.T) {
	ctrl := prepareNodeQueueTestController(t,
		newBFDPortVpc("selected-vpc", map[string]string{"egress": "true"}),
		newBFDPortVpc("unselected-vpc", map[string]string{"egress": "false"}),
	)

	ctrl.enqueueAddNode(&corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "node-a",
			Labels: map[string]string{"egress": "true"},
		},
	})

	require.Equal(t, []string{"selected-vpc"}, drainVpcQueue(t, ctrl))
}

func TestEnqueueUpdateNodeEnqueuesVpcBFDPortOnSelectorMembershipChange(t *testing.T) {
	t.Run("node starts matching selector", func(t *testing.T) {
		ctrl := prepareNodeQueueTestController(t, newBFDPortVpc("selected-vpc", map[string]string{"egress": "true"}))
		oldNode := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a"}}
		newNode := oldNode.DeepCopy()
		newNode.Labels = map[string]string{"egress": "true"}

		ctrl.enqueueUpdateNode(oldNode, newNode)

		require.Zero(t, ctrl.addNodeQueue.Len())
		require.Zero(t, ctrl.updateNodeQueue.Len())
		require.Equal(t, []string{"selected-vpc"}, drainVpcQueue(t, ctrl))
	})

	t.Run("node stops matching selector", func(t *testing.T) {
		ctrl := prepareNodeQueueTestController(t, newBFDPortVpc("selected-vpc", map[string]string{"egress": "true"}))
		oldNode := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name:   "node-a",
				Labels: map[string]string{"egress": "true"},
			},
		}
		newNode := oldNode.DeepCopy()
		newNode.Labels = map[string]string{"egress": "false"}

		ctrl.enqueueUpdateNode(oldNode, newNode)

		require.Zero(t, ctrl.addNodeQueue.Len())
		require.Zero(t, ctrl.updateNodeQueue.Len())
		require.Equal(t, []string{"selected-vpc"}, drainVpcQueue(t, ctrl))
	})

	t.Run("unallocated node unrelated label change does not enqueue node or vpc", func(t *testing.T) {
		ctrl := prepareNodeQueueTestController(t, newBFDPortVpc("selected-vpc", map[string]string{"egress": "true"}))
		oldNode := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name:   "node-a",
				Labels: map[string]string{"role": "worker"},
			},
		}
		newNode := oldNode.DeepCopy()
		newNode.Labels = map[string]string{"role": "gateway"}

		ctrl.enqueueUpdateNode(oldNode, newNode)

		require.Zero(t, ctrl.addNodeQueue.Len())
		require.Zero(t, ctrl.updateNodeQueue.Len())
		require.Empty(t, drainVpcQueue(t, ctrl))
	})

	t.Run("allocated node unrelated label change enqueues update node only", func(t *testing.T) {
		ctrl := prepareNodeQueueTestController(t, newBFDPortVpc("selected-vpc", map[string]string{"egress": "true"}))
		oldNode := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "node-a",
				Labels:      map[string]string{"role": "worker"},
				Annotations: map[string]string{util.AllocatedAnnotation: "true"},
			},
		}
		newNode := oldNode.DeepCopy()
		newNode.Labels = map[string]string{"role": "gateway"}

		ctrl.enqueueUpdateNode(oldNode, newNode)

		require.Zero(t, ctrl.addNodeQueue.Len())
		require.Equal(t, 1, ctrl.updateNodeQueue.Len())
		require.Empty(t, drainVpcQueue(t, ctrl))
	})

	t.Run("matching node readiness change enqueues", func(t *testing.T) {
		ctrl := prepareNodeQueueTestController(t, newBFDPortVpc("selected-vpc", map[string]string{"egress": "true"}))
		oldNode := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name:   "node-a",
				Labels: map[string]string{"egress": "true"},
			},
			Status: corev1.NodeStatus{
				Conditions: []corev1.NodeCondition{
					{Type: corev1.NodeReady, Status: corev1.ConditionFalse},
				},
			},
		}
		newNode := oldNode.DeepCopy()
		newNode.Status.Conditions = []corev1.NodeCondition{
			{Type: corev1.NodeReady, Status: corev1.ConditionTrue},
		}

		ctrl.enqueueUpdateNode(oldNode, newNode)

		require.Equal(t, []string{"selected-vpc"}, drainVpcQueue(t, ctrl))
	})
}

func TestEnqueueDeleteNodeEnqueuesMatchingVpcBFDPort(t *testing.T) {
	ctrl := prepareNodeQueueTestController(t, newBFDPortVpc("selected-vpc", map[string]string{"egress": "true"}))
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "node-a",
			Labels: map[string]string{"egress": "true"},
		},
	}

	ctrl.enqueueDeleteNode(cache.DeletedFinalStateUnknown{Obj: node})

	require.Equal(t, []string{"selected-vpc"}, drainVpcQueue(t, ctrl))
}

func TestCleanDuplicatedChassis(t *testing.T) {
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "test-node"},
	}

	t.Run("single chassis exists, no cleanup needed", func(t *testing.T) {
		fakeCtrl := newFakeController(t)
		ctrl := fakeCtrl.fakeController
		mockSb := fakeCtrl.mockOvnSbClient

		mockSb.EXPECT().GetChassisByHost("test-node").Return(&ovnsb.Chassis{Name: "chassis-1"}, nil)

		err := ctrl.cleanDuplicatedChassis(node)
		require.NoError(t, err)
	})

	t.Run("multiple chassis detected, cleanup succeeds", func(t *testing.T) {
		fakeCtrl := newFakeController(t)
		ctrl := fakeCtrl.fakeController
		mockSb := fakeCtrl.mockOvnSbClient

		mockSb.EXPECT().GetChassisByHost("test-node").Return(nil, ovs.ErrOneNodeMultiChassis)
		mockSb.EXPECT().DeleteChassisByHost("test-node").Return(nil)

		err := ctrl.cleanDuplicatedChassis(node)
		require.NoError(t, err)
	})

	t.Run("multiple chassis detected, cleanup fails", func(t *testing.T) {
		fakeCtrl := newFakeController(t)
		ctrl := fakeCtrl.fakeController
		mockSb := fakeCtrl.mockOvnSbClient

		mockSb.EXPECT().GetChassisByHost("test-node").Return(nil, ovs.ErrOneNodeMultiChassis)
		mockSb.EXPECT().DeleteChassisByHost("test-node").Return(errors.New("delete failed"))

		err := ctrl.cleanDuplicatedChassis(node)
		require.ErrorContains(t, err, "delete failed")
	})

	t.Run("non-multi-chassis error is propagated", func(t *testing.T) {
		fakeCtrl := newFakeController(t)
		ctrl := fakeCtrl.fakeController
		mockSb := fakeCtrl.mockOvnSbClient

		mockSb.EXPECT().GetChassisByHost("test-node").Return(nil, errors.New("connection refused"))

		mockSb.EXPECT().DeleteChassisByHost(gomock.Any()).Times(0)

		err := ctrl.cleanDuplicatedChassis(node)
		require.ErrorContains(t, err, "connection refused")
	})
}

func TestCheckAndUpdateNodePortGroup_EmptyPgName(t *testing.T) {
	initializedNode := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "initialized-node",
			Annotations: map[string]string{
				util.PortNameAnnotation:  "node-initialized-node",
				util.IPAddressAnnotation: "100.64.0.2",
			},
		},
		Status: corev1.NodeStatus{
			Addresses: []corev1.NodeAddress{
				{Type: corev1.NodeInternalIP, Address: "192.168.1.1"},
			},
		},
	}
	uninitializedNode := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "uninitialized-node",
			Annotations: map[string]string{},
		},
	}

	fakeCtrl, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Nodes: []*corev1.Node{initializedNode, uninitializedNode},
	})
	require.NoError(t, err)

	ctrl := fakeCtrl.fakeController
	ctrl.config.EnableNP = false
	mockNb := fakeCtrl.mockOvnClient

	mockNb.EXPECT().PortGroupSetPorts("node.initialized.node", gomock.Any()).Return(nil)
	mockNb.EXPECT().DeleteAcls("node.initialized.node", portGroupKey, "", nil).Return(nil)

	mockNb.EXPECT().PortGroupSetPorts("", gomock.Any()).Times(0)

	err = ctrl.checkAndUpdateNodePortGroup()
	require.NoError(t, err)
}

func TestGetPolicyRouteParams_ClonedExternalIDs(t *testing.T) {
	fakeCtrl := newFakeController(t)
	ctrl := fakeCtrl.fakeController
	mockNb := fakeCtrl.mockOvnClient

	originalExternalIDs := map[string]string{
		"node-1": "10.0.0.1",
		"node-2": "10.0.0.2",
	}

	policy := &ovnnb.LogicalRouterPolicy{
		ExternalIDs: originalExternalIDs,
		Nexthops:    []string{"10.0.0.1", "10.0.0.2"},
	}

	mockNb.EXPECT().
		GetLogicalRouterPolicy(ctrl.config.ClusterRouter, util.GatewayRouterPolicyPriority, "ip4.src == 10.244.0.0/16", true).
		Return([]*ovnnb.LogicalRouterPolicy{policy}, nil)

	_, returnedMap, err := ctrl.getPolicyRouteParams("10.244.0.0/16", util.GatewayRouterPolicyPriority)
	require.NoError(t, err)

	delete(returnedMap, "node-1")

	require.Equal(t, map[string]string{
		"node-1": "10.0.0.1",
		"node-2": "10.0.0.2",
	}, originalExternalIDs)
	require.Contains(t, policy.ExternalIDs, "node-1")
}

func newExternalVpc(name string, enableExternal bool) *fabricv1.Vpc {
	return &fabricv1.Vpc{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       fabricv1.VpcSpec{EnableExternal: enableExternal},
	}
}

func externalGatewayNode(name string, gateway bool) *corev1.Node {
	labels := map[string]string{}
	if gateway {
		labels[util.ExGatewayLabel] = "true"
	}
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Labels:      labels,
			Annotations: map[string]string{util.AllocatedAnnotation: "true"},
		},
	}
}

func TestEnqueueVpcExternalGatewayByNodeChange(t *testing.T) {
	tests := []struct {
		name     string
		old      *corev1.Node
		current  *corev1.Node
		enqueued []string
	}{
		{
			name:     "label added",
			old:      externalGatewayNode("node-a", false),
			current:  externalGatewayNode("node-a", true),
			enqueued: []string{"external-vpc"},
		},
		{
			name:     "label removed",
			old:      externalGatewayNode("node-a", true),
			current:  externalGatewayNode("node-a", false),
			enqueued: []string{"external-vpc"},
		},
		{
			name:     "node deleted",
			old:      externalGatewayNode("node-a", true),
			current:  nil,
			enqueued: []string{"external-vpc"},
		},
		{
			name:     "unrelated node",
			old:      externalGatewayNode("node-a", false),
			current:  externalGatewayNode("node-a", false),
			enqueued: []string{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := prepareNodeQueueTestController(t,
				newExternalVpc("external-vpc", true),
				newExternalVpc("internal-vpc", false),
			)
			ctrl.enqueueVpcExternalGatewayByNodeChange(tt.old, tt.current)
			require.Equal(t, tt.enqueued, drainVpcQueue(t, ctrl))
		})
	}
}

func TestEnqueueDeleteNodeEnqueuesExternalVpc(t *testing.T) {
	ctrl := prepareNodeQueueTestController(t, newExternalVpc("external-vpc", true))
	ctrl.enqueueDeleteNode(externalGatewayNode("node-a", true))
	require.Equal(t, []string{"external-vpc"}, drainVpcQueue(t, ctrl))
}

func TestFetchPodsOnNodeSkipsSecondaryPortsOutsideClusterRouter(t *testing.T) {
	const (
		nodeName = "node-a"
		provider = "vpc.kube-system." + util.OvnProvider
	)

	newPod := func(name, secondaryRouter string) *corev1.Pod {
		annotations := map[string]string{
			nadv1.NetworkAttachmentAnnot: "kube-system/vpc",

			fmt.Sprintf(util.AllocatedAnnotationTemplate, util.OvnProvider):     "true",
			fmt.Sprintf(util.LogicalSwitchAnnotationTemplate, util.OvnProvider): util.DefaultSubnet,
			fmt.Sprintf(util.LogicalRouterAnnotationTemplate, util.OvnProvider): util.DefaultVpc,

			fmt.Sprintf(util.AllocatedAnnotationTemplate, provider):     "true",
			fmt.Sprintf(util.LogicalSwitchAnnotationTemplate, provider): "customer",
		}
		if secondaryRouter != "" {
			annotations[fmt.Sprintf(util.LogicalRouterAnnotationTemplate, provider)] = secondaryRouter
		}
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: metav1.NamespaceDefault, Annotations: annotations},
			Spec:       corev1.PodSpec{NodeName: nodeName},
			Status:     corev1.PodStatus{Phase: corev1.PodRunning},
		}
	}
	plainPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "plain", Namespace: metav1.NamespaceDefault,
			Annotations: map[string]string{
				fmt.Sprintf(util.AllocatedAnnotationTemplate, util.OvnProvider):     "true",
				fmt.Sprintf(util.LogicalSwitchAnnotationTemplate, util.OvnProvider): util.DefaultSubnet,
				fmt.Sprintf(util.LogicalRouterAnnotationTemplate, util.OvnProvider): util.DefaultVpc,
			},
		},
		Spec:   corev1.PodSpec{NodeName: nodeName},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}

	// The primary NIC is in a custom VPC, the secondary one in the default VPC.
	customPrimary := newPod("custom-primary", util.DefaultVpc)
	customPrimary.Annotations[fmt.Sprintf(util.LogicalSwitchAnnotationTemplate, util.OvnProvider)] = "customer"
	customPrimary.Annotations[fmt.Sprintf(util.LogicalRouterAnnotationTemplate, util.OvnProvider)] = "tenant-vpc"
	customPrimary.Annotations[fmt.Sprintf(util.LogicalSwitchAnnotationTemplate, provider)] = util.DefaultSubnet

	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Pods: []*corev1.Pod{
			plainPod,
			newPod("tenant", "tenant-vpc"),
			newPod("same-router", util.DefaultVpc),
			newPod("no-router", ""),
			customPrimary,
		},
		NetworkAttachments: []*nadv1.NetworkAttachmentDefinition{{
			ObjectMeta: metav1.ObjectMeta{Name: "vpc", Namespace: "kube-system"},
			Spec: nadv1.NetworkAttachmentDefinitionSpec{
				Config: `{"cniVersion": "0.3.1", "name": "vpc", "type": "fabric", "provider": "` + provider + `"}`,
			},
		}},
		Subnets: []*fabricv1.Subnet{
			{
				ObjectMeta: metav1.ObjectMeta{Name: util.DefaultSubnet},
				Spec:       fabricv1.SubnetSpec{CIDRBlock: "10.244.0.0/24", Vpc: util.DefaultVpc, Provider: util.OvnProvider},
			},
			{
				ObjectMeta: metav1.ObjectMeta{Name: "customer"},
				Spec:       fabricv1.SubnetSpec{CIDRBlock: "192.168.1.0/24", Vpc: "tenant-vpc", Provider: util.OvnProvider},
			},
		},
	})
	require.NoError(t, err)

	ports, err := fc.fakeController.fetchPodsOnNode(nodeName)
	require.NoError(t, err)

	port := func(pod, provider string) string {
		return ovs.PodNameToPortName(pod, metav1.NamespaceDefault, provider)
	}
	require.ElementsMatch(t, []string{
		port("plain", util.OvnProvider),
		port("tenant", util.OvnProvider),
		port("same-router", util.OvnProvider),
		port("same-router", provider),
		port("no-router", util.OvnProvider),
		port("no-router", provider),
		port("custom-primary", provider),
	}, ports)
}

func TestFetchPodsOnNodeKeepsThePortsOfAPodWhoseNetworksCannotBeResolved(t *testing.T) {
	const provider = "gone.default." + util.OvnProvider
	const custom = "custom.default." + util.OvnProvider
	newPod := func(name string, routers map[string]string) *corev1.Pod {
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: metav1.NamespaceDefault, Annotations: map[string]string{
				util.LogicalSwitchAnnotation: util.DefaultSubnet,
			}},
			Spec:   corev1.PodSpec{NodeName: "node-a"},
			Status: corev1.PodStatus{Phase: corev1.PodRunning},
		}
		for provider, router := range routers {
			pod.Annotations[fmt.Sprintf(util.AllocatedAnnotationTemplate, provider)] = "true"
			pod.Annotations[fmt.Sprintf(util.LogicalRouterAnnotationTemplate, provider)] = router
		}
		return pod
	}
	broken := newPod("broken", map[string]string{util.OvnProvider: util.DefaultVpc, provider: util.DefaultVpc, custom: "tenant", "macvlan.default": ""})
	// this attachment no longer exists
	broken.Annotations[nadv1.NetworkAttachmentAnnot] = "default/gone"
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Pods: []*corev1.Pod{broken, newPod("healthy", map[string]string{util.OvnProvider: util.DefaultVpc})},
		Subnets: []*fabricv1.Subnet{{
			ObjectMeta: metav1.ObjectMeta{Name: util.DefaultSubnet},
			Spec:       fabricv1.SubnetSpec{Provider: util.OvnProvider, Vpc: util.DefaultVpc},
		}},
	})
	require.NoError(t, err)

	ports, err := fc.fakeController.fetchPodsOnNode("node-a")
	require.NoError(t, err)
	require.ElementsMatch(t, []string{
		"healthy.default",
		"broken.default",
		ovs.PodNameToPortName("broken", metav1.NamespaceDefault, provider),
	}, ports)
}
