package controller

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	corelisters "k8s.io/client-go/listers/core/v1"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"

	mockovs "github.com/cloudyfolks-io/fabric/mocks/pkg/ovs"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/ovs"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

func TestServiceDelayedReleasePreservesReplacement(t *testing.T) {
	const oldIP, newIP, router = "192.0.2.10", "192.0.2.20", "tenant"
	for _, tc := range []struct {
		name                               string
		move, beforeStatus, stale, restart bool
	}{
		{name: "delete after replacement reconciled"},
		{name: "move after replacement reconciled", move: true},
		{name: "replacement has a claim without status", beforeStatus: true},
		{name: "informer still sees the old UID", stale: true},
		{name: "after restart", restart: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			previous := servedService("web", 80, map[string]string{
				util.VpcAnnotation: router, util.RouterLBRuleVipsAnnotation: oldIP,
			}, oldIP)
			previous.UID, previous.ResourceVersion = "previous", "1"
			previous.Spec.ClusterIP = "10.96.0.10"
			rel := newOvnLbSvcRelease(previous, util.DefaultVpc)
			replacement := servedService("web", 80, map[string]string{
				util.VpcAnnotation: router, util.LoadBalancerIPsAnnotation: newIP,
			})
			replacement.ResourceVersion, replacement.Spec.ClusterIP = "2", "10.96.0.20"
			n := lbExternalNetwork("public", "pool", "192.0.2.0/24", true)
			f := newLbFixture(t, []*corev1.Service{replacement}, n)
			vpc := &fabricv1.Vpc{ObjectMeta: metav1.ObjectMeta{Name: router}}
			require.NoError(t, f.fc.fakeInformers.vpcInformer.Informer().GetStore().Add(vpc))
			f.hold("pool", rel.claimKey(), oldIP)
			f.hold("pool", rel.moveKey(), "192.0.2.11")
			if tc.beforeStatus {
				f.c.config.KubeClient.(*fake.Clientset).PrependReactor("update", "services", func(k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, errors.New("status interrupted")
				})
				require.ErrorContains(t, f.sync("web"), "status interrupted")
				require.Empty(t, ingressIPs(f.get("web")))
			} else {
				require.NoError(t, f.sync("web"))
				require.Equal(t, []string{newIP}, ingressIPs(f.get("web")))
			}
			before := f.get("web")
			if tc.restart {
				restored, err := restoreServiceClaims(t.Context(), externalNetworkClient(t, n, before))
				require.NoError(t, err)
				require.Len(t, restored, 1)
				f = newLbFixture(t, []*corev1.Service{before}, n)
				_, err = f.addresses.Claim(t.Context(), restored[0])
				require.NoError(t, err)
			}
			f.hold("pool", serviceOwnerOf(before).moveKey(), "192.0.2.21")
			require.Equal(t, []string{newIP}, f.held("pool", "web"))
			if tc.stale {
				indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
				require.NoError(t, indexer.Add(previous))
				f.c.servicesLister = corelisters.NewServiceLister(indexer)
			}
			// A repeated event can withdraw only the old UID, including its
			// ClusterIP. No router detach or write to the replacement is allowed.
			row := vpc.DeepCopy()
			row.Status.TCPLoadBalancer = "tcp"
			require.NoError(t, f.fc.fakeInformers.vpcInformer.Informer().GetStore().Update(row))
			for _, ip := range []string{oldIP, previous.Spec.ClusterIP} {
				f.fc.mockOvnClient.EXPECT().LoadBalancerReleaseVip("tcp", ip+":80", "default/web", "previous").Return(true, nil).Times(2)
			}
			client := f.c.config.KubeClient.(*fake.Clientset)
			client.ClearActions()
			for range 2 {
				if tc.move {
					require.NoError(t, f.c.withdrawOvnLbSvc(rel, true))
				} else {
					require.NoError(t, f.c.handleDelOvnLbSvc(rel))
				}
			}
			for _, action := range client.Actions() {
				require.NotContains(t, []string{"patch", "update"}, action.GetVerb())
			}
			require.Equal(t, before, f.get("web"))
			require.Equal(t, []string{newIP}, f.held("pool", "web"))
			require.Equal(t, []string{"192.0.2.21"}, f.held("pool", "web/next"))
			for _, key := range []string{rel.claimKey(), rel.moveKey()} {
				_, ok := f.addresses.Held("pool", key)
				require.False(t, ok, key)
			}
		})
	}
}

