package controller

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/ovs"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

// startTenants gives the controller the public API, in which the namespace has a Network.
func startTenants(t *testing.T, c *Controller, namespace string) {
	t.Helper()
	scheme, err := netapi.NewScheme()
	require.NoError(t, err)
	reader := ctrlfake.NewClientBuilder().WithScheme(scheme).
		WithObjects(&netv1.Network{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "n"}}).Build()
	c.publicAPI = publicAPI{reader: reader, config: netapi.DefaultConfig}
}

func TestRestrictedPodAddsNoAddressAndNoUnknownToItsPort(t *testing.T) {
	pod, subnet := podEventFixture()
	pod.Annotations[fmt.Sprintf(util.PortVipAnnotationTemplate, util.OvnProvider)] = "10.0.0.1"
	pod.Annotations[fmt.Sprintf(util.Layer2ForwardAnnotationTemplate, util.OvnProvider)] = "true"
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Pods: []*corev1.Pod{pod}, Subnets: []*fabricv1.Subnet{subnet}})
	require.NoError(t, err)
	c := fc.fakeController
	startTenants(t, c, pod.Namespace)
	require.NoError(t, c.ipam.AddOrUpdateSubnet(subnet.Name, subnet.Spec.CIDRBlock, subnet.Spec.Gateway, nil))
	expectNoPortHoldsAddress(fc)
	fc.mockOvnClient.EXPECT().ReconcilePortDHCPOptions(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(&ovs.DHCPOptionsUUIDs{}, false, nil)
	fc.mockOvnClient.EXPECT().GetLogicalSwitchPort("test-pod.default", true).Return(nil, nil)
	fc.mockOvnClient.EXPECT().CreateLogicalSwitchPort(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), "", gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
	// The mock fails the test on a call to EnablePortLayer2forward.

	_, err = c.reconcileAllocateSubnets(pod, []*fabricNet{{Type: providerTypeOriginal, ProviderName: util.OvnProvider, Subnet: subnet, IsDefault: true}})
	require.NoError(t, err)
}

func TestRestrictedPodNamesNoRouteOfTheRouter(t *testing.T) {
	const nodeName = "node-a"
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "a", Annotations: map[string]string{
			fmt.Sprintf(util.AllocatedAnnotationTemplate, util.OvnProvider): "true",
			// Whoever may patch the pod writes these two.
			util.IPAddressAnnotation:    "0.0.0.0/0",
			util.NorthGatewayAnnotation: "10.16.0.66",
		}},
		Spec: corev1.PodSpec{NodeName: nodeName},
	}
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: nodeName, Annotations: map[string]string{util.PortNameAnnotation: "node-a"}}}
	subnet := &fabricv1.Subnet{
		ObjectMeta: metav1.ObjectMeta{Name: util.DefaultSubnet},
		Spec:       fabricv1.SubnetSpec{Provider: util.OvnProvider, Vpc: util.DefaultVpc},
	}
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Pods: []*corev1.Pod{pod}, Nodes: []*corev1.Node{node}, Subnets: []*fabricv1.Subnet{subnet},
		IPs: []*fabricv1.IP{{ObjectMeta: metav1.ObjectMeta{Name: "p.a"}, Spec: fabricv1.IPSpec{IPAddress: "10.16.0.5", Subnet: util.DefaultSubnet}}},
	})
	require.NoError(t, err)
	c := fc.fakeController
	startTenants(t, c, "a")
	fc.mockOvnClient.EXPECT().ListPortGroups(gomock.Any()).Return(nil, nil).AnyTimes()
	fc.mockOvnClient.EXPECT().PortGroupAddPorts("node.a", "p.a").Return(nil)
	// The mock fails the test on a policy route.
	fc.mockOvnClient.EXPECT().DeleteLogicalRouterStaticRoute(util.DefaultVpc, gomock.Any(), gomock.Any(), "10.16.0.5", gomock.Any()).Return(nil)

	require.NoError(t, c.reconcileRouteSubnets(pod, []*fabricNet{{ProviderName: util.OvnProvider, Subnet: subnet}}))
}

func TestServiceNamesOnlyRoutersAndSwitchesOfItsNamespace(t *testing.T) {
	record := subnetRecord("victim.s.hash", ownerLabels("Subnet", "victim", "s"))
	router := &fabricv1.Vpc{ObjectMeta: metav1.ObjectMeta{Name: "victim.n.hash", Labels: ownerLabels("Network", "victim", "n")}}
	record.Spec.Vpc = router.Name
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Subnets: []*fabricv1.Subnet{record}, Vpcs: []*fabricv1.Vpc{router, {ObjectMeta: metav1.ObjectMeta{Name: "legacy"}}},
	})
	require.NoError(t, err)
	c := fc.fakeController
	scheme, err := netapi.NewScheme()
	require.NoError(t, err)
	c.publicAPI = publicAPI{config: netapi.DefaultConfig, reader: ctrlfake.NewClientBuilder().WithScheme(scheme).WithObjects(
		&netv1.Network{ObjectMeta: metav1.ObjectMeta{Namespace: "victim", Name: "n"}},
		&netv1.Network{ObjectMeta: metav1.ObjectMeta{Namespace: "evil", Name: "n"}},
		&netv1.Subnet{ObjectMeta: metav1.ObjectMeta{Namespace: "victim", Name: "s"}},
	).Build()}

	check := func(namespace string, annotations map[string]string) error {
		return c.checkServiceScope(&corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "web", Annotations: annotations}})
	}
	both := map[string]string{util.LogicalRouterAnnotation: router.Name, util.LogicalSwitchAnnotation: record.Name}

	require.NoError(t, check("victim", both))
	require.NoError(t, check("kube-system", both))
	for _, annotations := range []map[string]string{
		both,
		{util.LogicalRouterAnnotation: router.Name},
		{util.VpcAnnotation: router.Name},
		{util.LogicalSwitchAnnotation: record.Name},
		{util.VpcAnnotation: "legacy"},
	} {
		requireRefusal(t, check("evil", annotations), netv1.ReasonNotPermitted)
	}
	require.NoError(t, check("evil", map[string]string{util.VpcAnnotation: c.config.ClusterRouter}))
	require.NoError(t, check("plain", map[string]string{util.VpcAnnotation: "legacy"}))

	// The pods of a shared Subnet are in its router.
	shared := &netv1.Subnet{}
	require.NoError(t, c.publicAPI.reader.Get(t.Context(), types.NamespacedName{Namespace: "victim", Name: "s"}, shared))
	shared.Spec.AllowedNamespaces.From = netv1.NamespacesFromAll
	require.NoError(t, c.publicAPI.reader.(client.Writer).Update(t.Context(), shared))
	require.NoError(t, check("plain", map[string]string{util.VpcAnnotation: router.Name}))
	shared.Spec.AllowedNamespaces.From = netv1.NamespacesFromSame
	require.NoError(t, c.publicAPI.reader.(client.Writer).Update(t.Context(), shared))

	// Both paths that program a balancer ask for the router and switch here.
	svc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: "evil", Name: "web", Annotations: both}}
	_, _, err = c.getVpcAndSubnetForEndpoints(nil, svc)
	requireRefusal(t, err, netv1.ReasonNotPermitted)
}
