package controller

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	mockovs "github.com/cloudyfolks-io/fabric/mocks/pkg/ovs"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/ovs"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

func TestServiceLegacyListenerMovesBeforeEndpointUpdate(t *testing.T) {
	const oldRow, newRow = "vpc-old-tcp-load", "vpc-new-tcp-load"
	svc := sharedListenerService("web", 443, listenerIP)
	delete(svc.Annotations, util.VpcAnnotation)
	svc.Status.Conditions[0].Message = "assigned " + listenerIP + " from pool public"
	svc.Generation++
	svc.Spec.Ports[0].Port = 8443
	f := newLbFixture(t, []*corev1.Service{svc})
	target := &fabricv1.Vpc{ObjectMeta: metav1.ObjectMeta{Name: "new"}, Status: fabricv1.VpcStatus{TCPLoadBalancer: newRow}}
	require.NoError(t, f.fc.fakeInformers.vpcInformer.Informer().GetStore().Add(target))
	row := ovnnb.LoadBalancer{Name: oldRow, ExternalIDs: map[string]string{
		ovs.LoadBalancerVipOwnerKeyPrefix + listenerIP + ":443/default/web": "uid-web||10.0.0.1:8080",
		ovs.LoadBalancerVipOwnerKeyPrefix + listenerIP + ":80/default/peer": "uid-peer||10.0.0.2:8080",
		ovs.LoadBalancerVipOwnerKeyPrefix + "192.0.2.11:443/default/web":    "uid-web||10.0.0.1:8080",
	}}
	ovn := mockovs.NewMockNbClient(gomock.NewController(t))
	f.c.OVNNbClient = ovn
	ovn.EXPECT().GetLoadBalancer(newRow, true).Return(nil, nil).Times(2)
	ovn.EXPECT().ListLoadBalancers(gomock.Any()).DoAndReturn(func(matches func(*ovnnb.LoadBalancer) bool) ([]ovnnb.LoadBalancer, error) {
		require.True(t, matches(&row))
		require.False(t, matches(&ovnnb.LoadBalancer{Name: newRow, ExternalIDs: row.ExternalIDs}))
		return []ovnnb.LoadBalancer{row}, nil
	}).Times(2)
	ovn.EXPECT().LoadBalancerReleaseVip(oldRow, listenerIP+":443", "default/web", "uid-web").Return(false, errors.New("unavailable"))
	_, err := f.c.updateOvnLbSvcStatus(svc, []string{listenerIP}, "public", target.Name)
	require.ErrorContains(t, err, "unavailable")
	require.Nil(t, meta.FindStatusCondition(f.get("web").Status.Conditions, ovnLbSvcAllocatedCondition))
	ovn.EXPECT().LoadBalancerReleaseVip(oldRow, listenerIP+":443", "default/web", "uid-web").Return(true, nil)
	granted, err := f.c.updateOvnLbSvcStatus(svc, []string{listenerIP}, "public", target.Name)
	require.NoError(t, err)
	require.Equal(t, "TCP/8443", acceptedServiceListeners(granted).String())
	require.Equal(t, target.Name, serviceAllocationVpc(granted))
}

func TestServiceLegacyRouterAndAddressMove(t *testing.T) {
	const oldRow, next, cluster = "vpc-old-tcp-load", "192.0.2.11", "10.96.0.42"
	for _, shared := range []bool{false, true} {
		name := "last user"
		svc := sharedListenerService("web", 443, listenerIP)
		svc.Spec.ClusterIP = cluster
		svc.Annotations[util.LoadBalancerIPsAnnotation] = next
		svc.Annotations[util.RouterLBRuleVipsAnnotation] = listenerIP
		svc.Status.Conditions[0].Message = "assigned " + listenerIP + " from pool public"
		services := []*corev1.Service{svc}
		if shared {
			name = "surviving peer"
			services = append(services, sharedListenerService("peer", 80, listenerIP))
		}
		t.Run(name, func(t *testing.T) {
			f := newLbFixture(t, services, lbExternalNetwork("public", "pool", "192.0.2.0/24", true))
			rel := newOvnLbSvcRelease(svc, util.DefaultVpc)
			require.Equal(t, util.DefaultVpc, rel.vpc)
			require.False(t, rel.unknownPorts)
			f.hold("pool", rel.claimKey(), listenerIP)
			f.hold("pool", rel.moveKey(), next)
			row := ovnnb.LoadBalancer{Name: oldRow, ExternalIDs: map[string]string{
				"vendor": util.VendorTag,
				ovs.LoadBalancerVipOwnerKeyPrefix + listenerIP + ":443/default/web": "uid-web||10.0.0.1:8080",
				ovs.LoadBalancerVipOwnerKeyPrefix + cluster + ":443/default/web":    "uid-web||10.0.0.1:8080",
				ovs.LoadBalancerVipOwnerKeyPrefix + next + ":443/default/web":       "uid-web||10.0.0.1:8080",
			}}
			if shared {
				row.ExternalIDs[ovs.LoadBalancerVipOwnerKeyPrefix+listenerIP+":80/default/peer"] = "uid-peer||10.0.0.2:8080"
			}
			ovn := mockovs.NewMockNbClient(gomock.NewController(t))
			f.c.OVNNbClient = ovn
			ovn.EXPECT().ListLoadBalancers(gomock.Any()).DoAndReturn(func(matches func(*ovnnb.LoadBalancer) bool) ([]ovnnb.LoadBalancer, error) {
				require.True(t, matches(&row))
				return []ovnnb.LoadBalancer{row}, nil
			}).Times(2)
			ovn.EXPECT().LoadBalancerReleaseVip(oldRow, listenerIP+":443", rel.key, string(rel.uid)).Return(false, errors.New("old router unavailable"))
			require.ErrorContains(t, f.c.withdrawOvnLbSvc(rel, true), "old router unavailable")
			require.Equal(t, []string{listenerIP}, f.held("pool", "web"))
			require.Equal(t, []string{listenerIP}, serviceAddresses(f.get("web")))
			ovn.EXPECT().LoadBalancerReleaseVip(oldRow, listenerIP+":443", rel.key, string(rel.uid)).Return(true, nil)
			require.NoError(t, f.c.withdrawOvnLbSvc(rel, true))
			require.Empty(t, f.held("pool", "web"))
			require.Empty(t, serviceAddresses(f.get("web")))
			require.Equal(t, []string{next}, f.held("pool", "web/next"))
			if shared {
				require.Equal(t, []string{listenerIP}, f.held("pool", "peer"))
			}
		})
	}
}