func TestServiceMoveRejectsAnOlderVersionOfTheSameUID(t *testing.T) {
	svc := servedService("web", 80, map[string]string{util.RouterLBRuleVipsAnnotation: "192.0.2.10"}, "192.0.2.10")
	svc.ResourceVersion = "2"
	f := newLbFixture(t, []*corev1.Service{svc}, lbExternalNetwork("public", "pool", "192.0.2.0/24", true))
	f.hold("pool", serviceOwnerOf(svc).claimKey(), "192.0.2.10")
	rel := newOvnLbSvcRelease(svc, util.DefaultVpc)
	rel.resourceVersion = "1"
	require.ErrorContains(t, f.c.withdrawOvnLbSvc(rel, true), "changed")
	require.NoError(t, f.c.handleDelOvnLbSvc(rel)) // the Service has regained its class
	require.Equal(t, []string{"192.0.2.10"}, f.held("pool", "web"))
	require.Equal(t, svc.Status, f.get("web").Status)
	require.Equal(t, svc.Annotations, f.get("web").Annotations)
}

func TestServicePreStatusClaimReleasedOnDeletion(t *testing.T) {
	svc := servedService("web", 80, nil)
	f := newLbFixture(t, nil, lbExternalNetwork("public", "pool", "192.0.2.0/24", true))
	owner := serviceOwnerOf(svc)
	f.hold("pool", owner.claimKey(), "192.0.2.10")
	f.hold("pool", owner.moveKey(), "192.0.2.20")
	require.NoError(t, f.c.handleDelOvnLbSvc(newOvnLbSvcRelease(svc, util.DefaultVpc)))
	for _, key := range []string{owner.claimKey(), owner.moveKey()} {
		_, held := f.addresses.Held("pool", key)
		require.False(t, held, key)
	}
}

func TestServiceReplacementCanRetryThePredecessorsAddress(t *testing.T) {
	const ip = "192.0.2.10"
	previous := servedService("web", 80, nil, ip)
	previous.UID, previous.ResourceVersion = "previous", "1"
	replacement := servedService("web", 80, map[string]string{util.LoadBalancerIPsAnnotation: ip})
	replacement.ResourceVersion = "2"
	f := newLbFixture(t, []*corev1.Service{replacement}, lbExternalNetwork("public", "pool", "192.0.2.0/24", true))
	f.hold("pool", serviceOwnerOf(previous).claimKey(), ip)

	// An informer relist can report a replacement as a single update.
	f.c.delOvnLbSvcQueue = newTypedRateLimitingQueue[*ovnLbSvcRelease]("DelOvnLbSvc", nil)
	t.Cleanup(f.c.delOvnLbSvcQueue.ShutDown)
	f.c.enqueueUpdateService(previous, replacement)
	require.Equal(t, 1, f.c.delOvnLbSvcQueue.Len())
	rel, shutdown := f.c.delOvnLbSvcQueue.Get()
	require.False(t, shutdown)
	defer f.c.delOvnLbSvcQueue.Done(rel)
	require.Equal(t, previous.UID, rel.uid)
	require.Equal(t, 1, f.c.addOrUpdateOvnLbSvcQueue.Len())
	require.Equal(t, 1, f.c.addOrUpdateEndpointSliceQueue.Len())

	require.ErrorContains(t, f.sync("web"), ip)
	require.Empty(t, f.held("pool", "web"))
	require.NoError(t, f.c.handleDelOvnLbSvc(rel))
	require.NoError(t, f.sync("web"))
	require.NoError(t, f.c.handleDelOvnLbSvc(rel))
	require.Equal(t, []string{ip}, f.held("pool", "web"))
	require.Equal(t, []string{ip}, ingressIPs(f.get("web")))
	require.Equal(t, ip, f.get("web").Annotations[util.RouterLBRuleVipsAnnotation])
}

