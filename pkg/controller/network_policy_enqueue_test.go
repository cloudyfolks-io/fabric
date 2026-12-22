package controller

import (
	"testing"

	"github.com/ovn-kubernetes/libovsdb/ovsdb"
	"github.com/puzpuzpuz/xsync/v4"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	netv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	netlisterv1 "k8s.io/client-go/listers/networking/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/utils/keymutex"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

// newNetworkPolicyEnqueueController has one policy that selects both the old and
// the new labels of a pod or namespace labelled with "team".
func newNetworkPolicyEnqueueController(t *testing.T) *Controller {
	t.Helper()
	peer := func(team string) netv1.NetworkPolicyIngressRule {
		return netv1.NetworkPolicyIngressRule{From: []netv1.NetworkPolicyPeer{{
			NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"team": team}},
		}}}
	}
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	require.NoError(t, indexer.Add(&netv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "np", Namespace: "default"},
		Spec: netv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{"app": "web"}},
			Ingress:     []netv1.NetworkPolicyIngressRule{peer("a"), peer("b")},
		},
	}))

	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Subnets: []*fabricv1.Subnet{{ObjectMeta: metav1.ObjectMeta{Name: util.DefaultSubnet}}}})
	require.NoError(t, err)
	c := fc.fakeController
	c.config.EnableNP = true
	c.namedPort = NewNamedPort()
	c.npsLister = netlisterv1.NewNetworkPolicyLister(indexer)
	c.updateNpQueue = newTypedRateLimitingQueue[string]("UpdateNp", nil)
	c.addNamespaceQueue = newTypedRateLimitingQueue[string]("AddNamespace", nil)
	c.addOrUpdatePodQueue = newTypedRateLimitingQueue[string]("AddPod", nil)
	c.deletePodQueue = newTypedRateLimitingQueue[string]("DeletePod", nil)
	c.updatePodSecurityQueue = newTypedRateLimitingQueue[string]("UpdatePodSecurity", nil)
	return c
}

func TestPodLabelChangeRefreshesAStillMatchingNetworkPolicy(t *testing.T) {
	c := newNetworkPolicyEnqueueController(t)
	oldPod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "default", ResourceVersion: "1", Labels: map[string]string{"app": "web", "version": "1"}}}
	newPod := oldPod.DeepCopy()
	newPod.ResourceVersion = "2"
	newPod.Labels["version"] = "2"

	c.enqueueUpdatePod(oldPod, newPod)

	require.Equal(t, 1, c.updateNpQueue.Len())
}

func TestNamespaceLabelChangeRefreshesAStillMatchingNetworkPolicy(t *testing.T) {
	c := newNetworkPolicyEnqueueController(t)
	oldNs := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "peer", ResourceVersion: "1", Labels: map[string]string{"team": "a"}}}
	newNs := oldNs.DeepCopy()
	newNs.ResourceVersion = "2"
	newNs.Labels["team"] = "b"

	c.enqueueUpdateNamespace(oldNs, newNs)

	require.Equal(t, 1, c.updateNpQueue.Len())
}

func TestNamespaceMatchLeavesTheNamespaceUnchanged(t *testing.T) {
	c := newNetworkPolicyEnqueueController(t)
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "unlabelled"}}

	require.Empty(t, c.namespaceMatchNetworkPolicies(ns))
	require.Nil(t, ns.Labels, "the namespace comes from the informer cache")
}

func namedPortPod(name, app string, port int32) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: "default",
			Labels:      map[string]string{"app": app},
			Annotations: map[string]string{util.AllocatedAnnotation: "true", util.LogicalSwitchAnnotation: util.DefaultSubnet},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Ports: []corev1.ContainerPort{{Name: "http", ContainerPort: port}}}}},
	}
}

