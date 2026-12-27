package controller

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/ovs"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

const fixtureVIP = "192.0.2.15"

func fixtureVIPService(name, vpc string, protocol v1.Protocol, port int32) *v1.Service {
	return &v1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "project", UID: types.UID(name + "-uid"), ResourceVersion: "2", Annotations: map[string]string{
			util.VpcAnnotation: vpc, util.SwitchLBRuleVipsAnnotation: fixtureVIP,
		}},
		Spec: v1.ServiceSpec{ClusterIP: v1.ClusterIPNone, Ports: []v1.ServicePort{{Protocol: protocol, Port: port}}},
	}
}

func TestServiceVIPMoveRetiresThePreviousVPCSocket(t *testing.T) {
	current := fixtureVIPService("database", "target", v1.ProtocolTCP, 6432)
	current.Annotations[util.LogicalRouterAnnotation] = "target"
	previous := current.DeepCopy()
	previous.ResourceVersion = "1"
	previous.Annotations[util.VpcAnnotation] = "legacy"
	otherPort := fixtureVIPService("other-port", "legacy", v1.ProtocolTCP, 6433)
	otherProtocol := fixtureVIPService("other-protocol", "legacy", v1.ProtocolUDP, 6432)
	otherSession := fixtureVIPService("other-session", "legacy", v1.ProtocolTCP, 6432)
	otherSession.Spec.SessionAffinity = v1.ServiceAffinityClientIP
	fixture, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Services: []*v1.Service{current, otherPort, otherProtocol, otherSession},
		Vpcs: []*fabricv1.Vpc{
			{ObjectMeta: metav1.ObjectMeta{Name: "legacy"}, Status: fabricv1.VpcStatus{
				TCPLoadBalancer: "legacy-tcp", TCPSessionLoadBalancer: "legacy-tcp-session", UDPLoadBalancer: "legacy-udp",
			}},
			{ObjectMeta: metav1.ObjectMeta{Name: "target"}, Status: fabricv1.VpcStatus{TCPLoadBalancer: "target-tcp"}},
		},
	})
	require.NoError(t, err)
	controller := fixture.fakeController
	controller.config.EnableLb = true
	controller.svcKeyMutex = controller.podKeyMutex
	controller.updateServiceQueue = newTypedRateLimitingQueue[*updateSvcObject]("UpdateService", nil)
	controller.addOrUpdateEndpointSliceQueue = newTypedRateLimitingQueue[string]("EndpointSlice", nil)
	t.Cleanup(controller.updateServiceQueue.ShutDown)
	t.Cleanup(controller.addOrUpdateEndpointSliceQueue.ShutDown)
	// The Service withdraws its own record from the rows it no longer
	// declares. The other port, protocol and affinity users are not named in
	// any call, and the row the Service still declares (target-tcp) is skipped.
	for _, lb := range []string{"legacy-tcp", "legacy-tcp-session", "vpc-target-tcp-sess-load"} {
		fixture.mockOvnClient.EXPECT().LoadBalancerReleaseVip(lb, "192.0.2.15:6432", "project/database", "database-uid").Return(lb == "legacy-tcp", nil)
	}

	controller.enqueueUpdateService(previous, current)
	require.Equal(t, 1, controller.updateServiceQueue.Len())
	item, shutdown := controller.updateServiceQueue.Get()
	require.False(t, shutdown)
	defer controller.updateServiceQueue.Done(item)
	require.NoError(t, controller.handleUpdateService(item))
	require.Equal(t, 1, controller.addOrUpdateEndpointSliceQueue.Len())
}

