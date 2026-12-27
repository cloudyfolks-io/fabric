package controller

import (
	"testing"

	"github.com/ovn-kubernetes/libovsdb/ovsdb"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/set"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

func makeLbSvc(namespace, name string, class *string, svcType corev1.ServiceType) *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name, UID: types.UID("uid-" + name)},
		Spec: corev1.ServiceSpec{
			Type:              svcType,
			LoadBalancerClass: class,
		},
	}
}

func Test_isOvnLbSvc(t *testing.T) {
	fabricClass := util.LoadBalancerClass
	otherClass := "example.com/other"

	tests := []struct {
		name         string
		svc          *corev1.Service
		defaultClass bool
		want         bool
	}{
		{
			name: "nil service",
			svc:  nil,
			want: false,
		},
		{
			name: "cluster ip service",
			svc:  makeLbSvc("ns", "svc", nil, corev1.ServiceTypeClusterIP),
			want: false,
		},
		{
			name: "fabric class",
			svc:  makeLbSvc("ns", "svc", &fabricClass, corev1.ServiceTypeLoadBalancer),
			want: true,
		},
		{
			name: "other class",
			svc:  makeLbSvc("ns", "svc", &otherClass, corev1.ServiceTypeLoadBalancer),
			want: false,
		},
		{
			name:         "other class with default claim",
			svc:          makeLbSvc("ns", "svc", &otherClass, corev1.ServiceTypeLoadBalancer),
			defaultClass: true,
			want:         false,
		},
		{
			name: "no class without default claim",
			svc:  makeLbSvc("ns", "svc", nil, corev1.ServiceTypeLoadBalancer),
			want: false,
		},
		{
			name:         "no class with default claim",
			svc:          makeLbSvc("ns", "svc", nil, corev1.ServiceTypeLoadBalancer),
			defaultClass: true,
			want:         true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, isOvnLbSvc(tt.svc, tt.defaultClass))
		})
	}
}

func Test_servicePortsOverlap(t *testing.T) {
	tcp80 := corev1.ServicePort{Port: 80, Protocol: corev1.ProtocolTCP}
	tcp443 := corev1.ServicePort{Port: 443, Protocol: corev1.ProtocolTCP}
	udp80 := corev1.ServicePort{Port: 80, Protocol: corev1.ProtocolUDP}
	defaulted80 := corev1.ServicePort{Port: 80}

	tests := []struct {
		name string
		a    []corev1.ServicePort
		b    []corev1.ServicePort
		want bool
	}{
		{"disjoint ports", []corev1.ServicePort{tcp80}, []corev1.ServicePort{tcp443}, false},
		{"same port same protocol", []corev1.ServicePort{tcp80}, []corev1.ServicePort{tcp80}, true},
		{"same port different protocol", []corev1.ServicePort{tcp80}, []corev1.ServicePort{udp80}, false},
		{"empty protocol defaults to tcp", []corev1.ServicePort{defaulted80}, []corev1.ServicePort{tcp80}, true},
		{"empty sets", nil, nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, servicePortsOverlap(tt.a, tt.b))
		})
	}
}

func Test_splitRequestedLbIPs(t *testing.T) {
	tests := []struct {
		name       string
		annotation string
		cidrBlock  string
		wantV4     string
		wantV6     string
		wantErr    bool
	}{
		{"empty", "", "10.10.0.0/24", "", "", false},
		{"single v4", "10.10.0.5", "10.10.0.0/24", "10.10.0.5", "", false},
		{"dual stack", "10.10.0.5,fd00::5", "10.10.0.0/24,fd00::/64", "10.10.0.5", "fd00::5", false},
		{"outside cidr", "192.168.0.5", "10.10.0.0/24", "", "", true},
		{"invalid ip", "not-an-ip", "10.10.0.0/24", "", "", true},
		{"duplicate v4", "10.10.0.5,10.10.0.6", "10.10.0.0/24", "", "", true},
		{"duplicate v6", "fd00::5,fd00::6", "fd00::/64", "", "", true},
		{"whitespace tolerated", " 10.10.0.5 , ", "10.10.0.0/24", "10.10.0.5", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			v4, v6, err := splitRequestedLbIPs(tt.annotation, tt.cidrBlock)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantV4, v4)
			assert.Equal(t, tt.wantV6, v6)
		})
	}
}