func TestIngressNamedPortComesFromTheSelectedPods(t *testing.T) {
	for _, tc := range []struct {
		name     string
		otherApp string
		want     int32
	}{
		{name: "another application uses the name", otherApp: "db", want: 80},
		{name: "selected pods disagree", otherApp: "web"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pods := []*corev1.Pod{namedPortPod("web", "web", 80), namedPortPod("other", tc.otherApp, 8080)}
			fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
				Pods:    pods,
				Subnets: []*fabricv1.Subnet{{ObjectMeta: metav1.ObjectMeta{Name: util.DefaultSubnet}, Spec: fabricv1.SubnetSpec{Protocol: fabricv1.ProtocolIPv4}}},
			})
			require.NoError(t, err)
			c := fc.fakeController
			c.npKeyMutex = keymutex.NewHashed(0)
			c.namedPort = NewNamedPort()
			for _, pod := range pods {
				c.namedPort.AddNamedPortByPod(pod)
			}
			port := intstr.FromString("http")
			protocol := corev1.ProtocolTCP
			indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
			require.NoError(t, indexer.Add(&netv1.NetworkPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "np", Namespace: "default"},
				Spec: netv1.NetworkPolicySpec{
					PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{"app": "web"}},
					PolicyTypes: []netv1.PolicyType{netv1.PolicyTypeIngress},
					Ingress:     []netv1.NetworkPolicyIngressRule{{Ports: []netv1.NetworkPolicyPort{{Port: &port, Protocol: &protocol}}}},
				},
			}))
			c.npsLister = netlisterv1.NewNetworkPolicyLister(indexer)

			ovn := fc.mockOvnClient
			ovn.EXPECT().CreatePortGroup(gomock.Any(), gomock.Any()).Return(nil)
			ovn.EXPECT().PortGroupSetPorts(gomock.Any(), gomock.Any()).Return(nil)
			ovn.EXPECT().DeleteAclsOps(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
			ovn.EXPECT().UpdateDefaultBlockACLOps(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil)
			ovn.EXPECT().CreateAddressSet(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
			ovn.EXPECT().AddressSetUpdateAddress(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
			var got map[string]*util.NamedPortInfo
			ovn.EXPECT().UpdateIngressACLOps(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
				DoAndReturn(func(_, _, _, _, _ string, _ []netv1.NetworkPolicyPort, _ bool, _ []string, _ int, ports map[string]*util.NamedPortInfo) ([]ovsdb.Operation, error) {
					got = ports
					return nil, nil
				})
			ovn.EXPECT().Transact(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
			ovn.EXPECT().SetNetPolACLLog(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
			ovn.EXPECT().ListAddressSets(gomock.Any()).Return(nil, nil).AnyTimes()
			ovn.EXPECT().DeleteAcls(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
			ovn.EXPECT().DeleteAddressSets(gomock.Any()).Return(nil).AnyTimes()

			require.NoError(t, c.handleUpdateNp("default/np"))

			if tc.want == 0 {
				require.NotContains(t, got, "http")
				return
			}
			require.Contains(t, got, "http")
			require.Equal(t, tc.want, got["http"].PortID)
		})
	}
}

func TestNamedPortPodRefreshesPoliciesThatNameAPort(t *testing.T) {
	c := newNetworkPolicyEnqueueController(t)
	port := intstr.FromString("http")
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	require.NoError(t, indexer.Add(&netv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "egress", Namespace: "default"},
		Spec: netv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{"app": "client"}},
			Egress:      []netv1.NetworkPolicyEgressRule{{Ports: []netv1.NetworkPolicyPort{{Port: &port}}}},
		},
	}))
	c.npsLister = netlisterv1.NewNetworkPolicyLister(indexer)
	c.deletingPodObjMap = xsync.NewMap[string, *corev1.Pod]()

	c.enqueueDeletePod(namedPortPod("server", "server", 80))

	require.Equal(t, 1, c.updateNpQueue.Len())
	key, _ := c.updateNpQueue.Get()
	c.updateNpQueue.Done(key)

	running := namedPortPod("server", "server", 80)
	running.ResourceVersion = "1"
	ready := running.DeepCopy()
	ready.ResourceVersion = "2"
	c.enqueueUpdatePod(running, ready)
	require.Equal(t, 0, c.updateNpQueue.Len(), "a pod whose ports still count changes nothing")

	finished := ready.DeepCopy()
	finished.ResourceVersion = "3"
	finished.Spec.RestartPolicy = corev1.RestartPolicyNever
	finished.Status.Phase = corev1.PodSucceeded
	c.enqueueUpdatePod(ready, finished)
	require.Equal(t, 1, c.updateNpQueue.Len(), "a pod that finished gives up its ports")
}