func TestServiceVIPWritesUseTheVersionOfTheLastWrite(t *testing.T) {
	const ip = "192.0.2.10"
	n := lbExternalNetwork("public", "pool", "192.0.2.0/24", true)
	t.Run("allocation", func(t *testing.T) {
		svc := servedService("web", 80, map[string]string{util.LoadBalancerIPsAnnotation: ip})
		svc.ResourceVersion = "1"
		f := newLbFixture(t, []*corev1.Service{svc}, n)
		client := f.c.config.KubeClient.(*fake.Clientset)
		client.PrependReactor("update", "services", func(action k8stesting.Action) (bool, runtime.Object, error) {
			require.Equal(t, "status", action.GetSubresource())
			updated := action.(k8stesting.UpdateAction).GetObject().(*corev1.Service).DeepCopy()
			require.Equal(t, svc.UID, updated.UID)
			require.Equal(t, "1", updated.ResourceVersion)
			updated.ResourceVersion = "2"
			return true, updated, nil
		})
		client.PrependReactor("patch", "services", func(action k8stesting.Action) (bool, runtime.Object, error) {
			require.JSONEq(t, `{"metadata":{"uid":"uid-web","resourceVersion":"2","annotations":{"fabric.cloudyfolks.io/router_lb_vip":"192.0.2.10"}}}`, string(action.(k8stesting.PatchAction).GetPatch()))
			return true, nil, errors.New("concurrent replacement")
		})
		require.ErrorContains(t, f.c.handleAddOrUpdateOvnLbSvc("default/web"), "concurrent replacement")
	})
	t.Run("withdrawal", func(t *testing.T) {
		svc := servedService("web", 80, map[string]string{util.RouterLBRuleVipsAnnotation: ip}, ip)
		svc.ResourceVersion, svc.Spec.LoadBalancerClass = "1", new("other.example/lb")
		f := newLbFixture(t, []*corev1.Service{svc}, n)
		f.hold("pool", serviceOwnerOf(svc).claimKey(), ip)
		client := f.c.config.KubeClient.(*fake.Clientset)
		client.PrependReactor("patch", "services", func(action k8stesting.Action) (bool, runtime.Object, error) {
			require.JSONEq(t, `{"metadata":{"uid":"uid-web","resourceVersion":"1","annotations":{"fabric.cloudyfolks.io/router_lb_vip":null}}}`, string(action.(k8stesting.PatchAction).GetPatch()))
			patched := svc.DeepCopy()
			patched.ResourceVersion = "2"
			delete(patched.Annotations, util.RouterLBRuleVipsAnnotation)
			return true, patched, nil
		})
		client.PrependReactor("update", "services", func(action k8stesting.Action) (bool, runtime.Object, error) {
			require.Equal(t, "status", action.GetSubresource())
			updated := action.(k8stesting.UpdateAction).GetObject().(*corev1.Service)
			require.Equal(t, svc.UID, updated.UID)
			require.Equal(t, "2", updated.ResourceVersion)
			return true, nil, errors.New("concurrent edit")
		})
		require.ErrorContains(t, f.sync("web"), "concurrent edit")
		require.Equal(t, []string{ip}, f.held("pool", "web"))
		require.Equal(t, []string{ip}, ingressIPs(f.get("web")))
	})
}

func TestServiceAllocationWithConcurrentForeignIngress(t *testing.T) {
	const cluster, native, foreign = "10.96.0.10", "192.0.2.10", "192.0.2.20"
	network := lbExternalNetwork("public", "pool", "192.0.2.0/24", true)
	network.Spec.ExcludeIPs = []string{foreign}
	for _, replaced := range []bool{false, true} {
		name := "foreign ingress appended"
		if replaced {
			name = "foreign ingress replaced the allocation"
		}
		t.Run(name, func(t *testing.T) {
			svc := servedService("web", 80, map[string]string{
				util.VpcAnnotation: util.DefaultVpc, util.ServiceHealthCheck: "false",
				util.LoadBalancerIPsAnnotation: native,
			})
			svc.Spec.ClusterIP = cluster
			f := newLbFixture(t, []*corev1.Service{svc}, network)
			require.NoError(t, f.sync("web"))
			allocated := f.get("web")
			require.NotNil(t, meta.FindStatusCondition(allocated.Status.Conditions, ovnLbSvcAllocatedCondition))
			rel := newOvnLbSvcRelease(allocated, util.DefaultVpc)
			require.Equal(t, []string{native}, rel.addresses)
			if replaced {
				f.expectServiceFrontends(allocated, cluster, native)
			}

			// A second controller preserves the old conditions but writes its own
			// ingress before the next reconcile and before the queued withdrawal.
			others := []corev1.LoadBalancerIngress{{IP: foreign}, {Hostname: "other.example.com"}}
			changed := allocated.DeepCopy()
			changed.Status.LoadBalancer.Ingress = append(changed.Status.LoadBalancer.Ingress, others...)
			if replaced {
				changed.Status.LoadBalancer.Ingress = others
			}
			changed.ResourceVersion = "2"
			services := f.c.config.KubeClient.CoreV1().Services(svc.Namespace)
			_, err := services.UpdateStatus(t.Context(), changed, metav1.UpdateOptions{})
			require.NoError(t, err)
			var want []netapi.Claim
			frontends := []string{cluster}
			if replaced {
				// The old address was already serving traffic. Stop serving it
				// before dropping its reservation, even with no class change.
				f.fc.mockOvnClient.EXPECT().LoadBalancerReleaseVip("tcp", native+":80", rel.key, string(rel.uid)).Return(false, errors.New("OVN unavailable"))
				require.ErrorContains(t, f.sync("web"), "OVN unavailable")
				require.Equal(t, []string{native}, f.held("pool", "web"))
				f.fc.mockOvnClient.EXPECT().LoadBalancerReleaseVip("tcp", native+":80", rel.key, string(rel.uid)).Return(true, nil)
				require.NoError(t, f.sync("web"))
				require.Empty(t, f.held("pool", "web"))
				require.Empty(t, f.get("web").Annotations[util.RouterLBRuleVipsAnnotation])
				require.ErrorContains(t, f.sync("web"), "ingress")
			} else {
				require.NoError(t, f.sync("web"))
				want = []netapi.Claim{{Pool: "pool", Key: rel.claimKey(), Addresses: []string{native}}}
				frontends = append(frontends, native)
			}
			current := f.get("web")
			require.Equal(t, changed.Status.LoadBalancer, current.Status.LoadBalancer)
			claims, err := restoreServiceClaims(t.Context(), externalNetworkClient(t, network, current))
			require.NoError(t, err)
			require.Equal(t, want, claims)
			f.expectServiceFrontends(current, frontends...)

			current.Spec.LoadBalancerClass = new("other.example/lb")
			_, err = services.Update(t.Context(), current, metav1.UpdateOptions{})
			require.NoError(t, err)
			f.fc.mockOvnClient.EXPECT().LoadBalancerReleaseVip("tcp", native+":80", rel.key, string(rel.uid)).Return(true, nil)
			require.NoError(t, f.c.handleDelOvnLbSvc(rel))
			got := f.get("web")
			require.Equal(t, others, got.Status.LoadBalancer.Ingress)
			require.False(t, hasOvnLbSvcStatus(got))
			require.Empty(t, f.held("pool", "web"))
		})
	}
}

