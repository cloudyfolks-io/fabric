package controller

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/keymutex"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/netapitest"
	ovsclient "github.com/cloudyfolks-io/fabric/pkg/ovsdb/client"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

// A transit switch belongs to who fills it: the subnet controller gives it no router port,
// no cluster load balancer and no router policy, and leaves every ACL on it.
func TestHandleTransitSubnet(t *testing.T) {
	t.Parallel()

	vpc := &fabricv1.Vpc{
		ObjectMeta: metav1.ObjectMeta{Name: util.DefaultVpc},
		Status: fabricv1.VpcStatus{
			Standby: true, Default: true, Router: util.DefaultVpc,
			TCPLoadBalancer: "cluster-tcp-loadbalancer",
		},
	}
	subnet := &fabricv1.Subnet{
		ObjectMeta: metav1.ObjectMeta{Name: "transit"},
		Spec:       fabricv1.SubnetSpec{CIDRBlock: "100.112.0.0/16", Transit: true},
	}
	fake, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Vpcs: []*fabricv1.Vpc{vpc}, Subnets: []*fabricv1.Subnet{subnet},
	})
	require.NoError(t, err)
	ctrl := fake.fakeController
	nb := netapitest.NewNB(t)
	ctrl.OVNNbClient = nb
	ctrl.vpcKeyMutex = keymutex.NewHashed(0)
	ctrl.updateVpcStatusQueue = newTypedRateLimitingQueue[string]("UpdateVpcStatus", nil)
	ctrl.addNamespaceQueue = newTypedRateLimitingQueue[string]("AddNamespace", nil)
	ctrl.config.EnableLb = true
	ctrl.config.NetworkType = util.NetworkTypeGeneve

	require.NoError(t, nb.CreateLogicalRouter(util.DefaultVpc))
	require.NoError(t, nb.CreateLoadBalancer("cluster-tcp-loadbalancer", "tcp"))
	require.NoError(t, nb.CreateBareLogicalSwitch("transit"))
	require.NoError(t, nb.CreateAcls("transit", logicalSwitchKey, &ovnnb.ACL{
		UUID: ovsclient.NamedUUID(), Direction: ovnnb.ACLDirectionFromLport,
		Priority: 31000, Match: "ip", Action: ovnnb.ACLActionDrop,
	}))

	require.NoError(t, ctrl.handleAddOrUpdateSubnet("transit"))

	ls, err := nb.GetLogicalSwitch("transit", false)
	require.NoError(t, err)
	require.Empty(t, ls.Ports, "router port")
	require.Empty(t, ls.LoadBalancer, "cluster load balancers")
	require.Len(t, ls.ACLs, 1, "the ACL of the owner of the switch")
	require.Equal(t, "true", ls.OtherConfig[util.TransitSwitchKey])
	lrps, err := nb.ListLogicalRouterPorts(nil, nil)
	require.NoError(t, err)
	require.Empty(t, lrps)
	policies, err := nb.ListLogicalRouterPolicies(util.DefaultVpc, -1, nil, true)
	require.NoError(t, err)
	require.Empty(t, policies)

	got, err := ctrl.config.FabricClient.FabricV1().Subnets().Get(t.Context(), "transit", metav1.GetOptions{})
	require.NoError(t, err)
	require.True(t, got.Status.IsReady())
	require.False(t, *got.Spec.EnableLb)
	require.True(t, got.Spec.DisableGatewayCheck, "no router answers the gateway check")
}

// A node has no port group for a transit switch, so a pod port joins none.
func TestTransitSubnetPortJoinsNoRoutingGroup(t *testing.T) {
	t.Parallel()

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "envoy", Namespace: "fabric-gateway", Annotations: map[string]string{
			fmt.Sprintf(util.AllocatedAnnotationTemplate, util.OvnProvider): "true",
			fmt.Sprintf(util.IPAddressAnnotationTemplate, util.OvnProvider): "100.112.0.5",
		}},
		Spec: corev1.PodSpec{NodeName: "node-a"},
	}
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Name: "node-a", Annotations: map[string]string{util.PortNameAnnotation: "node-node-a"},
	}}
	subnet := &fabricv1.Subnet{
		ObjectMeta: metav1.ObjectMeta{Name: "transit"},
		Spec:       fabricv1.SubnetSpec{Provider: util.OvnProvider, Vpc: util.DefaultVpc, Transit: true},
	}
	fake, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Pods: []*corev1.Pod{pod}, Nodes: []*corev1.Node{node}, Subnets: []*fabricv1.Subnet{subnet},
	})
	require.NoError(t, err)
	// The mock fails the test on any port group change.
	fake.mockOvnClient.EXPECT().ListPortGroups(gomock.Any()).Return(nil, nil).AnyTimes()

	require.NoError(t, fake.fakeController.reconcileRouteSubnets(pod, []*fabricNet{{ProviderName: util.OvnProvider, Subnet: subnet}}))
}
