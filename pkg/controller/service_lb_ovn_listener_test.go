package controller

import (
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/ovn-kubernetes/libovsdb/ovsdb"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	corelisters "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/ovs"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

const listenerIP = "192.0.2.10"

func sharedListenerService(name string, port int32, ips ...string) *corev1.Service {
	return servedService(name, port, map[string]string{
		util.LoadBalancerSharedIPAnnotation: "shared",
		util.VpcAnnotation:                  util.DefaultVpc,
		util.ServiceHealthCheck:             "false",
	}, ips...)
}

func (f *lbFixture) editListener(name string, port int32, protocol corev1.Protocol) *corev1.Service {
	f.t.Helper()
	svc := f.get(name)
	svc.Generation++
	svc.ResourceVersion = strconv.FormatInt(svc.Generation, 10)
	svc.Spec.Ports[0].Port, svc.Spec.Ports[0].Protocol = port, protocol
	updated, err := f.c.config.KubeClient.CoreV1().Services(svc.Namespace).Update(f.t.Context(), svc, metav1.UpdateOptions{})
	require.NoError(f.t, err)
	require.Eventually(f.t, func() bool {
		cached, err := f.c.servicesLister.Services(svc.Namespace).Get(name)
		return err == nil && cached.ResourceVersion == updated.ResourceVersion
	}, 5*time.Second, 10*time.Millisecond)
	return updated
}

func TestServiceSharedListenerRefusal(t *testing.T) {
	const cluster = "10.96.0.42"
	for _, policy := range []corev1.ServiceExternalTrafficPolicy{corev1.ServiceExternalTrafficPolicyCluster, corev1.ServiceExternalTrafficPolicyLocal} {
		t.Run(string(policy), func(t *testing.T) {
			a, b := sharedListenerService("a", 80, listenerIP), sharedListenerService("b", 443)
			a.Namespace = "alpha"
			b.Spec.ClusterIP, b.Spec.ExternalTrafficPolicy = cluster, policy
			c := sharedListenerService("c", 443)
			f := newLbFixture(t, []*corev1.Service{a, b, c}, lbExternalNetwork("public", "pool", "192.0.2.0/24", true))
			require.NoError(t, f.sync("b"))
			previous := f.get("b")
			require.Equal(t, []string{listenerIP}, serviceAddresses(previous))
			edited := f.editListener("b", 80, corev1.ProtocolTCP)
			f.c.deleteServiceQueue = newTypedRateLimitingQueue[*vpcService]("DeleteService", nil)
			t.Cleanup(f.c.deleteServiceQueue.ShutDown)
			f.c.enqueueUpdateService(previous, edited)
			require.Equal(t, 1, f.c.deleteServiceQueue.Len())
			cleanup, _ := f.c.deleteServiceQueue.Get()
			f.c.deleteServiceQueue.Done(cleanup)
			require.Equal(t, []string{cluster + ":443"}, cleanup.Vips)
			f.c.config.EnableOVNLBPreferLocal = true
			vpc := &fabricv1.Vpc{ObjectMeta: metav1.ObjectMeta{Name: util.DefaultVpc}, Status: fabricv1.VpcStatus{TCPLoadBalancer: "tcp"}}
			require.NoError(t, f.fc.fakeInformers.vpcInformer.Informer().GetStore().Update(vpc))
			useSharedParentSlices(t, f.c, sharedParentSlice(edited, map[string]int32{"": 8080}, "10.0.0.2"))
			claim := ovs.LoadBalancerVipClaim{Owner: "default/b", UID: string(b.UID), Backends: []string{"10.0.0.2:8080"}}
			if policy == corev1.ServiceExternalTrafficPolicyLocal {
				claim.IPPortMappings = map[string]string{}
			}
			// The mock rejects any claim, release, policy marker or mapping
			// mutation for A's listener, both before and after the refusal.
			f.fc.mockOvnClient.EXPECT().LoadBalancerClaimVip("tcp", cluster+":80", claim).Return(nil).Times(2)
			f.fc.mockOvnClient.EXPECT().LoadBalancerReleaseVip("tcp", listenerIP+":443", "default/b", string(b.UID)).Return(true, nil).Times(2)
			require.NoError(t, f.c.handleUpdateEndpointSlice("default/b"))
			require.ErrorContains(t, f.sync("b"), "alpha/a")
			require.Equal(t, reasonOvnLbSvcPortConflict, f.reason("b"))
			require.NoError(t, f.c.handleUpdateEndpointSlice("default/b"))

			held := f.get("b")
			require.Equal(t, "TCP/443", acceptedServiceListeners(held).String())
			_, err := serviceAddressUsers(a, []*corev1.Service{held}, []string{listenerIP})
			require.NoError(t, err, "A still owns TCP/80")
			require.ErrorContains(t, f.sync("c"), "default/b", "B still holds TCP/443")
			require.Empty(t, serviceAddresses(f.get("c")))
			active := f.c.activeServiceVIPs([]*corev1.Service{held})
			for socket, want := range map[string]bool{cluster + ":80": true, cluster + ":443": false, listenerIP + ":80": false, listenerIP + ":443": false} {
				require.Equal(t, want, serviceVIPActive(active, serviceVIP{vpc: util.DefaultVpc, protocol: corev1.ProtocolTCP, socket: socket}), socket)
			}
			require.Len(t, newOvnLbSvcRelease(held, util.DefaultVpc).ports, 2)
		})
	}
}

func TestServiceSharedListenerMoveAndReuse(t *testing.T) {
	a, b, c := sharedListenerService("a", 80, listenerIP), sharedListenerService("b", 443), sharedListenerService("c", 443)
	f := newLbFixture(t, []*corev1.Service{a, b, c}, lbExternalNetwork("public", "pool", "192.0.2.0/24", true))
	require.NoError(t, f.sync("b"))
	edited := f.editListener("b", 80, corev1.ProtocolUDP)
	before, err := f.c.serviceExternalPorts(edited)
	require.NoError(t, err)
	require.Empty(t, before, "the spec alone cannot grant UDP/80")

	vpc := &fabricv1.Vpc{ObjectMeta: metav1.ObjectMeta{Name: util.DefaultVpc}, Status: fabricv1.VpcStatus{TCPLoadBalancer: "tcp", UDPLoadBalancer: "udp"}}
	require.NoError(t, f.fc.fakeInformers.vpcInformer.Informer().GetStore().Update(vpc))
	ovn := f.fc.mockOvnClient.EXPECT()
	ovn.LogicalRouterUpdateLoadBalancers(util.DefaultVpc, ovsdb.MutateOperationInsert, "tcp", "udp").Return(nil).AnyTimes()
	old := ovs.LoadBalancerVipOwnerKeyPrefix + listenerIP + ":443/default/b"
	row := &ovnnb.LoadBalancer{ExternalIDs: map[string]string{
		ovs.LoadBalancerVipOwnerKeyPrefix + listenerIP + ":80/default/a": "uid-a||10.0.0.1:8080",
		old: "uid-b||10.0.0.2:8080",
	}}
	ovn.GetLoadBalancer("tcp", true).Return(row, nil).AnyTimes()
	ovn.GetLoadBalancer("udp", true).Return(nil, nil).AnyTimes()
	ovn.SetLoadBalancerHairpinSNATIP("tcp", "").Return(nil).AnyTimes()
	ovn.LoadBalancerReleaseVip("tcp", listenerIP+":443", "default/b", "uid-b").Return(false, errors.New("OVN unavailable"))
	require.ErrorContains(t, f.sync("b"), "OVN unavailable")
	require.Equal(t, "TCP/443", acceptedServiceListeners(f.get("b")).String())
	require.ErrorContains(t, f.sync("c"), "default/b")

	ovn.LoadBalancerReleaseVip("tcp", listenerIP+":443", "default/b", "uid-b").Return(true, nil)
	require.NoError(t, f.sync("b"))
	delete(row.ExternalIDs, old)
	accepted := f.get("b")
	require.Equal(t, "UDP/80", acceptedServiceListeners(accepted).String())
	// A status-only edit must wake the writer even with the same VIP mirror.
	require.Equal(t, 1, f.c.addOrUpdateEndpointSliceQueue.Len())
	key, shutdown := f.c.addOrUpdateEndpointSliceQueue.Get()
	require.False(t, shutdown)
	f.c.addOrUpdateEndpointSliceQueue.Done(key)
	accepted.ResourceVersion = "2"
	f.c.enqueueUpdateService(edited, accepted)
	require.Equal(t, 1, f.c.addOrUpdateEndpointSliceQueue.Len())
	f.c.config.EnableOVNLBPreferLocal = true
	useSharedParentSlices(t, f.c, sharedParentSlice(edited, map[string]int32{"": 8080}, "10.0.0.2"))
	ovn.SetLoadBalancerVIPExternalTrafficLocal("udp", listenerIP+":80", "").Return(nil)
	ovn.LoadBalancerDeleteIPPortMapping("udp", listenerIP+":80").Return(nil)
	ovn.LoadBalancerClaimVip("udp", listenerIP+":80", ovs.LoadBalancerVipClaim{
		Owner: "default/b", UID: string(b.UID), Backends: []string{"10.0.0.2:8080"},
	}).Return(nil)
	require.NoError(t, f.c.handleUpdateEndpointSlice("default/b"))
	require.NoError(t, f.sync("c"))
	require.Equal(t, []string{listenerIP}, serviceAddresses(f.get("c")))
}

func TestServiceSharedListenerAdmissionReadsLivePeers(t *testing.T) {
	// A would receive a conflicting grant if the informer were trusted.
	holder, joining := sharedListenerService("z", 80, listenerIP), sharedListenerService("a", 80)
	f := newLbFixture(t, []*corev1.Service{holder, joining}, lbExternalNetwork("public", "pool", "192.0.2.0/24", true))
	f.hold("pool", serviceOwnerOf(holder).claimKey(), listenerIP)
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	stale := holder.DeepCopy()
	stale.Spec.Ports[0].Port = 8080
	require.NoError(t, indexer.Add(stale))
	require.NoError(t, indexer.Add(joining))
	f.c.servicesLister = corelisters.NewServiceLister(indexer)
	require.ErrorContains(t, f.c.handleAddOrUpdateOvnLbSvc("default/a"), "default/z")
	require.Empty(t, serviceAddresses(f.get("a")))
	require.Equal(t, reasonOvnLbSvcPortConflict, f.reason("a"))
	require.Equal(t, []string{listenerIP}, f.held("pool", "z"))
	require.Empty(t, f.held("pool", "a"))
}

func TestServiceSharedClaimTransfersOnlyAfterPublication(t *testing.T) {
	first := sharedListenerService("z", 80, listenerIP)
	next := sharedListenerService("a", 443)
	third := sharedListenerService("c", 8080)
	f := newLbFixture(t, []*corev1.Service{first, next, third}, lbExternalNetwork("public", "pool", "192.0.2.0/24", true))
	f.hold("pool", serviceOwnerOf(first).claimKey(), listenerIP)
	// A grant can still fail after IPAM, before its status is durable.
	ips, err := f.c.claimServiceAddresses(t.Context(), next, lbExternalNetwork("public", "pool", "192.0.2.0/24", true), nil)
	require.NoError(t, err)
	require.Equal(t, []string{listenerIP}, ips)
	require.Equal(t, []string{listenerIP}, f.held("pool", "z"))
	require.Empty(t, f.held("pool", "a"))
	require.NoError(t, f.sync("a"))
	f.addresses.Fail(errors.New("IPAM unavailable"))
	require.ErrorContains(t, f.sync("a"), "IPAM unavailable")
	require.Equal(t, []string{listenerIP}, f.held("pool", "z"))
	f.addresses.Fail(nil)
	// The third Service sees two proven users. The current holder sorts
	// last, so the transfer must consider both before releasing either.
	require.NoError(t, f.sync("c"))
	require.Equal(t, []string{listenerIP}, f.held("pool", "a"))
	require.Empty(t, f.held("pool", "c"))
	require.Empty(t, f.held("pool", "z"))
	require.Equal(t, []string{listenerIP}, serviceAddresses(f.get("c")))
}

func TestServiceSharedClaimIgnoresFormerHolderInCache(t *testing.T) {
	for _, moved := range []bool{false, true} {
		t.Run(map[bool]string{false: "deleted", true: "moved"}[moved], func(t *testing.T) {
			former := sharedListenerService("a", 80, listenerIP)
			current := sharedListenerService("b", 443, listenerIP)
			setOvnLbSvcAllocation(current, []string{listenerIP}, current.Generation)
			meta.FindStatusCondition(current.Status.Conditions, ovnLbSvcAllocatedCondition).Message += " on TCP/443 in " + util.DefaultVpc
			live := []*corev1.Service{current}
			const otherIP = "192.0.2.11"
			if moved {
				live = append(live, sharedListenerService("a", 80, otherIP))
			}
			f := newLbFixture(t, live, lbExternalNetwork("public", "pool", "192.0.2.0/24", true))
			f.hold("pool", serviceOwnerOf(current).claimKey(), listenerIP)
			if moved {
				f.hold("pool", serviceOwnerOf(former).claimKey(), otherIP)
			}
			indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
			require.NoError(t, indexer.Add(former))
			require.NoError(t, indexer.Add(current))
			f.c.servicesLister = corelisters.NewServiceLister(indexer)
			require.NoError(t, f.c.handleAddOrUpdateOvnLbSvc("default/b"))
			require.Equal(t, []string{listenerIP}, f.held("pool", "b"))
			held, exists := f.addresses.Held("pool", serviceOwnerOf(former).claimKey())
			require.Equal(t, moved, exists)
			if moved {
				require.Equal(t, []string{otherIP}, held.Addresses)
			}
		})
	}
}

func TestServiceSharedClaimRefusesPartialDualStackOverlap(t *testing.T) {
	peer := sharedListenerService("a", 80, listenerIP, "2001:db8::1")
	svc := sharedListenerService("b", 443, listenerIP)
	_, err := serviceAddressUsers(svc, []*corev1.Service{peer}, serviceAddresses(svc))
	require.ErrorContains(t, err, "default/a")
}

func TestServiceSharedListenerEditDropsSharingKey(t *testing.T) {
	first := sharedListenerService("a", 443, listenerIP)
	peer := sharedListenerService("b", 80, listenerIP)
	setOvnLbSvcAllocation(first, []string{listenerIP}, first.Generation)
	allocation := meta.FindStatusCondition(first.Status.Conditions, ovnLbSvcAllocatedCondition)
	allocation.Message += " on TCP/443"
	delete(first.Annotations, util.LoadBalancerSharedIPAnnotation)
	first.Spec.Ports[0].Port = 80
	first.Generation++
	f := newLbFixture(t, []*corev1.Service{first, peer}, lbExternalNetwork("public", "pool", "192.0.2.0/24", true))
	f.hold("pool", serviceOwnerOf(first).claimKey(), listenerIP)
	// The peer has just received its grant and is absent from the cache.
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	require.NoError(t, indexer.Add(first))
	f.c.servicesLister = corelisters.NewServiceLister(indexer)
	require.ErrorContains(t, f.c.handleAddOrUpdateOvnLbSvc("default/a"), "default/b")
	require.Equal(t, "TCP/443", acceptedServiceListeners(f.get("a")).String())
	require.Equal(t, []string{listenerIP}, f.held("pool", "a"))
}

func TestServiceSharedListenerReadsPeersOncePerGrant(t *testing.T) {
	a, b := sharedListenerService("a", 80, listenerIP), sharedListenerService("b", 443)
	f := newLbFixture(t, []*corev1.Service{a, b}, lbExternalNetwork("public", "pool", "192.0.2.0/24", true))
	client := f.c.config.KubeClient.(*fake.Clientset)
	checkReads := func(want int) {
		t.Helper()
		client.ClearActions()
		require.NoError(t, f.sync("b"))
		lists := 0
		for _, action := range client.Actions() {
			if action.Matches("list", "services") {
				lists++
			}
		}
		require.Equal(t, want, lists)
	}
	checkReads(1)
	checkReads(0)
	f.editListener("b", 8443, corev1.ProtocolTCP)
	checkReads(1)
	checkReads(0)
}

func TestServiceSharedListenerUpgradeAndClass(t *testing.T) {
	for _, format := range []string{"pool public", "external network public", "UID-bound allocation"} {
		t.Run(format, func(t *testing.T) {
			a, b := sharedListenerService("a", 80, listenerIP), sharedListenerService("b", 443, listenerIP)
			if format == "UID-bound allocation" {
				setOvnLbSvcAllocation(b, []string{listenerIP}, b.Generation)
			} else {
				b.Status.Conditions[0].Message = "assigned " + listenerIP + " from " + format
			}
			f := newLbFixture(t, []*corev1.Service{a, b}, lbExternalNetwork("public", "pool", "192.0.2.0/24", true))
			ports, err := f.c.serviceExternalPorts(b)
			require.NoError(t, err)
			require.Equal(t, b.Spec.Ports, ports)
			edited := f.editListener("b", 80, "")
			ports, err = f.c.serviceExternalPorts(edited)
			require.NoError(t, err)
			require.Empty(t, ports, "an older generation proves no new shared listener")
			require.ErrorContains(t, f.sync("b"), "default/a")
			refused := f.get("b")
			require.Equal(t, []string{listenerIP}, serviceAddresses(refused))
			require.Empty(t, acceptedServiceListeners(refused).ports)
			require.NotNil(t, meta.FindStatusCondition(refused.Status.Conditions, ovnLbSvcAllocatedCondition))
			_, err = serviceAddressUsers(sharedListenerService("c", 443), []*corev1.Service{refused}, []string{listenerIP})
			require.ErrorContains(t, err, "until the listeners")
			refused.Spec.LoadBalancerClass = new("other.example/lb")
			ips, _, _ := f.c.serviceFrontendIPs(refused)
			require.Empty(t, ips)
			require.Empty(t, f.c.serviceExternalTrafficIPs(refused))
		})
	}
}

func TestServiceSharedListenerEvidence(t *testing.T) {
	svc := sharedListenerService("web", 80)
	svc.Spec.LoadBalancerClass = nil
	svc.Spec.SessionAffinity = corev1.ServiceAffinityClientIP
	svc.Spec.Ports = []corev1.ServicePort{
		{Name: "http", Port: 80}, {Name: "udp", Protocol: corev1.ProtocolUDP, Port: 80}, {Name: "sctp", Protocol: corev1.ProtocolSCTP, Port: 9000},
	}
	foreign := sharedListenerService("foreign", 80, listenerIP)
	foreign.Spec.LoadBalancerClass = new("other.example/lb")
	f := newLbFixture(t, []*corev1.Service{svc, foreign}, lbExternalNetwork("public", "pool", "192.0.2.0/24", true))
	f.c.config.DefaultLoadBalancerClass = true
	f.addresses.Add("pool", listenerIP)
	require.NoError(t, f.sync("web"))
	edited := f.get("web")
	require.Equal(t, "SCTP/9000,TCP/80,UDP/80 (ClientIP)", acceptedServiceListeners(edited).String())
	edited.Generation++
	edited.Spec.Ports[0].Name = "renamed"
	edited.Spec.Ports[1].Port = 81
	ports, err := f.c.serviceExternalPorts(edited)
	require.NoError(t, err)
	require.Equal(t, []corev1.ServicePort{edited.Spec.Ports[0], edited.Spec.Ports[2]}, ports)
	edited.Spec.SessionAffinity = corev1.ServiceAffinityNone
	ports, err = f.c.serviceExternalPorts(edited)
	require.NoError(t, err)
	require.Empty(t, ports, "an affinity edit needs approval on the new row")
	active := f.c.activeServiceVIPs([]*corev1.Service{edited})
	require.False(t, serviceVIPActive(active, serviceVIP{vpc: util.DefaultVpc, socket: listenerIP + ":80", protocol: corev1.ProtocolUDP, session: true}))

	edited.Spec.SessionAffinity = corev1.ServiceAffinityClientIP
	condition := meta.FindStatusCondition(edited.Status.Conditions, ovnLbSvcAllocatedCondition)
	condition.Message = serviceAllocationPrefix(edited) + listenerIP + " on TCP/80,UDP/65536 (ClientIP)"
	ports, err = f.c.serviceExternalPorts(edited)
	require.NoError(t, err)
	require.Empty(t, ports, "a malformed record cannot authorize even the valid prefix")
}

func TestServiceSharedListenerWaitsForPreviousOwner(t *testing.T) {
	svc := sharedListenerService("web", 80)
	f := newLbFixture(t, []*corev1.Service{svc})
	vpc := &fabricv1.Vpc{ObjectMeta: metav1.ObjectMeta{Name: util.DefaultVpc}, Status: fabricv1.VpcStatus{TCPSessionLoadBalancer: "tcp-session"}}
	require.NoError(t, f.fc.fakeInformers.vpcInformer.Informer().GetStore().Update(vpc))
	row := &ovnnb.LoadBalancer{ExternalIDs: map[string]string{
		ovs.LoadBalancerVipOwnerKeyPrefix + listenerIP + ":80/default/web": "previous-uid||10.0.0.1:8080",
	}}
	f.fc.mockOvnClient.EXPECT().GetLoadBalancer("tcp-session", true).Return(row, nil)
	require.ErrorContains(t, f.c.prepareServiceListeners(svc, []string{listenerIP}, util.DefaultVpc), "default/web")
}

func TestServiceListenerRetirementUsesResolvedVPC(t *testing.T) {
	const tenant = "tenant-router"
	svc := sharedListenerService("web", 443, listenerIP)
	delete(svc.Annotations, util.VpcAnnotation)
	setOvnLbSvcAllocation(svc, []string{listenerIP}, svc.Generation)
	meta.FindStatusCondition(svc.Status.Conditions, ovnLbSvcAllocatedCondition).Message += " on TCP/443 in " + tenant
	svc.Spec.Ports[0].Port = 8443
	svc.Generation++
	f := newLbFixture(t, []*corev1.Service{svc})
	vpc := &fabricv1.Vpc{ObjectMeta: metav1.ObjectMeta{Name: tenant}, Status: fabricv1.VpcStatus{TCPLoadBalancer: "tenant-tcp"}}
	require.NoError(t, f.fc.fakeInformers.vpcInformer.Informer().GetStore().Add(vpc))
	row := &ovnnb.LoadBalancer{ExternalIDs: map[string]string{
		ovs.LoadBalancerVipOwnerKeyPrefix + listenerIP + ":443/default/web": "uid-web||10.0.0.1:8080",
	}}
	// Allocation resolved the actual router before the endpoint worker could
	// repair the missing VPC annotation. A failed release must stop publication.
	ovn := f.fc.mockOvnClient.EXPECT()
	ovn.GetLoadBalancer("tenant-tcp", true).Return(row, nil).Times(2)
	ovn.LoadBalancerReleaseVip("tenant-tcp", listenerIP+":443", "default/web", string(svc.UID)).Return(false, errors.New("unavailable"))
	_, err := f.c.updateOvnLbSvcStatus(svc, []string{listenerIP}, "public", tenant)
	require.ErrorContains(t, err, "unavailable")
	require.Equal(t, "TCP/443", acceptedServiceListeners(f.get("web")).String())
	ovn.LoadBalancerReleaseVip("tenant-tcp", listenerIP+":443", "default/web", string(svc.UID)).Return(true, nil)
	granted, err := f.c.updateOvnLbSvcStatus(svc, []string{listenerIP}, "public", tenant)
	require.NoError(t, err)
	require.Equal(t, "TCP/8443", acceptedServiceListeners(granted).String())
	require.Equal(t, tenant, acceptedServiceListeners(granted).vpc)
	granted.Annotations[util.VpcAnnotation] = "unrelated"
	require.Equal(t, tenant, newOvnLbSvcRelease(granted, util.DefaultVpc).vpc)
	active := f.c.activeServiceVIPs([]*corev1.Service{granted})
	vip := serviceVIP{vpc: tenant, socket: listenerIP + ":8443", protocol: corev1.ProtocolTCP}
	require.True(t, serviceVIPActive(active, vip))
	vip.vpc = "unrelated"
	require.False(t, serviceVIPActive(active, vip))
}

func TestServiceRefusedListenerCannotOutliveItsEndpoints(t *testing.T) {
	svc := sharedListenerService("web", 80, listenerIP)
	setOvnLbSvcAllocation(svc, []string{listenerIP}, svc.Generation)
	meta.FindStatusCondition(svc.Status.Conditions, ovnLbSvcAllocatedCondition).Message += " on TCP/443 (ClientIP) in " + util.DefaultVpc
	svc.Generation++
	f := newLbFixture(t, []*corev1.Service{svc})
	vpc := &fabricv1.Vpc{ObjectMeta: metav1.ObjectMeta{Name: util.DefaultVpc}, Status: fabricv1.VpcStatus{
		TCPLoadBalancer: "tcp", TCPSessionLoadBalancer: "session",
	}}
	require.NoError(t, f.fc.fakeInformers.vpcInformer.Informer().GetStore().Update(vpc))
	// Reconcile from status alone, as after a restart with no EndpointSlices.
	useSharedParentSlices(t, f.c)
	ovn := f.fc.mockOvnClient.EXPECT()
	ovn.LoadBalancerReleaseVip("session", listenerIP+":443", "default/web", string(svc.UID)).Return(false, errors.New("unavailable"))
	require.ErrorContains(t, f.c.handleUpdateEndpointSlice("default/web"), "unavailable")
	ovn.LoadBalancerReleaseVip("session", listenerIP+":443", "default/web", string(svc.UID)).Return(true, nil)
	require.NoError(t, f.c.handleUpdateEndpointSlice("default/web"))
	require.Equal(t, []string{listenerIP}, serviceAddresses(f.get("web")))
}