func TestServiceLostIngressKeepsItsReservationUntilWithdrawal(t *testing.T) {
	const old, foreign = "192.0.2.10", "192.0.2.20"
	network := lbExternalNetwork("public", "pool", "192.0.2.0/24", true)
	svc := servedService("web", 80, map[string]string{
		util.VpcAnnotation: util.DefaultVpc, util.RouterLBRuleVipsAnnotation: old,
	}, old)
	setOvnLbSvcAllocation(svc, []string{old}, svc.Generation)
	svc.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{IP: foreign}}
	require.Empty(t, serviceAddresses(svc))
	owner := serviceOwnerOf(svc)
	claims, err := restoreServiceClaims(t.Context(), externalNetworkClient(t, network, svc))
	require.NoError(t, err)
	require.Equal(t, []netapi.Claim{{Pool: "pool", Key: owner.claimKey(), Addresses: []string{old}}}, claims)

	// A delete event may arrive before the first reconcile after a restart.
	// Its final snapshot has no ingress entry that names the old address.
	f := newLbFixture(t, nil, network)
	f.hold("pool", owner.claimKey(), old)
	vpc := &fabricv1.Vpc{ObjectMeta: metav1.ObjectMeta{Name: util.DefaultVpc}, Status: fabricv1.VpcStatus{TCPLoadBalancer: "tcp"}}
	require.NoError(t, f.fc.fakeInformers.vpcInformer.Informer().GetStore().Update(vpc))
	rel := newOvnLbSvcRelease(svc, util.DefaultVpc)
	require.Equal(t, []string{old}, rel.addresses)
	f.fc.mockOvnClient.EXPECT().LoadBalancerReleaseVip("tcp", old+":80", owner.key, string(owner.uid)).Return(true, nil)
	require.NoError(t, f.c.handleDelOvnLbSvc(rel))
	_, held := f.addresses.Held("pool", owner.claimKey())
	require.False(t, held)
}

func TestServicePartialIngressCannotRecreateTheMissingFamily(t *testing.T) {
	const v4, v6, foreign = "192.0.2.10", "2001:db8::10", "2001:db8::20"
	network := lbExternalNetwork("public", "pool", "192.0.2.0/24", true)
	network.Spec.CIDRs = append(network.Spec.CIDRs, "2001:db8::/64")
	svc := servedService("web", 80, map[string]string{util.RouterLBRuleVipsAnnotation: v4 + "," + v6}, v4, v6)
	setOvnLbSvcAllocation(svc, []string{v4, v6}, svc.Generation)
	svc.Status.LoadBalancer.Ingress[1].IP = foreign
	require.Empty(t, serviceAddresses(svc))
	claims, err := restoreServiceClaims(t.Context(), externalNetworkClient(t, network, svc))
	require.NoError(t, err)
	require.Equal(t, []netapi.Claim{{Pool: "pool", Key: serviceOwnerOf(svc).claimKey(), Addresses: []string{v4, v6}}}, claims)
	f := newLbFixture(t, []*corev1.Service{svc}, network)
	f.hold("pool", serviceOwnerOf(svc).claimKey(), v4, v6)
	require.NoError(t, f.sync("web"))
	require.Empty(t, f.held("pool", "web"))
	require.Equal(t, []string{foreign}, ingressIPs(f.get("web")))
	require.False(t, hasOvnLbSvcStatus(f.get("web")))
}