func TestServiceVIPDeletionCleansBothInterruptedMoveScopes(t *testing.T) {
	retired := fixtureVIPService("database", "legacy", v1.ProtocolTCP, 6432)
	retired.Annotations[util.LogicalRouterAnnotation] = "destination"
	overlap := fixtureVIPService("overlap", "target", v1.ProtocolTCP, 6432)
	delete(overlap.Annotations, util.SwitchLBRuleVipsAnnotation)
	overlap.Spec.ClusterIP = fixtureVIP
	fixture, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Services: []*v1.Service{overlap},
		Vpcs: []*fabricv1.Vpc{
			{ObjectMeta: metav1.ObjectMeta{Name: "legacy"}, Status: fabricv1.VpcStatus{
				TCPLoadBalancer: "legacy-tcp", TCPSessionLoadBalancer: "legacy-tcp-session",
			}},
			{ObjectMeta: metav1.ObjectMeta{Name: "destination"}},
		},
	})
	require.NoError(t, err)
	controller := fixture.fakeController
	controller.config.EnableLb = true
	controller.svcKeyMutex = controller.podKeyMutex
	controller.deleteServiceQueue = newTypedRateLimitingQueue[*vpcService]("DeleteService", nil)
	t.Cleanup(controller.deleteServiceQueue.ShutDown)
	for _, lb := range []string{"legacy-tcp", "legacy-tcp-session", "vpc-destination-tcp-load", "vpc-destination-tcp-sess-load"} {
		fixture.mockOvnClient.EXPECT().LoadBalancerReleaseVip(lb, "192.0.2.15:6432", "project/database", "database-uid").Return(true, nil).Times(2)
	}

	controller.enqueueDeleteService(retired)
	require.Equal(t, 2, controller.deleteServiceQueue.Len())
	for range 2 {
		item, shutdown := controller.deleteServiceQueue.Get()
		require.False(t, shutdown)
		require.NoError(t, controller.handleDeleteService(item))
		controller.deleteServiceQueue.Done(item)
	}
	require.NoError(t, controller.handleUpdateService(&updateSvcObject{key: "project/database", previous: retired}))
}

func TestServiceVIPDeletionUsesTheConfiguredDefaultForAnUnannotatedService(t *testing.T) {
	retired := fixtureVIPService("unannotated", "", v1.ProtocolTCP, 6432)
	delete(retired.Annotations, util.SwitchLBRuleVipsAnnotation)
	retired.Spec.ClusterIP = fixtureVIP
	fixture, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Vpcs: []*fabricv1.Vpc{{ObjectMeta: metav1.ObjectMeta{Name: util.DefaultVpc}}},
	})
	require.NoError(t, err)
	controller := fixture.fakeController
	controller.config.EnableLb = true
	controller.config.ClusterTCPLoadBalancer = "custom-default-tcp"
	controller.svcKeyMutex = controller.podKeyMutex
	controller.deleteServiceQueue = newTypedRateLimitingQueue[*vpcService]("DeleteService", nil)
	t.Cleanup(controller.deleteServiceQueue.ShutDown)
	fixture.mockOvnClient.EXPECT().LoadBalancerReleaseVip("custom-default-tcp", "192.0.2.15:6432", "project/unannotated", "unannotated-uid").Return(true, nil)

	controller.enqueueDeleteService(retired)
	require.Equal(t, 1, controller.deleteServiceQueue.Len())
	item, shutdown := controller.deleteServiceQueue.Get()
	require.False(t, shutdown)
	defer controller.deleteServiceQueue.Done(item)
	require.NoError(t, controller.handleDeleteService(item))
}

