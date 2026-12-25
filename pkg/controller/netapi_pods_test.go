package controller

import (
	"maps"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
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

// A patched switch annotation does not take a pod out of its Subnet.
func TestSubnetChangesReachAPodThatNamesAnotherSwitch(t *testing.T) {
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Pods: []*corev1.Pod{{ObjectMeta: metav1.ObjectMeta{Namespace: "a", Name: "p", Annotations: map[string]string{
			"fabric.cloudyfolks.io/logical_switch": "nothing",
		}}}},
		IPs: []*fabricv1.IP{{
			ObjectMeta: metav1.ObjectMeta{Name: "p.a"},
			Spec:       fabricv1.IPSpec{Namespace: "a", PodName: "p", Subnet: "a.s.hash"},
		}},
	})
	require.NoError(t, err)
	c := fc.fakeController
	c.updatePodSecurityQueue = newTypedRateLimitingQueue[string]("test-update-pod-security", nil)
	t.Cleanup(c.updatePodSecurityQueue.ShutDown)

	subnet := &netv1.Subnet{ObjectMeta: metav1.ObjectMeta{Namespace: "a", Name: "s"}, Status: netv1.SubnetStatus{OVNName: "a.s.hash"}}
	limited := subnet.DeepCopy()
	limited.Spec.Bandwidth = &netv1.Bandwidth{Max: netv1.Rates{Egress: 50}}
	c.publicSubnetChanged(subnet, limited)
	require.Equal(t, 1, c.updatePodSecurityQueue.Len())
}

func TestPodUpdateQueuesEveryChangeOfSwitchAndRates(t *testing.T) {
	fc, err := newFakeControllerWithOptions(t, nil)
	require.NoError(t, err)
	c := fc.fakeController
	c.updatePodSecurityQueue = newTypedRateLimitingQueue[string]("test-update-pod-security", nil)
	t.Cleanup(c.updatePodSecurityQueue.ShutDown)

	pod := func(version string, annotations map[string]string) *corev1.Pod {
		all := map[string]string{"fabric.cloudyfolks.io/logical_switch": "nothing"}
		maps.Copy(all, annotations)
		return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "a", Name: "p", ResourceVersion: version, Annotations: all}}
	}
	for _, annotations := range []map[string]string{
		{"fabric.cloudyfolks.io/logical_switch": "gone"},
		{"fabric.cloudyfolks.io/ingress_rate": "100000"},
		{"fabric.cloudyfolks.io/effective_egress_rate": "100000"},
		{"net.a.fabric.cloudyfolks.io/effective_ingress_rate": "100000"},
	} {
		for _, pair := range [][2]*corev1.Pod{{pod("1", nil), pod("2", annotations)}, {pod("1", annotations), pod("2", nil)}} {
			c.enqueueUpdatePod(pair[0], pair[1])
			require.Equal(t, 1, c.updatePodSecurityQueue.Len(), annotations)
			key, _ := c.updatePodSecurityQueue.Get()
			c.updatePodSecurityQueue.Done(key)
		}
	}
}