func TestServiceSharedClaimOutlivesLostBorrowerIngress(t *testing.T) {
	for _, tc := range []struct {
		name                string
		stale, changedClass bool
	}{
		{name: "terminating borrower"},
		{name: "informer missed the borrower's grant", stale: true},
		{name: "borrower has left the class", changedClass: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			owner := sharedListenerService("a", 80, listenerIP)
			peer := sharedListenerService("b", 443, listenerIP)
			setOvnLbSvcAllocation(peer, []string{listenerIP}, peer.Generation)
			peer.Status.LoadBalancer.Ingress = nil
			now := metav1.Now()
			peer.DeletionTimestamp = &now
			peer.Finalizers = []string{"example.org/drain"}
			if tc.changedClass {
				peer.Spec.Type, peer.Spec.LoadBalancerClass = corev1.ServiceTypeClusterIP, nil
			}
			require.Empty(t, serviceAddresses(peer))
			other := servedService("other", 443, map[string]string{util.LoadBalancerIPsAnnotation: listenerIP})
			f := newLbFixture(t, []*corev1.Service{peer, other}, lbExternalNetwork("public", "pool", "192.0.2.0/24", true))
			rel := newOvnLbSvcRelease(owner, util.DefaultVpc)
			f.hold("pool", rel.claimKey(), listenerIP)
			require.NoError(t, f.sync("b"))
			vpc := &fabricv1.Vpc{ObjectMeta: metav1.ObjectMeta{Name: util.DefaultVpc}, Status: fabricv1.VpcStatus{TCPLoadBalancer: "tcp"}}
			require.NoError(t, f.fc.fakeInformers.vpcInformer.Informer().GetStore().Update(vpc))
			ovn := f.fc.mockOvnClient.EXPECT()
			ovn.LoadBalancerReleaseVip("tcp", listenerIP+":80", rel.key, string(rel.uid)).Return(true, nil).Times(2)
			lister := f.c.servicesLister
			if tc.stale {
				indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
				f.c.servicesLister = corelisters.NewServiceLister(indexer)
			}
			f.addresses.Fail(errors.New("IPAM unavailable"))
			require.ErrorContains(t, f.c.handleDelOvnLbSvc(rel), "IPAM unavailable")
			held, exists := f.addresses.Held("pool", rel.claimKey())
			require.True(t, exists)
			require.Equal(t, []string{listenerIP}, held.Addresses)
			f.addresses.Fail(nil)
			require.NoError(t, f.c.handleDelOvnLbSvc(rel))
			f.c.servicesLister = lister
			_, exists = f.addresses.Held("pool", rel.claimKey())
			require.False(t, exists)
			require.Equal(t, []string{listenerIP}, f.held("pool", "b"))
			require.ErrorContains(t, f.sync("other"), listenerIP)
			require.Empty(t, f.held("pool", "other"))
			require.Empty(t, ingressIPs(f.get("other")))

			// Its final snapshot still has no ingress. Only successful UID-checked
			// withdrawal permits the unrelated Service to take the address.
			require.NoError(t, f.c.config.KubeClient.CoreV1().Services(peer.Namespace).Delete(t.Context(), peer.Name, metav1.DeleteOptions{}))
			f.c.delOvnLbSvcQueue = newTypedRateLimitingQueue[*ovnLbSvcRelease]("DelOvnLbSvc", nil)
			t.Cleanup(f.c.delOvnLbSvcQueue.ShutDown)
			f.c.enqueueDeleteService(cache.DeletedFinalStateUnknown{Key: "default/b", Obj: peer})
			require.Equal(t, 1, f.c.delOvnLbSvcQueue.Len())
			last, shutdown := f.c.delOvnLbSvcQueue.Get()
			require.False(t, shutdown)
			defer f.c.delOvnLbSvcQueue.Done(last)
			require.Equal(t, []string{listenerIP}, last.addresses)
			ovn.LoadBalancerReleaseVip("tcp", listenerIP+":443", last.key, string(last.uid)).Return(false, errors.New("OVN unavailable"))
			require.ErrorContains(t, f.c.handleDelOvnLbSvc(last), "OVN unavailable")
			require.Equal(t, []string{listenerIP}, f.held("pool", "b"))
			ovn.LoadBalancerReleaseVip("tcp", listenerIP+":443", last.key, string(last.uid)).Return(true, nil)
			require.NoError(t, f.c.handleDelOvnLbSvc(last))
			require.Empty(t, f.held("pool", "b"))
			f.hold("pool", serviceOwnerOf(other).claimKey(), listenerIP)
		})
	}
}

func TestServiceSharedReleaseRequiresFreshAssignments(t *testing.T) {
	owner := sharedListenerService("a", 80, listenerIP)
	rel := newOvnLbSvcRelease(owner, util.DefaultVpc)
	f := newLbFixture(t, nil, lbExternalNetwork("public", "pool", "192.0.2.0/24", true))
	f.hold("pool", rel.claimKey(), listenerIP)
	f.c.config.KubeClient.(*fake.Clientset).PrependReactor("list", "services", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("API unavailable")
	})
	require.ErrorContains(t, f.c.handleDelOvnLbSvc(rel), "API unavailable")
	_, held := f.addresses.Held("pool", rel.claimKey())
	require.True(t, held)
}