func TestLoadBalancerGCScopesVIPsByVPCAndPreservesPendingMoves(t *testing.T) {
	current := fixtureVIPService("moved", "target", v1.ProtocolTCP, 6432)
	transition := fixtureVIPService("moving", "legacy", v1.ProtocolTCP, 6433)
	transition.Annotations[util.LogicalRouterAnnotation] = "target"
	unresolved := fixtureVIPService("unresolved", "", v1.ProtocolTCP, 6434)
	fixture, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Services: []*v1.Service{current, transition, unresolved},
		Vpcs: []*fabricv1.Vpc{
			{ObjectMeta: metav1.ObjectMeta{Name: "legacy"}},
			{ObjectMeta: metav1.ObjectMeta{Name: "target"}, Status: fabricv1.VpcStatus{TCPLoadBalancer: "target-tcp"}},
		},
	})
	require.NoError(t, err)
	fixture.fakeController.config.EnableLb = true

	record := func(port, owner, uid string) (string, string) {
		return ovs.LoadBalancerVipOwnerKeyPrefix + "192.0.2.15:" + port + "/project/" + owner, uid + "||backend:80"
	}
	row := func() *ovnnb.LoadBalancer {
		lb := &ovnnb.LoadBalancer{
			Vips: map[string]string{
				"192.0.2.15:6432": "backend:80", "192.0.2.15:6433": "backend:80", "192.0.2.15:6434": "backend:80",
				"192.0.2.15:6435": "backend:80", "192.0.2.15:6436": "backend:80",
				// Programmed before records existed, or by someone else.
				"192.0.2.15:7000": "backend:80",
			},
			ExternalIDs: map[string]string{"vendor": util.VendorTag},
		}
		for _, entry := range [][3]string{
			{"6432", "moved", "moved-uid"},
			{"6433", "moving", "moving-uid"},
			{"6434", "unresolved", "unresolved-uid"},
			{"6435", "deleted", "deleted-uid"},
			{"6436", "moved", "uid-of-a-replaced-service"},
		} {
			key, value := record(entry[0], entry[1], entry[2])
			lb.ExternalIDs[key] = value
		}
		return lb
	}
	for _, name := range []string{"vpc-legacy-tcp-load", "target-tcp"} {
		fixture.mockOvnClient.EXPECT().GetLoadBalancer(name, true).Return(row(), nil)
		// A Service that is gone or was replaced no longer backs its record.
		fixture.mockOvnClient.EXPECT().LoadBalancerReleaseVip(name, "192.0.2.15:6435", "project/deleted", "deleted-uid").Return(true, nil)
		fixture.mockOvnClient.EXPECT().LoadBalancerReleaseVip(name, "192.0.2.15:6436", "project/moved", "uid-of-a-replaced-service").Return(true, nil)
	}
	// "moved" lives in the target VPC now: only its legacy record is stale.
	fixture.mockOvnClient.EXPECT().LoadBalancerReleaseVip("vpc-legacy-tcp-load", "192.0.2.15:6432", "project/moved", "moved-uid").Return(true, nil)
	fixture.mockOvnClient.EXPECT().GetLoadBalancer(gomock.Any(), true).Return(nil, nil).AnyTimes()
	fixture.mockOvnClient.EXPECT().DeleteLoadBalancers(gomock.Any()).DoAndReturn(func(doomed func(*ovnnb.LoadBalancer) bool) error {
		tagged := map[string]string{"vendor": util.VendorTag}
		require.True(t, doomed(&ovnnb.LoadBalancer{Name: "vpc-gone-tcp-load", ExternalIDs: tagged}))
		require.False(t, doomed(&ovnnb.LoadBalancer{Name: "target-tcp", ExternalIDs: tagged}))
		require.False(t, doomed(&ovnnb.LoadBalancer{Name: "vpc-gone-tcp-load"}), "a row without the vendor tag is not ours")
		return nil
	})
	// 192.0.2.15:7000 has no record: no call may name it, and the mock
	// rejects any LoadBalancerDeleteVip.
	require.NoError(t, fixture.fakeController.gcLoadBalancer())
}

func TestServiceStartupGCIgnoresLostIngressMirror(t *testing.T) {
	const old, foreign, cluster = "192.0.2.10", "192.0.2.20", "10.96.0.42"
	svc := servedService("web", 80, map[string]string{
		util.VpcAnnotation: util.DefaultVpc, util.RouterLBRuleVipsAnnotation: old,
	}, old)
	svc.Spec.ClusterIP = cluster
	setOvnLbSvcAllocation(svc, []string{old}, svc.Generation)
	svc.Status.LoadBalancer.Ingress[0].IP = foreign
	fixture, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Services: []*v1.Service{svc},
		Vpcs:     []*fabricv1.Vpc{{ObjectMeta: metav1.ObjectMeta{Name: util.DefaultVpc}, Status: fabricv1.VpcStatus{TCPLoadBalancer: "tcp"}}},
	})
	require.NoError(t, err)
	c := fixture.fakeController
	c.config.EnableLb, c.config.EnableOvnLbSvc = true, true
	lb := &ovnnb.LoadBalancer{Name: "tcp", Vips: map[string]string{}, ExternalIDs: map[string]string{"vendor": util.VendorTag}}
	for _, ip := range []string{old, cluster} {
		lb.Vips[ip+":80"] = "10.0.0.2:8080"
		lb.ExternalIDs[ovs.LoadBalancerVipOwnerKeyPrefix+ip+":80/default/web"] = string(svc.UID) + "||10.0.0.2:8080"
	}
	fixture.mockOvnClient.EXPECT().GetLoadBalancer("tcp", true).Return(lb, nil)
	fixture.mockOvnClient.EXPECT().GetLoadBalancer(gomock.Any(), true).Return(nil, nil).AnyTimes()
	fixture.mockOvnClient.EXPECT().LoadBalancerReleaseVip("tcp", old+":80", "default/web", string(svc.UID)).Return(true, nil)
	fixture.mockOvnClient.EXPECT().DeleteLoadBalancers(gomock.Any()).Return(nil)
	require.NoError(t, c.gcLoadBalancer())
}

