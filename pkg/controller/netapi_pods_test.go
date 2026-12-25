package controller

import (
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
)

func TestPublicObjectChangesReachTheAttachedPods(t *testing.T) {
	pod := func(namespace, name, logicalSwitch string) *corev1.Pod {
		return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name, Annotations: map[string]string{
			"fabric.cloudyfolks.io/logical_switch": logicalSwitch,
		}}}
	}
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Pods: []*corev1.Pod{
		pod("a", "on", "a.s.hash"), pod("b", "shared", "a.s.hash"), pod("a", "other", "a.t.hash"),
	}})
	require.NoError(t, err)
	c := fc.fakeController
	c.updatePodSecurityQueue = newTypedRateLimitingQueue[string]("test-update-pod-security", nil)
	t.Cleanup(c.updatePodSecurityQueue.ShutDown)

	queued := func() []string {
		var keys []string
		for c.updatePodSecurityQueue.Len() != 0 {
			key, _ := c.updatePodSecurityQueue.Get()
			keys = append(keys, key)
			c.updatePodSecurityQueue.Done(key)
		}
		return keys
	}
	subnet := &netv1.Subnet{
		ObjectMeta: metav1.ObjectMeta{Namespace: "a", Name: "s"},
		Status:     netv1.SubnetStatus{OVNName: "a.s.hash"},
	}
	limited := subnet.DeepCopy()
	limited.Spec.Bandwidth = &netv1.Bandwidth{Default: netv1.Rates{Ingress: 50}}

	c.publicSubnetChanged(subnet, subnet.DeepCopy())
	require.Empty(t, queued(), "a change of the status alone changes nothing on a pod")
	c.publicSubnetChanged(subnet, limited)
	require.ElementsMatch(t, []string{"a/on", "b/shared"}, queued())
	c.publicSubnetChanged(limited, subnet)
	require.ElementsMatch(t, []string{"a/on", "b/shared"}, queued())
	c.publicSubnetChanged(nil, limited)
	require.ElementsMatch(t, []string{"a/on", "b/shared"}, queued(), "the limits may have changed while the controller was down")
	c.publicSubnetChanged(nil, subnet)
	require.Empty(t, queued())
	shared := subnet.DeepCopy()
	shared.Spec.AllowedNamespaces.From = netv1.NamespacesFromAll
	c.publicSubnetChanged(subnet, shared)
	require.ElementsMatch(t, []string{"a/on", "b/shared"}, queued(), "a shared Subnet has no forwarding interface")

	network := &netv1.Network{ObjectMeta: metav1.ObjectMeta{Namespace: "a", Name: "n"}}
	routed := network.DeepCopy()
	routed.Spec.StaticRoutes = []netv1.StaticRoute{{CIDR: "192.168.0.0/24", NextHop: "10.0.0.5"}}
	c.publicNetworkChanged(network, network.DeepCopy())
	require.Empty(t, queued())
	c.publicNetworkChanged(network, routed)
	require.ElementsMatch(t, []string{"a/on", "a/other"}, queued())
	c.publicNetworkChanged(routed, nil)
	require.ElementsMatch(t, []string{"a/on", "a/other"}, queued())
}
