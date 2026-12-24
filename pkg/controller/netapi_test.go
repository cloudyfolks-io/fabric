package controller

import (
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

// No controller of the network API is built, so starting it must not reach the API server.
func TestStartNetworkAPIWithoutControllers(t *testing.T) {
	c := newFakeController(t).fakeController
	c.config.KubeRestConfig = &rest.Config{Host: "http://127.0.0.1:1"}
	require.NoError(t, c.startNetworkAPI(t.Context()))
	require.NotNil(t, c.publicAPI.reader)
	require.NoError(t, c.restoreNetworkClaims(t.Context()))
}

func TestNetworkConfig(t *testing.T) {
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: netapi.ConfigMapNamespace, Name: netapi.ConfigMapName},
		Data:       map[string]string{netapi.ConfigDryRun: "maybe"},
	}
	c := fake.NewClientBuilder().WithScheme(clientgoscheme.Scheme).Build()
	config := networkConfig(t.Context(), c)
	require.Equal(t, netapi.DefaultConfig(), config())

	config = networkConfig(t.Context(), c)
	require.NoError(t, c.Create(t.Context(), cm))
	require.True(t, config().DryRun, "writers must only report while the configuration was never readable")

	cm.Data = map[string]string{netapi.ConfigVRFRange: "2000-3000"}
	require.NoError(t, c.Update(t.Context(), cm))
	require.EqualValues(t, 2000, config().VRFFirst)

	cm.Data = map[string]string{netapi.ConfigVRFRange: "x"}
	require.NoError(t, c.Update(t.Context(), cm))
	require.EqualValues(t, 2000, config().VRFFirst)
	require.False(t, config().DryRun)
}

func TestPodHooksLeaveEngineNamesAlone(t *testing.T) {
	c := &Controller{}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
		"fabric.cloudyfolks.io/security_groups": "a, b",
	}}}

	name, err := c.subnetRecordName(pod, util.DefaultSubnet)
	require.NoError(t, err)
	require.Equal(t, util.DefaultSubnet, name)
	_, err = c.subnetRecordName(pod, "ns/s")
	require.ErrorIs(t, err, netapi.ErrNotBuilt)

	groups, err := c.securityGroupRecords(pod, util.OvnProvider)
	require.NoError(t, err)
	require.Equal(t, podSecurityGroups(pod, util.OvnProvider), groups)

	admitted, err := c.admitPodNet(pod, &fabricNet{Subnet: &fabricv1.Subnet{}})
	require.NoError(t, err)
	require.Empty(t, admitted)
	_, err = c.admitPodNet(pod, &fabricNet{Subnet: &fabricv1.Subnet{ObjectMeta: metav1.ObjectMeta{
		Labels: map[string]string{netv1.LabelOwnerUID: "u"},
	}}})
	require.ErrorIs(t, err, netapi.ErrNotBuilt)
}

func TestRefusedPodHoldsNoAddress(t *testing.T) {
	subnet := &fabricv1.Subnet{
		ObjectMeta: metav1.ObjectMeta{Name: "subnet-a", Labels: map[string]string{netv1.LabelOwnerUID: "u"}},
		Spec: fabricv1.SubnetSpec{
			CIDRBlock: "10.0.0.0/24", Gateway: "10.0.0.1", ExcludeIps: []string{"10.0.0.1"},
			Protocol: fabricv1.ProtocolIPv4, Provider: util.OvnProvider,
		},
	}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: metav1.NamespaceDefault, Annotations: map[string]string{
		util.LogicalSwitchAnnotation: subnet.Name,
	}}}
	fake, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Subnets: []*fabricv1.Subnet{subnet}, Pods: []*corev1.Pod{pod},
	})
	require.NoError(t, err)
	c := fake.fakeController
	fake.mockOvnClient.EXPECT().ListLogicalSwitchPorts(true, gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
	require.NoError(t, c.ipam.AddOrUpdateSubnet(subnet.Name, subnet.Spec.CIDRBlock, subnet.Spec.Gateway, subnet.Spec.ExcludeIps))

	_, err = c.reconcileAllocateSubnets(pod, []*fabricNet{{Type: providerTypeOriginal, ProviderName: util.OvnProvider, Subnet: subnet}})
	require.ErrorIs(t, err, netapi.ErrNotBuilt)
	require.Empty(t, c.ipam.GetPodAddress("default/p"))
}

// The Subnet controller is the one writer of NetworkAttachmentDefinitions.
func TestControllerMayWriteNetworkAttachments(t *testing.T) {
	for _, file := range []string{"../../charts/fabric/templates/rbac/ovn-CR.yaml", "../../dist/images/install.sh"} {
		content, err := os.ReadFile(file)
		require.NoError(t, err)
		_, rule, found := strings.Cut(string(content), "- network-attachment-definitions\n")
		require.True(t, found, file)
		rule, _, _ = strings.Cut(rule, "- apiGroups")
		require.Equal(t, []string{"verbs:", "-", "get", "-", "list", "-", "watch", "-", "create", "-", "update", "-", "patch", "-", "delete"}, strings.Fields(rule), file)
	}
}
