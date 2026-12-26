package controller

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

func Test_backendSubnetGateway(t *testing.T) {
	nodeSubnet := &fabricv1.Subnet{
		ObjectMeta: metav1.ObjectMeta{Name: "node-subnet"},
		Spec:       fabricv1.SubnetSpec{CIDRBlock: "10.3.0.0/16", Gateway: "10.3.1.1"},
	}
	podSubnet := &fabricv1.Subnet{
		ObjectMeta: metav1.ObjectMeta{Name: "pod-subnet"},
		Spec:       fabricv1.SubnetSpec{CIDRBlock: "10.4.0.0/16", Gateway: "10.4.1.1"},
	}
	noGateway := &fabricv1.Subnet{
		ObjectMeta: metav1.ObjectMeta{Name: "no-gateway"},
		Spec:       fabricv1.SubnetSpec{CIDRBlock: "10.3.0.0/16"},
	}
	dualStack := &fabricv1.Subnet{
		ObjectMeta: metav1.ObjectMeta{Name: "dual"},
		Spec:       fabricv1.SubnetSpec{CIDRBlock: "10.5.0.0/16,fd00:5::/64", Gateway: "10.5.1.1,fd00:5::1"},
	}

	tests := []struct {
		name       string
		subnets    []*fabricv1.Subnet
		backendIPs []string
		expected   string
	}{
		{
			name:       "backends in one subnet",
			subnets:    []*fabricv1.Subnet{podSubnet, nodeSubnet},
			backendIPs: []string{"10.3.1.11", "10.3.1.12", "10.3.1.13"},
			expected:   "10.3.1.1",
		},
		{
			name:       "no backends",
			subnets:    []*fabricv1.Subnet{nodeSubnet},
			backendIPs: nil,
			expected:   "",
		},
		{
			name:       "backends span two subnets",
			subnets:    []*fabricv1.Subnet{nodeSubnet, podSubnet},
			backendIPs: []string{"10.3.1.11", "10.4.1.11"},
			expected:   "",
		},
		{
			name:       "no subnet holds the backends",
			subnets:    []*fabricv1.Subnet{nodeSubnet},
			backendIPs: []string{"10.9.1.11"},
			expected:   "",
		},
		{
			name:       "subnet without gateway is skipped",
			subnets:    []*fabricv1.Subnet{noGateway, nodeSubnet},
			backendIPs: []string{"10.3.1.11"},
			expected:   "10.3.1.1",
		},
		{
			name:       "no subnets",
			subnets:    nil,
			backendIPs: []string{"10.3.1.11"},
			expected:   "",
		},
		{
			name:       "dual stack subnet",
			subnets:    []*fabricv1.Subnet{dualStack},
			backendIPs: []string{"10.5.1.11"},
			expected:   "10.5.1.1,fd00:5::1",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, backendSubnetGateway(tt.subnets, tt.backendIPs))
		})
	}
}