func TestServiceReleaseFindsLegacyListenersAfterAnEdit(t *testing.T) {
	const old, other = "192.0.2.10", "192.0.2.20"
	svc := servedService("web", 80, nil, old)
	svc.Generation = 2
	svc.Status.Conditions[0].ObservedGeneration = 1
	svc.Status.Conditions[0].Message = "assigned " + old + " from pool public"
	rel := newOvnLbSvcRelease(svc, util.DefaultVpc)
	require.True(t, rel.unknownPorts)
	fixture, err := newFakeControllerWithOptions(t, &FakeControllerOptions{})
	require.NoError(t, err)
	lb := ovnnb.LoadBalancer{Name: "tcp", ExternalIDs: map[string]string{
		ovs.LoadBalancerVipOwnerKeyPrefix + old + ":443/default/web":    string(svc.UID) + "||10.0.0.1:8080",
		ovs.LoadBalancerVipOwnerKeyPrefix + old + ":80/default/sibling": "sibling||10.0.0.2:8080",
		ovs.LoadBalancerVipOwnerKeyPrefix + old + ":8443/default/web":   "replacement||10.0.0.3:8080",
		ovs.LoadBalancerVipOwnerKeyPrefix + other + ":443/default/web":  string(svc.UID) + "||10.0.0.1:8080",
	}}
	fixture.mockOvnClient.EXPECT().ListLoadBalancers(gomock.Any()).DoAndReturn(func(matches func(*ovnnb.LoadBalancer) bool) ([]ovnnb.LoadBalancer, error) {
		require.True(t, matches(&lb))
		return []ovnnb.LoadBalancer{lb}, nil
	})
	fixture.mockOvnClient.EXPECT().LoadBalancerReleaseVip("tcp", old+":443", "default/web", string(svc.UID)).Return(true, nil)
	require.NoError(t, fixture.fakeController.releaseServiceFrontends(nil, []string{old + ":80"}, rel))
}

func TestLoadBalancerGCDetachesDuplicateHealthChecksBeforeARollback(t *testing.T) {
	fixture, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Vpcs: []*fabricv1.Vpc{{ObjectMeta: metav1.ObjectMeta{Name: "target"}, Status: fabricv1.VpcStatus{TCPLoadBalancer: "target-tcp"}}},
	})
	require.NoError(t, err)
	fixture.fakeController.config.EnableLb = true

	// Two checks on the row may be two checks of one frontend, which v1.2.7's
	// startup GC cannot delete: the row is handed to the duplicate cleanup.
	fixture.mockOvnClient.EXPECT().GetLoadBalancer("target-tcp", true).Return(&ovnnb.LoadBalancer{
		Name:        "target-tcp",
		Vips:        map[string]string{"192.0.2.15:7000": "backend:80"},
		HealthCheck: []string{"check-1", "check-2"},
		ExternalIDs: map[string]string{"vendor": util.VendorTag},
	}, nil)
	fixture.mockOvnClient.EXPECT().LoadBalancerDetachDuplicateHealthChecks("target-tcp").Return(1, nil)
	// A row with at most one check has no duplicates to look for.
	fixture.mockOvnClient.EXPECT().GetLoadBalancer(gomock.Any(), true).Return(&ovnnb.LoadBalancer{
		HealthCheck: []string{"check-3"},
		ExternalIDs: map[string]string{"vendor": util.VendorTag},
	}, nil).AnyTimes()
	fixture.mockOvnClient.EXPECT().DeleteLoadBalancers(gomock.Any()).Return(nil)
	require.NoError(t, fixture.fakeController.gcLoadBalancer())
}