func TestServiceDeletionFindsClusterIPAfterRefusedMove(t *testing.T) {
	const cluster = "10.96.0.42"
	svc := sharedListenerService("web", 80, listenerIP)
	svc.Spec.ClusterIP = cluster
	svc.Annotations[util.VpcAnnotation] = "new"
	setOvnLbSvcAllocation(svc, []string{listenerIP}, svc.Generation)
	meta.FindStatusCondition(svc.Status.Conditions, ovnLbSvcAllocatedCondition).Message += " on TCP/80 in " + util.DefaultVpc
	f := newLbFixture(t, nil, lbExternalNetwork("public", "pool", "192.0.2.0/24", true))
	rel := newOvnLbSvcRelease(svc, util.DefaultVpc)
	require.Equal(t, util.DefaultVpc, rel.vpc)
	f.hold("pool", rel.claimKey(), listenerIP)
	// B's ClusterIP is on the new router. The external IP was never
	// approved there. The final snapshot can even omit the ClusterIP.
	rel.clusterIPs = nil
	row := ovnnb.LoadBalancer{Name: "vpc-new-tcp-load", ExternalIDs: map[string]string{
		"vendor": util.VendorTag,
		ovs.LoadBalancerVipOwnerKeyPrefix + cluster + ":80/default/web":  "uid-web||10.1.0.1:8080",
		ovs.LoadBalancerVipOwnerKeyPrefix + cluster + ":443/default/web": "replacement||10.1.0.2:8080",
	}}
	ovn := mockovs.NewMockNbClient(gomock.NewController(t))
	f.c.OVNNbClient = ovn
	ovn.EXPECT().ListLoadBalancers(gomock.Any()).DoAndReturn(func(matches func(*ovnnb.LoadBalancer) bool) ([]ovnnb.LoadBalancer, error) {
		require.True(t, matches(&row))
		return []ovnnb.LoadBalancer{row}, nil
	}).Times(2)
	ovn.EXPECT().LoadBalancerReleaseVip(row.Name, cluster+":80", rel.key, string(rel.uid)).Return(false, errors.New("cleanup failed"))
	require.ErrorContains(t, f.c.handleDelOvnLbSvc(rel), "cleanup failed")
	_, held := f.addresses.Held("pool", rel.claimKey())
	require.True(t, held)
	ovn.EXPECT().LoadBalancerReleaseVip(row.Name, cluster+":80", rel.key, string(rel.uid)).Return(true, nil)
	require.NoError(t, f.c.handleDelOvnLbSvc(rel))
	_, held = f.addresses.Held("pool", rel.claimKey())
	require.False(t, held)
}

func TestServiceGCDiscardsFormerBorrowerMirror(t *testing.T) {
	svc := sharedListenerService("web", 80)
	svc.Spec.Type, svc.Spec.LoadBalancerClass = corev1.ServiceTypeClusterIP, nil
	svc.Spec.ClusterIP = "10.96.0.10"
	svc.Annotations[util.RouterLBRuleVipsAnnotation] = listenerIP
	f := newLbFixture(t, []*corev1.Service{svc})
	active := f.c.activeServiceVIPs([]*corev1.Service{svc})
	vip := serviceVIP{vpc: util.DefaultVpc, protocol: corev1.ProtocolTCP, socket: listenerIP + ":80"}
	require.False(t, serviceVIPActive(active, vip))
	vip.socket = svc.Spec.ClusterIP + ":80"
	require.True(t, serviceVIPActive(active, vip))
	svc = svc.DeepCopy()
	svc.Spec.ClusterIP = corev1.ClusterIPNone
	vip.socket = listenerIP + ":80"
	require.True(t, serviceVIPActive(f.c.activeServiceVIPs([]*corev1.Service{svc}), vip))
}
