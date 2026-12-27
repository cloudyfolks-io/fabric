package controller

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	mockovs "github.com/cloudyfolks-io/fabric/mocks/pkg/ovs"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/ovs"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

func TestServiceSharedReleaseWaitsForEndpointWriter(t *testing.T) {
	a := sharedListenerService("a", 80, listenerIP)
	b := sharedListenerService("b", 443, listenerIP)
	setOvnLbSvcAllocation(b, []string{listenerIP}, b.Generation)
	meta.FindStatusCondition(b.Status.Conditions, ovnLbSvcAllocatedCondition).Message += " on TCP/443 in " + util.DefaultVpc
	f := newLbFixture(t, []*corev1.Service{a, b}, lbExternalNetwork("public", "pool", "192.0.2.0/24", true))
	rel := newOvnLbSvcRelease(a, util.DefaultVpc)
	f.hold("pool", rel.claimKey(), listenerIP)
	f.c.config.ClusterTCPLoadBalancer = "tcp"
	vpc := &fabricv1.Vpc{ObjectMeta: metav1.ObjectMeta{Name: util.DefaultVpc}, Status: fabricv1.VpcStatus{TCPLoadBalancer: "tcp"}}
	require.NoError(t, f.fc.fakeInformers.vpcInformer.Informer().GetStore().Update(vpc))
	useSharedParentSlices(t, f.c, sharedParentSlice(b, map[string]int32{"": 8080}, "10.0.0.2"))

	client := f.c.config.KubeClient.(*fake.Clientset)
	client.PrependReactor("get", "services", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if action.(k8stesting.GetAction).GetName() == b.Name && f.c.serviceClaimMutex.TryLock() {
			f.c.serviceClaimMutex.Unlock()
			return true, nil, errors.New("withdrawal could run after the live Service read")
		}
		return false, nil, nil
	})
	ovn := mockovs.NewMockNbClient(gomock.NewController(t))
	f.c.OVNNbClient = ovn
	done := make(chan error, 1)
	claim := ovs.LoadBalancerVipClaim{Owner: "default/b", UID: string(b.UID), Backends: []string{"10.0.0.2:8080"}}
	ovn.EXPECT().LoadBalancerClaimVip("tcp", listenerIP+":443", claim).DoAndReturn(func(string, string, ovs.LoadBalancerVipClaim) error {
		// Pause B just before the OVN transaction. Both Services disappear,
		// and A's withdrawal must collect B's record before freeing the IP.
		if f.c.serviceClaimMutex.TryLock() {
			f.c.serviceClaimMutex.Unlock()
			return errors.New("withdrawal could interleave a stale OVN write")
		}
		require.True(t, f.c.serviceClaimMutex.TryRLock(), "other endpoint writers can still run")
		f.c.serviceClaimMutex.RUnlock()
		services := client.CoreV1().Services("default")
		require.NoError(t, services.Delete(t.Context(), a.Name, metav1.DeleteOptions{}))
		require.NoError(t, services.Delete(t.Context(), b.Name, metav1.DeleteOptions{}))
		go func() { done <- f.c.withdrawOvnLbSvc(rel, false) }()
		// A queued writer excludes new readers, so the failed TryRLock
		// confirms that withdrawal has reached the lock.
		require.Eventually(t, func() bool {
			if !f.c.serviceClaimMutex.TryRLock() {
				return true
			}
			f.c.serviceClaimMutex.RUnlock()
			return false
		}, 5*time.Second, time.Millisecond)
		require.Equal(t, []string{listenerIP}, f.held("pool", "a"))
		return nil
	})
	row := ovnnb.LoadBalancer{Name: "tcp", ExternalIDs: map[string]string{
		"vendor": util.VendorTag,
		ovs.LoadBalancerVipOwnerKeyPrefix + listenerIP + ":443/default/b": "uid-b||10.0.0.2:8080",
	}}
	ovn.EXPECT().ListLoadBalancers(gomock.Any()).Return([]ovnnb.LoadBalancer{row}, nil).AnyTimes()
	ovn.EXPECT().LoadBalancerReleaseVip("tcp", listenerIP+":80", rel.key, string(rel.uid)).Return(true, nil).AnyTimes()
	ovn.EXPECT().LoadBalancerReleaseVip("tcp", listenerIP+":443", claim.Owner, claim.UID).DoAndReturn(func(string, string, string, string) (bool, error) {
		if _, held := f.addresses.Held("pool", rel.claimKey()); !held {
			return false, errors.New("shared IP released before the peer's listener")
		}
		return true, nil
	})
	require.NoError(t, f.c.handleUpdateEndpointSlice("default/b"))
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("withdrawal did not resume after the endpoint write")
	}
	require.Empty(t, f.held("pool", "a"))
}

func TestServiceClusterIPEndpointsSkipSharedReservationLock(t *testing.T) {
	svc := makeLbSvc("default", "web", nil, corev1.ServiceTypeClusterIP)
	svc.Annotations = map[string]string{util.VpcAnnotation: util.DefaultVpc}
	svc.Spec.ClusterIP = "10.96.0.42"
	svc.Spec.Ports = []corev1.ServicePort{{Protocol: corev1.ProtocolTCP, Port: 80}}
	f := newLbFixture(t, []*corev1.Service{svc})
	vpc := &fabricv1.Vpc{ObjectMeta: metav1.ObjectMeta{Name: util.DefaultVpc}, Status: fabricv1.VpcStatus{TCPLoadBalancer: "tcp"}}
	require.NoError(t, f.fc.fakeInformers.vpcInformer.Informer().GetStore().Update(vpc))
	useSharedParentSlices(t, f.c, sharedParentSlice(svc, map[string]int32{"": 8080}, "10.0.0.2"))
	f.fc.mockOvnClient.EXPECT().LoadBalancerClaimVip("tcp", "10.96.0.42:80", gomock.Any()).DoAndReturn(func(string, string, ovs.LoadBalancerVipClaim) error {
		require.True(t, f.c.serviceClaimMutex.TryLock(), "an ordinary ClusterIP must not hold up shared IP transfers")
		f.c.serviceClaimMutex.Unlock()
		return nil
	})
	require.NoError(t, f.c.handleUpdateEndpointSlice("default/web"))
}