func TestServiceSharedReleaseSeesThePreviousHolder(t *testing.T) {
	// The new first borrower has published its grant but has not yet
	// reconciled again to take the reservation from the previous holder.
	first := sharedListenerService("a", 80, listenerIP)
	deleted := sharedListenerService("b", 443, listenerIP)
	old := sharedListenerService("z", 8080, listenerIP)
	f := newLbFixture(t, []*corev1.Service{old, first}, lbExternalNetwork("public", "pool", "192.0.2.0/24", true))
	f.hold("pool", serviceOwnerOf(old).claimKey(), listenerIP)
	require.NoError(t, f.c.handleDelOvnLbSvc(newOvnLbSvcRelease(deleted, util.DefaultVpc)))
	require.Equal(t, []string{listenerIP}, f.held("pool", "a"))
	require.Empty(t, f.held("pool", "z"))
	_, err := f.addresses.Claim(t.Context(), netapi.Claim{Pool: "pool", Key: "ElasticIP/default/other"})
	require.Error(t, err, "releasing the previous holder must not put a shared address on the free list")
}

func TestServiceSharedReleaseRecoversTombstoneReservation(t *testing.T) {
	const previous = "203.0.113.10"
	for _, tc := range []struct {
		name                                       string
		staleIP, replacement, typeChanged, cleared bool
	}{
		{name: "before the grant"},
		{name: "before a move", staleIP: true},
		{name: "same name with a new UID", replacement: true},
		{name: "same UID changed to ClusterIP before observing the grant", typeChanged: true},
		{name: "same UID changed to ClusterIP after a move", typeChanged: true, staleIP: true},
		{name: "only the IPAM reservation survives the type change", typeChanged: true, cleared: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := sharedListenerService("a", 80, listenerIP)
			b := sharedListenerService("b", 443, listenerIP)
			c := sharedListenerService("c", 8443, listenerIP)
			setOvnLbSvcAllocation(b, []string{listenerIP}, b.Generation)
			b.ResourceVersion = "2"
			tombstone := sharedListenerService("b", 443)
			if tc.staleIP {
				tombstone = sharedListenerService("b", 443, previous)
			}
			tombstone.ResourceVersion = "1"
			f := newLbFixture(t, []*corev1.Service{b, c},
				lbExternalNetwork("public", "pool", "192.0.2.0/24", true),
				lbExternalNetwork("old", "old-pool", "203.0.113.0/24", false))
			f.hold("pool", serviceOwnerOf(a).claimKey(), listenerIP)
			indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
			require.NoError(t, indexer.Add(tombstone))
			require.NoError(t, indexer.Add(c))
			f.c.servicesLister = corelisters.NewServiceLister(indexer)
			// A's delete observes B's grant through the API. B is now the
			// IPAM holder, even though its informer never saw this grant.
			require.NoError(t, f.c.handleDelOvnLbSvc(newOvnLbSvcRelease(a, util.DefaultVpc)))
			require.Equal(t, []string{listenerIP}, f.held("pool", "b"))
			require.Empty(t, f.held("pool", "c"))
			services := f.c.config.KubeClient.CoreV1().Services(b.Namespace)
			f.c.delOvnLbSvcQueue = newTypedRateLimitingQueue[*ovnLbSvcRelease]("DelOvnLbSvc", nil)
			t.Cleanup(f.c.delOvnLbSvcQueue.ShutDown)
			if tc.typeChanged {
				cluster := b.DeepCopy()
				cluster.Spec.Type, cluster.Spec.LoadBalancerClass = corev1.ServiceTypeClusterIP, nil
				cluster.ResourceVersion = "3"
				cluster.Status.LoadBalancer.Ingress = nil
				if tc.cleared {
					cluster.Status.Conditions = nil
				} else {
					cluster.Annotations[util.RouterLBRuleVipsAnnotation] = listenerIP
				}
				updated, err := services.Update(t.Context(), cluster, metav1.UpdateOptions{})
				require.NoError(t, err)
				f.c.updateServiceQueue = newTypedRateLimitingQueue[*updateSvcObject]("UpdateService", nil)
				t.Cleanup(f.c.updateServiceQueue.ShutDown)
				f.c.enqueueUpdateService(tombstone, updated)
			} else {
				require.NoError(t, services.Delete(t.Context(), b.Name, metav1.DeleteOptions{}))
				f.c.enqueueDeleteService(cache.DeletedFinalStateUnknown{Key: "default/b", Obj: tombstone})
			}
			var replacement *corev1.Service
			if tc.replacement {
				next := servedService("b", 443, nil, previous)
				next.UID = "replacement"
				var err error
				replacement, err = services.Create(t.Context(), next, metav1.CreateOptions{})
				require.NoError(t, err)
				f.hold("old-pool", serviceOwnerOf(replacement).claimKey(), previous)
				f.hold("old-pool", serviceOwnerOf(replacement).moveKey(), "203.0.113.11")
			}

			require.Equal(t, 1, f.c.delOvnLbSvcQueue.Len())
			rel, shutdown := f.c.delOvnLbSvcQueue.Get()
			require.False(t, shutdown)
			defer f.c.delOvnLbSvcQueue.Done(rel)
			original := newOvnLbSvcRelease(tombstone.DeepCopy(), util.DefaultVpc)
			f.addresses.Fail(errors.New("IPAM unavailable"))
			require.ErrorContains(t, f.c.handleDelOvnLbSvc(rel), "IPAM unavailable")
			require.Equal(t, original, rel)
			require.Equal(t, []string{listenerIP}, f.held("pool", "b"))
			f.addresses.Fail(nil)
			for range 2 {
				require.NoError(t, f.c.handleDelOvnLbSvc(rel))
				require.Equal(t, original, rel)
				require.Empty(t, f.held("pool", "b"))
				require.Equal(t, []string{listenerIP}, f.held("pool", "c"))
				require.Empty(t, f.held("old-pool", "c"))
			}
			_, err := f.addresses.Claim(t.Context(), netapi.Claim{Pool: "pool", Key: "ElasticIP/default/other", Addresses: []string{listenerIP}})
			require.ErrorContains(t, err, serviceOwnerOf(c).claimKey())
			if tc.typeChanged {
				require.False(t, hasOvnLbSvcStatus(f.get("b")))
				require.Empty(t, f.get("b").Annotations[util.RouterLBRuleVipsAnnotation])
			}
			if replacement != nil {
				require.Equal(t, replacement, f.get("b"))
				require.Equal(t, []string{previous}, f.addresses.Reservations(serviceOwnerOf(replacement).claimKey())["old-pool"])
				require.Equal(t, []string{"203.0.113.11"}, f.addresses.Reservations(serviceOwnerOf(replacement).moveKey())["old-pool"])
			}
		})
	}
}

