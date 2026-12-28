package controller

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/ovs"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

func registeredHandoffService(t *testing.T) *corev1.Service {
	t.Helper()
	t.Setenv("FABRIC_HANDOFF_PROVIDER", "edge")
	t.Setenv("FABRIC_HANDOFF_SERVICE_NAMESPACE", "ingress")
	t.Setenv("FABRIC_HANDOFF_SERVICE_NAME", "public")
	t.Setenv("FABRIC_HANDOFF_SERVICE_UID", "uid-public")
	t.Setenv("FABRIC_HANDOFF_SERVICE_IP", "192.0.2.2")
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "ingress", Name: "public", UID: "uid-public", ResourceVersion: "1",
			Annotations: map[string]string{
				util.VpcAnnotation:           util.DefaultVpc,
				util.LogicalRouterAnnotation: util.DefaultVpc,
				util.LogicalSwitchAnnotation: "default-subnet",
			},
		},
		Spec: corev1.ServiceSpec{
			Type:      corev1.ServiceTypeLoadBalancer,
			ClusterIP: "10.96.0.2", ClusterIPs: []string{"10.96.0.2"},
			LoadBalancerIP:        "192.0.2.2",
			Selector:              map[string]string{"app": "ingress"},
			ExternalTrafficPolicy: corev1.ServiceExternalTrafficPolicyLocal,
			Ports: []corev1.ServicePort{
				{Name: "http", Port: 80, TargetPort: intstr.FromInt32(80), Protocol: corev1.ProtocolTCP},
				{Name: "https", Port: 443, TargetPort: intstr.FromInt32(443), Protocol: corev1.ProtocolTCP},
			},
		},
		Status: corev1.ServiceStatus{LoadBalancer: corev1.LoadBalancerStatus{
			Ingress: []corev1.LoadBalancerIngress{{IP: "192.0.2.2"}},
		}},
	}
}

func TestHandoffServiceRegistration(t *testing.T) {
	svc := registeredHandoffService(t)
	svc.Annotations[util.RouterLBRuleVipsAnnotation] = "192.0.2.2"
	svc.Status.LoadBalancer.Ingress = append(svc.Status.LoadBalancer.Ingress, corev1.LoadBalancerIngress{IP: "192.0.2.3"})
	require.False(t, isOvnLbSvc(svc, true))
	require.ElementsMatch(t, []string{"10.96.0.2", "192.0.2.3"}, withoutHandoffIP(svc, getVipIps(svc)))
	require.Len(t, serviceVIPs(svc, util.DefaultVpc), 4)
	for name, value := range map[string]string{
		"FABRIC_HANDOFF_PROVIDER":          "",
		"FABRIC_HANDOFF_SERVICE_NAMESPACE": "default",
		"FABRIC_HANDOFF_SERVICE_NAME":      "another",
		"FABRIC_HANDOFF_SERVICE_UID":       "new-uid",
		"FABRIC_HANDOFF_SERVICE_IP":        "10.96.0.2",
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(name, value)
			require.Empty(t, handoffServiceIP(svc))
			require.True(t, isOvnLbSvc(svc, true))
			require.Len(t, serviceVIPs(svc, util.DefaultVpc), 6)
		})
	}
	svc.Spec.LoadBalancerClass = new("another.class")
	require.Empty(t, handoffServiceIP(svc))
}

func TestHandoffServiceReadyEndpoints(t *testing.T) {
	const key, uid = "ingress/public", "uid-public"
	svc := registeredHandoffService(t)
	vpc := &fabricv1.Vpc{ObjectMeta: metav1.ObjectMeta{Name: util.DefaultVpc}, Status: fabricv1.VpcStatus{TCPLoadBalancer: "tcp"}}
	f, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Services: []*corev1.Service{svc}, Vpcs: []*fabricv1.Vpc{vpc}})
	require.NoError(t, err)
	c := f.fakeController
	c.config.EnableLb, c.config.EnableOVNLBPreferLocal = true, true
	slice := sharedParentSlice(svc, map[string]int32{"http": 80, "https": 443}, "10.0.0.2")
	slice.Endpoints[0].Conditions.Ready = new(true)
	useSharedParentSlices(t, c, slice)
	ovn := f.mockOvnClient.EXPECT()
	const prefix = ovs.LoadBalancerVipOwnerKeyPrefix
	rows := []ovnnb.LoadBalancer{
		{Name: "tcp", ExternalIDs: map[string]string{
			prefix + "192.0.2.2:80/" + key:        uid + "||10.0.0.2:80",
			prefix + "192.0.2.2:443/" + key:       uid + "||10.0.0.2:443",
			prefix + "192.0.2.2:80/ingress/other": "another-uid||10.0.0.3:80",
			prefix + "192.0.2.2:53/" + key:        "previous-uid||10.0.0.3:53",
			prefix + "10.96.0.2:80/" + key:        uid + "||10.0.0.2:80",
		}},
		{Name: "old-session", ExternalIDs: map[string]string{
			prefix + "192.0.2.2:8080/" + key: uid + "||10.0.0.2:8080",
		}},
	}
	// A failed withdrawal must be retried, even when the Service was unchanged.
	ovn.ListLoadBalancers(gomock.Any()).Return(rows[1:], nil)
	ovn.LoadBalancerReleaseVip("old-session", "192.0.2.2:8080", key, uid).Return(false, errors.New("unavailable"))
	require.ErrorContains(t, c.handleUpdateEndpointSlice(key), "unavailable")
	ovn.ListLoadBalancers(gomock.Any()).Return(rows, nil)
	ovn.LoadBalancerReleaseVip("old-session", "192.0.2.2:8080", key, uid).Return(true, nil)
	expectClaims := func(ip string) {
		for _, port := range []string{":80", ":443"} {
			ovn.LoadBalancerClaimVip("tcp", ip+port, ovs.LoadBalancerVipClaim{
				Owner: key, UID: uid, Backends: []string{"10.0.0.2" + port},
			}).Return(nil)
		}
	}
	for _, port := range []string{":80", ":443"} {
		ovn.LoadBalancerReleaseVip("tcp", "192.0.2.2"+port, key, uid).Return(true, nil)
	}
	expectClaims("10.96.0.2")
	require.NoError(t, c.handleUpdateEndpointSlice(key))
	// After a restart no recorded external claims remain. Ready endpoints
	// still reconcile ClusterIP and cannot recreate the external VIP.
	ovn.ListLoadBalancers(gomock.Any()).Return(nil, nil)
	expectClaims("10.96.0.2")
	require.NoError(t, c.handleUpdateEndpointSlice(key))
	// Rollback restores ordinary ingress reconciliation without editing the Service.
	t.Setenv("FABRIC_HANDOFF_PROVIDER", "")
	c.config.EnableOVNLBPreferLocal = false
	expectClaims("10.96.0.2")
	expectClaims("192.0.2.2")
	require.NoError(t, c.handleUpdateEndpointSlice(key))
}