func Test_setVpcLBHairpinSNATIP(t *testing.T) {
	makeSubnets := func() []*fabricv1.Subnet {
		return []*fabricv1.Subnet{{
			ObjectMeta: metav1.ObjectMeta{Name: "node-subnet"},
			Spec:       fabricv1.SubnetSpec{Vpc: "vpc1", CIDRBlock: "10.3.0.0/16", Gateway: "10.3.1.1"},
		}}
	}
	makeVpcWithSubnet := func() *fabricv1.Vpc {
		return &fabricv1.Vpc{
			ObjectMeta: metav1.ObjectMeta{Name: "vpc1"},
			Status: fabricv1.VpcStatus{
				TCPLoadBalancer: "vpc1-tcp-lb",
				Subnets:         []string{"node-subnet"},
			},
		}
	}

	t.Run("programs the backend subnet router port address", func(t *testing.T) {
		vpc := makeVpcWithSubnet()
		fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
			Vpcs:    []*fabricv1.Vpc{vpc},
			Subnets: makeSubnets(),
		})
		require.NoError(t, err)

		fc.mockOvnClient.EXPECT().
			GetLoadBalancer("vpc1-tcp-lb", true).
			Return(&ovnnb.LoadBalancer{
				Name: "vpc1-tcp-lb",
				Vips: map[string]string{
					"203.0.113.10:443": "10.3.1.11:443,10.3.1.12:443,10.3.1.13:443",
				},
			}, nil)
		fc.mockOvnClient.EXPECT().
			SetLoadBalancerHairpinSNATIP("vpc1-tcp-lb", "10.3.1.1").
			Return(nil)

		require.NoError(t, fc.fakeController.setVpcLBHairpinSNATIP(vpc, []string{"vpc1-tcp-lb"}))
	})

	t.Run("clears the option when no subnet holds the backends", func(t *testing.T) {
		vpc := makeVpcWithSubnet()
		fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
			Vpcs:    []*fabricv1.Vpc{vpc},
			Subnets: makeSubnets(),
		})
		require.NoError(t, err)

		fc.mockOvnClient.EXPECT().
			GetLoadBalancer("vpc1-tcp-lb", true).
			Return(&ovnnb.LoadBalancer{
				Name: "vpc1-tcp-lb",
				Vips: map[string]string{"203.0.113.10:443": "10.9.1.11:443"},
			}, nil)
		fc.mockOvnClient.EXPECT().
			SetLoadBalancerHairpinSNATIP("vpc1-tcp-lb", "").
			Return(nil)

		require.NoError(t, fc.fakeController.setVpcLBHairpinSNATIP(vpc, []string{"vpc1-tcp-lb"}))
	})

	t.Run("skips a load balancer that does not exist", func(t *testing.T) {
		vpc := makeVpcWithSubnet()
		fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
			Vpcs:    []*fabricv1.Vpc{vpc},
			Subnets: makeSubnets(),
		})
		require.NoError(t, err)

		fc.mockOvnClient.EXPECT().
			GetLoadBalancer("vpc1-tcp-lb", true).
			Return(nil, nil)

		require.NoError(t, fc.fakeController.setVpcLBHairpinSNATIP(vpc, []string{"vpc1-tcp-lb"}))
	})
}

func Test_vpcLoadBalancerNames(t *testing.T) {
	t.Run("empty names are dropped", func(t *testing.T) {
		vpc := &fabricv1.Vpc{
			ObjectMeta: metav1.ObjectMeta{Name: "vpc1"},
			Status: fabricv1.VpcStatus{
				TCPLoadBalancer:  "vpc1-tcp-load",
				UDPLoadBalancer:  "",
				SctpLoadBalancer: "vpc1-sctp-load",
			},
		}
		assert.Equal(t, []string{"vpc1-tcp-load", "vpc1-sctp-load"}, vpcLoadBalancerNames(vpc))
	})

	t.Run("no load balancers", func(t *testing.T) {
		assert.Empty(t, vpcLoadBalancerNames(&fabricv1.Vpc{}))
	})
}

func Test_getVipIps_routerLBRule(t *testing.T) {
	tests := []struct {
		name      string
		svc       *corev1.Service
		wantIPs   []string
		wantEmpty bool
	}{
		{
			name: "RouterLBRuleVipsAnnotation single IPv4",
			svc: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						util.RouterLBRuleVipsAnnotation: "10.0.0.1",
					},
				},
				Spec: corev1.ServiceSpec{ClusterIP: corev1.ClusterIPNone},
			},
			wantIPs: []string{"10.0.0.1"},
		},
		{
			name: "RouterLBRuleVipsAnnotation dual-stack splits correctly",
			svc: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						util.RouterLBRuleVipsAnnotation: "10.0.0.1,fd00::1",
					},
				},
				Spec: corev1.ServiceSpec{ClusterIP: corev1.ClusterIPNone},
			},
			wantIPs: []string{"10.0.0.1", "fd00::1"},
		},
		{
			name: "headless service without annotation returns empty",
			svc: &corev1.Service{
				Spec: corev1.ServiceSpec{ClusterIP: corev1.ClusterIPNone},
			},
			wantEmpty: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ips := getVipIps(tt.svc)
			if tt.wantEmpty {
				assert.Empty(t, ips)
			} else {
				assert.Equal(t, tt.wantIPs, ips)
			}
		})
	}
}