func TestServiceSharedReleaseKeepsSeparatePoolReservations(t *testing.T) {
	const second = "203.0.113.9"
	rel := newOvnLbSvcRelease(sharedListenerService("a", 80), util.DefaultVpc)
	b := sharedListenerService("b", 443, listenerIP)
	c := sharedListenerService("c", 443, second)
	f := newLbFixture(t, []*corev1.Service{b, c},
		lbExternalNetwork("one", "pool", "192.0.2.0/24", true),
		lbExternalNetwork("two", "other", "203.0.113.0/24", false))
	f.hold("pool", rel.claimKey(), listenerIP)
	f.hold("other", rel.claimKey(), second)
	require.NoError(t, f.c.handleDelOvnLbSvc(rel))
	require.Empty(t, f.addresses.Reservations(rel.claimKey()))
	require.Equal(t, map[string][]string{"pool": {listenerIP}}, f.addresses.Reservations(serviceOwnerOf(b).claimKey()))
	require.Equal(t, map[string][]string{"other": {second}}, f.addresses.Reservations(serviceOwnerOf(c).claimKey()))
}

func TestServiceBorrowerWithdrawsDespiteOtherPoolReservation(t *testing.T) {
	const pending = "203.0.113.9"
	a := sharedListenerService("a", 80, listenerIP)
	b := sharedListenerService("b", 443, listenerIP)
	b.Annotations[util.RouterLBRuleVipsAnnotation] = listenerIP
	setOvnLbSvcAllocation(b, []string{listenerIP}, b.Generation)
	rel := newOvnLbSvcRelease(b, util.DefaultVpc)
	cluster := b.DeepCopy()
	cluster.Spec.Type, cluster.Spec.LoadBalancerClass = corev1.ServiceTypeClusterIP, nil
	cluster.Status.LoadBalancer.Ingress = nil
	f := newLbFixture(t, []*corev1.Service{a, cluster},
		lbExternalNetwork("public", "pool", "192.0.2.0/24", true),
		lbExternalNetwork("other", "other-pool", "203.0.113.0/24", false))
	// B's status update failed in the first pool. It is now a borrower in
	// the second, so the two UIDs hold different addresses in IPAM.
	f.hold("other-pool", rel.claimKey(), pending)
	f.hold("pool", serviceOwnerOf(a).claimKey(), listenerIP)
	row := ovnnb.LoadBalancer{Name: "vpc-old-tcp-load", ExternalIDs: map[string]string{
		"vendor": util.VendorTag,
		ovs.LoadBalancerVipOwnerKeyPrefix + listenerIP + ":443/default/b": "uid-b||10.0.0.2:8080",
		ovs.LoadBalancerVipOwnerKeyPrefix + listenerIP + ":80/default/a":  "uid-a||10.0.0.1:8080",
		ovs.LoadBalancerVipOwnerKeyPrefix + pending + ":80/default/gone":  "old-uid||10.0.0.3:8080",
	}}
	ovn := mockovs.NewMockNbClient(gomock.NewController(t))
	f.c.OVNNbClient = ovn
	ovn.EXPECT().ListLoadBalancers(gomock.Any()).Return([]ovnnb.LoadBalancer{row}, nil).Times(2)
	// A is still using the borrowed IP. No live peer is left on pending.
	ovn.EXPECT().LoadBalancerReleaseVip(row.Name, pending+":80", "default/gone", "old-uid").Return(true, nil).MaxTimes(2).MinTimes(1)
	ovn.EXPECT().LoadBalancerReleaseVip(row.Name, listenerIP+":443", rel.key, string(rel.uid)).Return(false, errors.New("withdrawal failed"))
	require.ErrorContains(t, f.c.handleDelOvnLbSvc(rel), "withdrawal failed")
	require.True(t, hasOvnLbSvcReservation(f.get("b")))
	require.Equal(t, []string{pending}, f.held("other-pool", "b"))
	ovn.EXPECT().LoadBalancerReleaseVip(row.Name, listenerIP+":443", rel.key, string(rel.uid)).Return(true, nil)
	require.NoError(t, f.c.handleDelOvnLbSvc(rel))
	require.Empty(t, f.addresses.Reservations(rel.claimKey()))
	require.Empty(t, f.get("b").Annotations[util.RouterLBRuleVipsAnnotation])
	require.False(t, hasOvnLbSvcStatus(f.get("b")))
	require.Equal(t, []string{listenerIP}, f.held("pool", "a"))
	require.Equal(t, []string{listenerIP}, rel.addresses)
}

