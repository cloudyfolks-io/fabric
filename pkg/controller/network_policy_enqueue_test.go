package controller

import (
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	netv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	netlisterv1 "k8s.io/client-go/listers/networking/v1"
	"k8s.io/client-go/tools/cache"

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