func Test_splitAnnotationIPs(t *testing.T) {
	assert.Nil(t, splitAnnotationIPs(""))
	assert.Equal(t, []string{"10.0.0.1"}, splitAnnotationIPs("10.0.0.1"))
	assert.Equal(t, []string{"10.0.0.1", "fd00::1"}, splitAnnotationIPs(" 10.0.0.1 ,fd00::1, "))
}

func Test_newOvnLbSvcRelease(t *testing.T) {
	svc := makeLbSvc("ns1", "svc1", nil, corev1.ServiceTypeLoadBalancer)
	svc.Spec.Ports = []corev1.ServicePort{{Port: 80, Protocol: corev1.ProtocolTCP}}

	rel := newOvnLbSvcRelease(svc, "ovn-cluster")
	assert.Equal(t, "ns1/svc1", rel.key)
	assert.Equal(t, svc.UID, rel.uid)
	assert.Equal(t, "ovn-cluster", rel.vpc)
	assert.Nil(t, rel.addresses)
	assert.Equal(t, svc.Spec.Ports, rel.ports)

	svc.Annotations = map[string]string{
		util.VpcAnnotation:              "vpc1",
		util.RouterLBRuleVipsAnnotation: "10.0.0.1,fd00::1",
	}
	rel = newOvnLbSvcRelease(svc, "ovn-cluster")
	assert.Equal(t, "vpc1", rel.vpc)
	assert.Empty(t, rel.addresses, "a VIP annotation is not an allocation")

	svc.Annotations = map[string]string{util.LogicalRouterAnnotation: "vpc2"}
	rel = newOvnLbSvcRelease(svc, "ovn-cluster")
	assert.Equal(t, "vpc2", rel.vpc)
}

func TestVpcAdvertisesLoadBalancerVips(t *testing.T) {
	t.Parallel()

	assert.False(t, vpcAdvertisesLoadBalancerVips(&fabricv1.Vpc{}))
	assert.False(t, vpcAdvertisesLoadBalancerVips(&fabricv1.Vpc{
		Spec: fabricv1.VpcSpec{DynamicRouting: &fabricv1.VpcDynamicRouting{
			Enabled:      true,
			Redistribute: []fabricv1.RedistributeType{fabricv1.RedistributeNAT},
		}},
	}))
	assert.False(t, vpcAdvertisesLoadBalancerVips(&fabricv1.Vpc{
		Spec: fabricv1.VpcSpec{DynamicRouting: &fabricv1.VpcDynamicRouting{
			Redistribute: []fabricv1.RedistributeType{fabricv1.RedistributeLB},
		}},
	}))
	assert.True(t, vpcAdvertisesLoadBalancerVips(&fabricv1.Vpc{
		Spec: fabricv1.VpcSpec{DynamicRouting: &fabricv1.VpcDynamicRouting{
			Enabled:      true,
			Redistribute: []fabricv1.RedistributeType{fabricv1.RedistributeNAT, fabricv1.RedistributeLB},
		}},
	}))
}

func TestNativeReleasePreservesClusterRouterLoadBalancers(t *testing.T) {
	fc := newFakeController(t)
	lbs := set.New("cluster-tcp-loadbalancer", "cluster-udp-loadbalancer",
		"cluster-sctp-loadbalancer", "cluster-tcp-session-loadbalancer",
		"cluster-udp-session-loadbalancer", "cluster-sctp-session-loadbalancer")
	// No OVN mutation is expected, even when the last native Service is gone.
	// These attachments also serve legacy kube-vip and ordinary Services.
	require.NoError(t, fc.fakeController.detachVpcLBsFromRouterIfUnused(
		fc.fakeController.config.ClusterRouter, "sniproxy/sniproxy-services", lbs,
	))
}

func TestNativeReleaseDetachesUnusedCustomRouterLoadBalancers(t *testing.T) {
	fc := newFakeController(t)
	fc.fakeController.config.EnableOvnLbSvc = true
	fc.mockOvnClient.EXPECT().LogicalRouterUpdateLoadBalancers(
		"custom-vpc", ovsdb.MutateOperationDelete, "custom-tcp-lb",
	).Return(nil)
	require.NoError(t, fc.fakeController.detachVpcLBsFromRouterIfUnused(
		"custom-vpc", "ns/native", set.New("custom-tcp-lb"),
	))
}