func TestServiceSharedFinalReleaseRetiresDeletedPeer(t *testing.T) {
	owner := sharedListenerService("a", 80, listenerIP)
	rel := newOvnLbSvcRelease(owner, util.DefaultVpc)
	legacy := servedService("legacy", 8080, map[string]string{util.RouterLBRuleVipsAnnotation: listenerIP})
	legacy.Spec.Type, legacy.Spec.LoadBalancerClass = corev1.ServiceTypeClusterIP, nil
	f := newLbFixture(t, []*corev1.Service{legacy}, lbExternalNetwork("public", "pool", "192.0.2.0/24", true))
	f.hold("pool", rel.claimKey(), listenerIP)
	f.c.config.ClusterTCPLoadBalancer = "tcp"
	vpc := &fabricv1.Vpc{ObjectMeta: metav1.ObjectMeta{Name: util.DefaultVpc}, Status: fabricv1.VpcStatus{TCPLoadBalancer: "tcp"}}
	require.NoError(t, f.fc.fakeInformers.vpcInformer.Informer().GetStore().Update(vpc))
	row := ovnnb.LoadBalancer{Name: "tcp", ExternalIDs: map[string]string{
		"vendor": util.VendorTag,
		ovs.LoadBalancerVipOwnerKeyPrefix + listenerIP + ":8081/default/a":      "uid-a||10.0.0.1:8080",
		ovs.LoadBalancerVipOwnerKeyPrefix + listenerIP + ":443/default/b":       "uid-b||10.0.0.2:8080",
		ovs.LoadBalancerVipOwnerKeyPrefix + listenerIP + ":8080/default/legacy": "uid-legacy||10.0.0.3:8080",
		ovs.LoadBalancerVipOwnerKeyPrefix + "192.0.2.55:443/default/other":      "uid-other||10.0.0.4:8080",
	}}
	// Both sharing Services disappeared, but the second delete is queued
	// behind the first one. A live legacy frontend and other IPs must survive.
	ovn := mockovs.NewMockNbClient(gomock.NewController(t))
	f.c.OVNNbClient = ovn
	ovn.EXPECT().LoadBalancerReleaseVip("tcp", listenerIP+":80", rel.key, string(rel.uid)).Return(true, nil).Times(2)
	// The first sweep may encounter the peer's error before this stale row.
	ovn.EXPECT().LoadBalancerReleaseVip("tcp", listenerIP+":8081", rel.key, string(rel.uid)).Return(true, nil).MaxTimes(2).MinTimes(1)
	ovn.EXPECT().ListLoadBalancers(gomock.Any()).DoAndReturn(func(filter func(*ovnnb.LoadBalancer) bool) ([]ovnnb.LoadBalancer, error) {
		require.True(t, filter(&row))
		return []ovnnb.LoadBalancer{row}, nil
	}).Times(2)
	ovn.EXPECT().LoadBalancerReleaseVip("tcp", listenerIP+":443", "default/b", "uid-b").Return(false, errors.New("peer withdrawal failed"))
	require.ErrorContains(t, f.c.handleDelOvnLbSvc(rel), "peer withdrawal failed")
	_, held := f.addresses.Held("pool", rel.claimKey())
	require.True(t, held)
	ovn.EXPECT().LoadBalancerReleaseVip("tcp", listenerIP+":443", "default/b", "uid-b").Return(true, nil)
	require.NoError(t, f.c.handleDelOvnLbSvc(rel))
	_, held = f.addresses.Held("pool", rel.claimKey())
	require.False(t, held)
}
