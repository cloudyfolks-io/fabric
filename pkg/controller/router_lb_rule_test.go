package controller

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/ovn-kubernetes/libovsdb/ovsdb"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/ovs"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

func Test_generateRlrHeadlessService(t *testing.T) {
	makeRlr := func(name, vpc, eip, ns string, selectors []string, ports []fabricv1.RouterLBRulePort) *fabricv1.RouterLBRule {
		return &fabricv1.RouterLBRule{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: fabricv1.RouterLBRuleSpec{
				Vpc:       vpc,
				OvnEip:    eip,
				Namespace: ns,
				Selector:  selectors,
				Ports:     ports,
			},
		}
	}
	port80 := fabricv1.RouterLBRulePort{Name: "http", Port: 80, TargetPort: 8080, Protocol: "TCP"}

	tests := []struct {
		name          string
		rlr           *fabricv1.RouterLBRule
		oldSvc        *corev1.Service
		svcName       string
		namespace     string
		vip           string
		wantVipAnno   string
		wantRouter    string
		wantFamilies  []corev1.IPFamily
		wantPolicy    corev1.IPFamilyPolicy
		wantClusterIP string
	}{
		{
			name:          "IPv4 only",
			rlr:           makeRlr("rlr1", "vpc1", "eip1", "", nil, []fabricv1.RouterLBRulePort{port80}),
			svcName:       "rlr-rlr1",
			namespace:     "default",
			vip:           "10.0.0.1",
			wantVipAnno:   "10.0.0.1",
			wantRouter:    "vpc1",
			wantFamilies:  []corev1.IPFamily{corev1.IPv4Protocol},
			wantPolicy:    corev1.IPFamilyPolicySingleStack,
			wantClusterIP: corev1.ClusterIPNone,
		},
		{
			name:          "IPv6 only",
			rlr:           makeRlr("rlr2", "vpc1", "eip1", "", nil, []fabricv1.RouterLBRulePort{port80}),
			svcName:       "rlr-rlr2",
			namespace:     "default",
			vip:           "fd00::1",
			wantVipAnno:   "fd00::1",
			wantRouter:    "vpc1",
			wantFamilies:  []corev1.IPFamily{corev1.IPv6Protocol},
			wantPolicy:    corev1.IPFamilyPolicySingleStack,
			wantClusterIP: corev1.ClusterIPNone,
		},
		{
			name:          "dual-stack",
			rlr:           makeRlr("rlr3", "vpc1", "eip1", "", nil, []fabricv1.RouterLBRulePort{port80}),
			svcName:       "rlr-rlr3",
			namespace:     "default",
			vip:           "10.0.0.1,fd00::1",
			wantVipAnno:   "10.0.0.1,fd00::1",
			wantRouter:    "vpc1",
			wantFamilies:  []corev1.IPFamily{corev1.IPv4Protocol, corev1.IPv6Protocol},
			wantPolicy:    corev1.IPFamilyPolicyPreferDualStack,
			wantClusterIP: corev1.ClusterIPNone,
		},
		{
			name:      "selector parsed from colon-separated strings",
			rlr:       makeRlr("rlr4", "vpc1", "eip1", "", []string{"app: foo", "env: prod"}, []fabricv1.RouterLBRulePort{port80}),
			svcName:   "rlr-rlr4",
			namespace: "default",
			vip:       "10.0.0.2",
		},
		{
			name: "update existing service preserves extra annotations",
			rlr:  makeRlr("rlr5", "vpc1", "eip1", "", nil, []fabricv1.RouterLBRulePort{port80}),
			oldSvc: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "rlr-rlr5",
					Namespace: "default",
					Annotations: map[string]string{
						"custom-anno": "keep-me",
					},
				},
			},
			svcName:     "rlr-rlr5",
			namespace:   "default",
			vip:         "10.0.0.3",
			wantVipAnno: "10.0.0.3",
			wantRouter:  "vpc1",
		},
		{
			name: "health-check annotation propagated",
			rlr: func() *fabricv1.RouterLBRule {
				r := makeRlr("rlr6", "vpc1", "eip1", "", nil, []fabricv1.RouterLBRulePort{port80})
				r.Annotations = map[string]string{
					util.ServiceHealthCheck: "true",
				}
				return r
			}(),
			svcName:   "rlr-rlr6",
			namespace: "default",
			vip:       "10.0.0.4",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc := generateRlrHeadlessService(tt.rlr, tt.oldSvc, tt.svcName, tt.namespace, tt.vip)

			require.NotNil(t, svc)
			assert.Equal(t, tt.svcName, svc.Name)
			assert.Equal(t, tt.namespace, svc.Namespace)

			if tt.wantVipAnno != "" {
				assert.Equal(t, tt.wantVipAnno, svc.Annotations[util.RouterLBRuleVipsAnnotation])
			}
			if tt.wantRouter != "" {
				assert.Equal(t, tt.wantRouter, svc.Annotations[util.LogicalRouterAnnotation])
			}
			if len(tt.wantFamilies) > 0 {
				assert.Equal(t, tt.wantFamilies, svc.Spec.IPFamilies)
				require.NotNil(t, svc.Spec.IPFamilyPolicy)
				assert.Equal(t, tt.wantPolicy, *svc.Spec.IPFamilyPolicy)
			}
			if tt.wantClusterIP != "" {
				assert.Equal(t, tt.wantClusterIP, svc.Spec.ClusterIP)
			}

			switch tt.name {
			case "selector parsed from colon-separated strings":
				assert.Equal(t, map[string]string{"app": "foo", "env": "prod"}, svc.Spec.Selector)
			case "update existing service preserves extra annotations":
				assert.Equal(t, "keep-me", svc.Annotations["custom-anno"])
			case "health-check annotation propagated":
				assert.Equal(t, "true", svc.Annotations[util.ServiceHealthCheck])
			}
		})
	}
}

func TestRouterRuleOptInClearsStaleServiceHealthCheck(t *testing.T) {
	rlr := &fabricv1.RouterLBRule{ObjectMeta: metav1.ObjectMeta{
		Annotations: map[string]string{util.ServiceHealthCheck: "false"},
	}}
	service := generateRlrHeadlessService(rlr, nil, "rlr-test", "default", "10.0.0.1")
	require.Equal(t, "false", service.Annotations[util.ServiceHealthCheck])
	service.Annotations["custom"] = "preserved"

	delete(rlr.Annotations, util.ServiceHealthCheck)
	enabled := generateRlrHeadlessService(rlr, service, service.Name, service.Namespace, "10.0.0.1")
	require.NotContains(t, enabled.Annotations, util.ServiceHealthCheck)
	require.Equal(t, "preserved", enabled.Annotations["custom"])
	require.Equal(t, "false", service.Annotations[util.ServiceHealthCheck])

	rlr.Annotations[util.ServiceHealthCheck] = "false"
	disabled := generateRlrHeadlessService(rlr, enabled, enabled.Name, enabled.Namespace, "10.0.0.1")
	require.Equal(t, "false", disabled.Annotations[util.ServiceHealthCheck])
}

func Test_generateRlrEndpoints(t *testing.T) {
	ports := []fabricv1.RouterLBRulePort{
		{Name: "http", Port: 80, TargetPort: 8080, Protocol: "TCP"},
	}

	t.Run("TargetRef.Namespace uses passed namespace not rlr.Namespace", func(t *testing.T) {
		rlr := &fabricv1.RouterLBRule{
			ObjectMeta: metav1.ObjectMeta{Name: "rlr1"},
			Spec: fabricv1.RouterLBRuleSpec{
				Endpoints: []string{"192.168.1.10", "192.168.1.11"},
				Ports:     ports,
			},
		}
		eps := generateRlrEndpoints(rlr, nil, "rlr-rlr1", "custom-ns")

		require.Len(t, eps.Subsets, 1)
		require.Len(t, eps.Subsets[0].Addresses, 2)
		for _, addr := range eps.Subsets[0].Addresses {
			require.NotNil(t, addr.TargetRef)
			assert.Equal(t, "custom-ns", addr.TargetRef.Namespace,
				"TargetRef.Namespace must be the resolved service namespace, not the empty cluster-scoped RLR namespace")
		}
	})

	t.Run("endpoint port uses TargetPort not Port", func(t *testing.T) {
		rlr := &fabricv1.RouterLBRule{
			ObjectMeta: metav1.ObjectMeta{Name: "rlr1"},
			Spec: fabricv1.RouterLBRuleSpec{
				Endpoints: []string{"10.0.0.1"},
				Ports:     ports,
			},
		}
		eps := generateRlrEndpoints(rlr, nil, "rlr-rlr1", "default")

		require.Len(t, eps.Subsets[0].Ports, 1)
		assert.Equal(t, int32(8080), eps.Subsets[0].Ports[0].Port,
			"EndpointPort should use TargetPort (8080), not Port (80)")
	})

	t.Run("update reuses existing endpoint metadata", func(t *testing.T) {
		rlr := &fabricv1.RouterLBRule{
			ObjectMeta: metav1.ObjectMeta{Name: "rlr1"},
			Spec: fabricv1.RouterLBRuleSpec{
				Endpoints: []string{"10.0.0.2"},
				Ports:     ports,
			},
		}
		oldEps := &corev1.Endpoints{
			ObjectMeta: metav1.ObjectMeta{
				Name:            "rlr-rlr1",
				Namespace:       "default",
				ResourceVersion: "42",
				Labels:          map[string]string{"existing": "label"},
			},
		}
		eps := generateRlrEndpoints(rlr, oldEps, "rlr-rlr1", "default")

		assert.Equal(t, "42", eps.ResourceVersion, "ResourceVersion must be preserved from oldEps")
		assert.Equal(t, "label", eps.Labels["existing"])
		assert.Equal(t, "10.0.0.2", eps.Subsets[0].Addresses[0].IP)
	})

	t.Run("no static endpoints produces empty addresses", func(t *testing.T) {
		rlr := &fabricv1.RouterLBRule{
			ObjectMeta: metav1.ObjectMeta{Name: "rlr1"},
			Spec:       fabricv1.RouterLBRuleSpec{Ports: ports},
		}
		eps := generateRlrEndpoints(rlr, nil, "rlr-rlr1", "default")

		require.Len(t, eps.Subsets, 1)
		assert.Empty(t, eps.Subsets[0].Addresses)
	})
}

func Test_newRouterLBRuleInfo(t *testing.T) {
	t.Run("empty namespace defaults to 'default'", func(t *testing.T) {
		rlr := &fabricv1.RouterLBRule{
			ObjectMeta: metav1.ObjectMeta{Name: "rlr1"},
			Spec: fabricv1.RouterLBRuleSpec{
				Namespace: "",
				OvnEip:    "eip1",
				Vpc:       "vpc1",
				Ports:     []fabricv1.RouterLBRulePort{{Port: 80}},
			},
		}
		info := newRouterLBRuleInfo(rlr)
		assert.Equal(t, metav1.NamespaceDefault, info.Namespace)
	})

	t.Run("explicit namespace is preserved", func(t *testing.T) {
		rlr := &fabricv1.RouterLBRule{
			ObjectMeta: metav1.ObjectMeta{Name: "rlr1"},
			Spec:       fabricv1.RouterLBRuleSpec{Namespace: "custom-ns"},
		}
		info := newRouterLBRuleInfo(rlr)
		assert.Equal(t, "custom-ns", info.Namespace)
	})

	t.Run("ports extracted from spec", func(t *testing.T) {
		rlr := &fabricv1.RouterLBRule{
			ObjectMeta: metav1.ObjectMeta{Name: "rlr1"},
			Spec: fabricv1.RouterLBRuleSpec{
				Ports: []fabricv1.RouterLBRulePort{{Port: 80}, {Port: 443}},
			},
		}
		info := newRouterLBRuleInfo(rlr)
		assert.Equal(t, []int32{80, 443}, info.Ports)
	})
}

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
					"91.246.31.10:443": "10.3.1.11:443,10.3.1.12:443,10.3.1.13:443",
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
				Vips: map[string]string{"91.246.31.10:443": "10.9.1.11:443"},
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

func Test_checkEipPortConflict(t *testing.T) {
	existingRlr := &fabricv1.RouterLBRule{
		ObjectMeta: metav1.ObjectMeta{Name: "existing-rlr"},
		Spec: fabricv1.RouterLBRuleSpec{
			OvnEip: "eip1",
			Ports:  []fabricv1.RouterLBRulePort{{Port: 80}},
		},
	}
	existingDnat := &fabricv1.OvnDnatRule{
		ObjectMeta: metav1.ObjectMeta{Name: "existing-dnat"},
		Spec:       fabricv1.OvnDnatRuleSpec{OvnEip: "eip1", ExternalPort: "443", Protocol: "tcp"},
		Status:     fabricv1.OvnDnatRuleStatus{V4Eip: "10.0.0.1"},
	}
	paddedDnat := &fabricv1.OvnDnatRule{
		ObjectMeta: metav1.ObjectMeta{Name: "padded-dnat"},
		Spec:       fabricv1.OvnDnatRuleSpec{OvnEip: "eip3", ExternalPort: "080", Protocol: "tcp"},
		Status:     fabricv1.OvnDnatRuleStatus{V4Eip: "10.0.0.2"},
	}

	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		RouterLBRules: []*fabricv1.RouterLBRule{existingRlr},
		OvnDnatRules:  []*fabricv1.OvnDnatRule{existingDnat, paddedDnat},
	})
	require.NoError(t, err)
	ctrl := fc.fakeController

	tests := []struct {
		name        string
		eip         string
		port        string
		protocol    string
		excludeRlr  string
		excludeDnat *fabricv1.OvnDnatRule
		wantErr     bool
	}{
		{
			name:    "no conflict",
			eip:     "eip2",
			port:    "80",
			wantErr: false,
		},
		{
			name:    "conflict with RouterLBRule on same EIP+port",
			eip:     "eip1",
			port:    "80",
			wantErr: true,
		},
		{
			name:       "self-exclusion skips own RLR",
			eip:        "eip1",
			port:       "80",
			excludeRlr: "existing-rlr",
			wantErr:    false,
		},
		{
			name:    "conflict with OvnDnatRule on same EIP+port",
			eip:     "eip1",
			port:    "443",
			wantErr: true,
		},
		{
			name:        "DNAT exclusion skips own DNAT",
			eip:         "eip1",
			port:        "443",
			excludeDnat: existingDnat,
			wantErr:     false,
		},
		{
			name:     "protocol comparison ignores case",
			eip:      "eip1",
			port:     "443",
			protocol: "TCP",
			wantErr:  true,
		},
		{
			name:     "another protocol does not conflict with OvnDnatRule",
			eip:      "eip1",
			port:     "443",
			protocol: "UDP",
			wantErr:  false,
		},
		{
			name:    "OvnDnatRule port is compared as a number",
			eip:     "eip3",
			port:    "80",
			wantErr: true,
		},
		{
			name:    "different port no conflict",
			eip:     "eip1",
			port:    "8080",
			wantErr: false,
		},
		{
			name:    "different EIP no conflict",
			eip:     "eip99",
			port:    "80",
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ctrl.checkEipPortConflict(tt.eip, tt.port, tt.protocol, tt.excludeRlr, tt.excludeDnat)
			if tt.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func Test_checkEipPortConflictBetweenPendingOvnDnatRules(t *testing.T) {
	rule := func(name string) *fabricv1.OvnDnatRule {
		return &fabricv1.OvnDnatRule{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec:       fabricv1.OvnDnatRuleSpec{OvnEip: "eip1", ExternalPort: "80", InternalPort: "80", Protocol: "tcp", Vpc: "vpc", V4Ip: "10.0.0.2"},
		}
	}
	first, second := rule("dnat-a"), rule("dnat-b")
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{OvnDnatRules: []*fabricv1.OvnDnatRule{first, second}})
	require.NoError(t, err)

	require.NoError(t, fc.fakeController.checkEipPortConflict("eip1", "80", "tcp", "", first))
	require.ErrorContains(t, fc.fakeController.checkEipPortConflict("eip1", "80", "tcp", "", second), "dnat-a")
	require.NoError(t, fc.fakeController.checkEipPortConflict("eip1", "80", "tcp", "", nil))
}

func Test_handleAddOrUpdateRouterLBRule(t *testing.T) {
	makeEip := func(name, v4ip, specType, externalSubnet string) *fabricv1.OvnEip {
		return &fabricv1.OvnEip{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec:       fabricv1.OvnEipSpec{Type: specType, ExternalSubnet: externalSubnet},
			Status:     fabricv1.OvnEipStatus{V4Ip: v4ip},
		}
	}
	makeLrpEip := func(vpc, subnet string) *fabricv1.OvnEip {
		return &fabricv1.OvnEip{
			ObjectMeta: metav1.ObjectMeta{Name: vpc + "-" + subnet},
			Spec:       fabricv1.OvnEipSpec{Type: util.OvnEipTypeLRP, ExternalSubnet: subnet},
			Status:     fabricv1.OvnEipStatus{Ready: true},
		}
	}
	makeVpc := func(name, tcpLB string) *fabricv1.Vpc {
		return &fabricv1.Vpc{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Status:     fabricv1.VpcStatus{TCPLoadBalancer: tcpLB},
		}
	}
	makeRlr := func(name, eip, vpc string, ports []fabricv1.RouterLBRulePort) *fabricv1.RouterLBRule {
		return &fabricv1.RouterLBRule{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: fabricv1.RouterLBRuleSpec{
				OvnEip: eip,
				Vpc:    vpc,
				Ports:  ports,
			},
		}
	}

	t.Run("RLR not found returns nil", func(t *testing.T) {
		fc, err := newFakeControllerWithOptions(t, nil)
		require.NoError(t, err)
		assert.NoError(t, fc.fakeController.handleAddOrUpdateRouterLBRule("nonexistent"))
	})

	t.Run("empty OvnEip is skipped without error", func(t *testing.T) {
		rlr := makeRlr("rlr1", "", "vpc1", nil)
		fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
			RouterLBRules: []*fabricv1.RouterLBRule{rlr},
		})
		require.NoError(t, err)
		assert.NoError(t, fc.fakeController.handleAddOrUpdateRouterLBRule("rlr1"))
	})

	t.Run("empty Vpc returns error", func(t *testing.T) {
		rlr := makeRlr("rlr1", "eip1", "", []fabricv1.RouterLBRulePort{{Port: 80}})
		fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
			RouterLBRules: []*fabricv1.RouterLBRule{rlr},
			OvnEips:       []*fabricv1.OvnEip{makeEip("eip1", "10.0.0.1", util.OvnEipTypeNAT, "")},
		})
		require.NoError(t, err)
		assert.Error(t, fc.fakeController.handleAddOrUpdateRouterLBRule("rlr1"))
	})

	t.Run("no ports returns error", func(t *testing.T) {
		rlr := makeRlr("rlr1", "eip1", "vpc1", nil)
		fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
			RouterLBRules: []*fabricv1.RouterLBRule{rlr},
			OvnEips:       []*fabricv1.OvnEip{makeEip("eip1", "10.0.0.1", util.OvnEipTypeNAT, "")},
		})
		require.NoError(t, err)
		assert.Error(t, fc.fakeController.handleAddOrUpdateRouterLBRule("rlr1"))
	})

	t.Run("LSP-type EIP returns error", func(t *testing.T) {
		rlr := makeRlr("rlr1", "lsp-eip", "vpc1", []fabricv1.RouterLBRulePort{{Port: 80}})
		fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
			RouterLBRules: []*fabricv1.RouterLBRule{rlr},

			OvnEips: []*fabricv1.OvnEip{makeEip("lsp-eip", "10.0.0.1", util.OvnEipTypeLSP, "")},
		})
		require.NoError(t, err)
		assert.Error(t, fc.fakeController.handleAddOrUpdateRouterLBRule("rlr1"))
	})

	t.Run("EIP with no IP returns error", func(t *testing.T) {
		rlr := makeRlr("rlr1", "empty-eip", "vpc1", []fabricv1.RouterLBRulePort{{Port: 80}})
		fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
			RouterLBRules: []*fabricv1.RouterLBRule{rlr},
			OvnEips:       []*fabricv1.OvnEip{makeEip("empty-eip", "", util.OvnEipTypeNAT, "")},
		})
		require.NoError(t, err)
		assert.Error(t, fc.fakeController.handleAddOrUpdateRouterLBRule("rlr1"))
	})

	t.Run("EIP with no external subnet returns error", func(t *testing.T) {
		rlr := makeRlr("rlr1", "eip1", "vpc1", []fabricv1.RouterLBRulePort{{Port: 80}})
		fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
			RouterLBRules: []*fabricv1.RouterLBRule{rlr},
			OvnEips:       []*fabricv1.OvnEip{makeEip("eip1", "10.0.0.1", util.OvnEipTypeNAT, "")},
		})
		require.NoError(t, err)
		assert.Error(t, fc.fakeController.handleAddOrUpdateRouterLBRule("rlr1"))
	})

	t.Run("VPC has no LRP OvnEip for external subnet returns error", func(t *testing.T) {
		rlr := makeRlr("rlr1", "eip1", "vpc1", []fabricv1.RouterLBRulePort{{Port: 80}})
		fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
			RouterLBRules: []*fabricv1.RouterLBRule{rlr},
			OvnEips:       []*fabricv1.OvnEip{makeEip("eip1", "10.0.0.1", util.OvnEipTypeNAT, "pubnet")},
		})
		require.NoError(t, err)
		assert.Error(t, fc.fakeController.handleAddOrUpdateRouterLBRule("rlr1"))
	})

	t.Run("VPC LRP not ready returns error", func(t *testing.T) {
		lrpEip := makeLrpEip("vpc1", "pubnet")
		lrpEip.Status.Ready = false
		rlr := makeRlr("rlr1", "eip1", "vpc1", []fabricv1.RouterLBRulePort{{Port: 80}})
		fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
			RouterLBRules: []*fabricv1.RouterLBRule{rlr},
			OvnEips:       []*fabricv1.OvnEip{makeEip("eip1", "10.0.0.1", util.OvnEipTypeNAT, "pubnet"), lrpEip},
		})
		require.NoError(t, err)
		assert.Error(t, fc.fakeController.handleAddOrUpdateRouterLBRule("rlr1"))
	})

	t.Run("VPC LRP wrong type returns error", func(t *testing.T) {
		lrpEip := makeLrpEip("vpc1", "pubnet")
		lrpEip.Spec.Type = util.OvnEipTypeNAT
		rlr := makeRlr("rlr1", "eip1", "vpc1", []fabricv1.RouterLBRulePort{{Port: 80}})
		fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
			RouterLBRules: []*fabricv1.RouterLBRule{rlr},
			OvnEips:       []*fabricv1.OvnEip{makeEip("eip1", "10.0.0.1", util.OvnEipTypeNAT, "pubnet"), lrpEip},
		})
		require.NoError(t, err)
		assert.Error(t, fc.fakeController.handleAddOrUpdateRouterLBRule("rlr1"))
	})

	t.Run("EIP needs no LRP and no pool when the VPC advertises lb", func(t *testing.T) {
		rlr := makeRlr("rlr1", "eip1", "vpc1", []fabricv1.RouterLBRulePort{{Port: 80, Protocol: "TCP"}})
		vpc := makeVpc("vpc1", "vpc1-tcp-lb")
		vpc.Spec.EnableExternal = true
		vpc.Spec.DynamicRouting = &fabricv1.VpcDynamicRouting{
			Enabled:      true,
			VrfID:        1001,
			Redistribute: []fabricv1.RedistributeType{fabricv1.RedistributeLB},
		}
		fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
			RouterLBRules: []*fabricv1.RouterLBRule{rlr},
			OvnEips:       []*fabricv1.OvnEip{makeEip("eip1", "10.0.0.1", util.OvnEipTypeNAT, "ipam-only")},
			Vpcs:          []*fabricv1.Vpc{vpc},
		})
		require.NoError(t, err)
		fc.mockOvnClient.EXPECT().
			LogicalRouterUpdateLoadBalancers(gomock.Any(), gomock.Any(), gomock.Any()).
			Return(nil)
		fc.mockOvnClient.EXPECT().
			GetLoadBalancer(gomock.Any(), gomock.Any()).
			Return(nil, nil).
			AnyTimes()

		require.NoError(t, fc.fakeController.handleAddOrUpdateRouterLBRule("rlr1"))
	})

	t.Run("EIP from a bgp pool subnet needs no LRP when the VPC advertises lb", func(t *testing.T) {
		rlr := makeRlr("rlr1", "eip1", "vpc1", []fabricv1.RouterLBRulePort{{Port: 80, Protocol: "TCP"}})
		vpc := makeVpc("vpc1", "vpc1-tcp-lb")
		vpc.Spec.EnableExternal = true
		vpc.Spec.DynamicRouting = &fabricv1.VpcDynamicRouting{
			Enabled:      true,
			VrfID:        1001,
			Redistribute: []fabricv1.RedistributeType{fabricv1.RedistributeLB},
		}
		fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
			RouterLBRules: []*fabricv1.RouterLBRule{rlr},
			OvnEips:       []*fabricv1.OvnEip{makeEip("eip1", "10.0.0.1", util.OvnEipTypeNAT, "ipam-only")},
			Vpcs:          []*fabricv1.Vpc{vpc},
			LoadBalancerPools: []*fabricv1.LoadBalancerPool{{
				ObjectMeta: metav1.ObjectMeta{Name: "pool-bgp"},
				Spec:       fabricv1.LoadBalancerPoolSpec{Subnet: "ipam-only", Announce: fabricv1.LoadBalancerPoolAnnounceBGP},
			}},
		})
		require.NoError(t, err)
		fc.fakeController.config.EnableOvnLbSvc = true
		fc.fakeController.config.EnableLb = true
		fc.mockOvnClient.EXPECT().
			LogicalRouterUpdateLoadBalancers(gomock.Any(), gomock.Any(), gomock.Any()).
			Return(nil)
		fc.mockOvnClient.EXPECT().
			GetLoadBalancer(gomock.Any(), gomock.Any()).
			Return(nil, nil).
			AnyTimes()

		require.NoError(t, fc.fakeController.handleAddOrUpdateRouterLBRule("rlr1"))
	})

	t.Run("EIP from a bgp pool subnet returns error when the VPC does not advertise lb", func(t *testing.T) {
		rlr := makeRlr("rlr1", "eip1", "vpc1", []fabricv1.RouterLBRulePort{{Port: 80, Protocol: "TCP"}})
		fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
			RouterLBRules: []*fabricv1.RouterLBRule{rlr},
			OvnEips:       []*fabricv1.OvnEip{makeEip("eip1", "10.0.0.1", util.OvnEipTypeNAT, "ipam-only")},
			Vpcs:          []*fabricv1.Vpc{makeVpc("vpc1", "vpc1-tcp-lb")},
			LoadBalancerPools: []*fabricv1.LoadBalancerPool{{
				ObjectMeta: metav1.ObjectMeta{Name: "pool-bgp"},
				Spec:       fabricv1.LoadBalancerPoolSpec{Subnet: "ipam-only", Announce: fabricv1.LoadBalancerPoolAnnounceBGP},
			}},
		})
		require.NoError(t, err)
		fc.fakeController.config.EnableOvnLbSvc = true
		fc.fakeController.config.EnableLb = true

		err = fc.fakeController.handleAddOrUpdateRouterLBRule("rlr1")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "does not advertise loadbalancer vips")
	})

	t.Run("port conflict with another RouterLBRule returns error", func(t *testing.T) {
		existing := makeRlr("existing-rlr", "eip1", "vpc1", []fabricv1.RouterLBRulePort{{Port: 80}})
		rlr := makeRlr("rlr1", "eip1", "vpc1", []fabricv1.RouterLBRulePort{{Port: 80}})
		fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
			RouterLBRules: []*fabricv1.RouterLBRule{existing, rlr},
			OvnEips: []*fabricv1.OvnEip{
				makeEip("eip1", "10.0.0.1", util.OvnEipTypeNAT, "pubnet"),
				makeLrpEip("vpc1", "pubnet"),
			},
			Vpcs: []*fabricv1.Vpc{makeVpc("vpc1", "")},
		})
		require.NoError(t, err)
		assert.Error(t, fc.fakeController.handleAddOrUpdateRouterLBRule("rlr1"))
	})

	t.Run("port conflict with OvnDnatRule returns error", func(t *testing.T) {
		dnat := &fabricv1.OvnDnatRule{
			ObjectMeta: metav1.ObjectMeta{Name: "existing-dnat"},
			Spec:       fabricv1.OvnDnatRuleSpec{OvnEip: "eip1", ExternalPort: "443", Protocol: "tcp"},
			Status:     fabricv1.OvnDnatRuleStatus{V4Eip: "10.0.0.1"},
		}
		rlr := makeRlr("rlr1", "eip1", "vpc1", []fabricv1.RouterLBRulePort{{Port: 443}})
		fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
			RouterLBRules: []*fabricv1.RouterLBRule{rlr},
			OvnEips: []*fabricv1.OvnEip{
				makeEip("eip1", "10.0.0.1", util.OvnEipTypeNAT, "pubnet"),
				makeLrpEip("vpc1", "pubnet"),
			},
			Vpcs:         []*fabricv1.Vpc{makeVpc("vpc1", "")},
			OvnDnatRules: []*fabricv1.OvnDnatRule{dnat},
		})
		require.NoError(t, err)
		assert.Error(t, fc.fakeController.handleAddOrUpdateRouterLBRule("rlr1"))
	})

	t.Run("happy path creates service and attaches LBs", func(t *testing.T) {
		rlr := makeRlr("rlr1", "eip1", "vpc1", []fabricv1.RouterLBRulePort{
			{Name: "http", Port: 80, TargetPort: 8080, Protocol: "TCP"},
		})
		fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
			RouterLBRules: []*fabricv1.RouterLBRule{rlr},
			OvnEips: []*fabricv1.OvnEip{
				makeEip("eip1", "192.168.1.100", util.OvnEipTypeNAT, "pubnet"),
				makeLrpEip("vpc1", "pubnet"),
			},
			Vpcs: []*fabricv1.Vpc{makeVpc("vpc1", "vpc1-tcp-lb")},
		})
		require.NoError(t, err)

		fc.mockOvnClient.EXPECT().
			LogicalRouterUpdateLoadBalancers(gomock.Any(), gomock.Any(), gomock.Any()).
			Return(nil)
		fc.mockOvnClient.EXPECT().
			GetLoadBalancer(gomock.Any(), gomock.Any()).
			Return(nil, nil).
			AnyTimes()

		require.NoError(t, fc.fakeController.handleAddOrUpdateRouterLBRule("rlr1"))

		svc, err := fc.fakeController.config.KubeClient.CoreV1().
			Services(metav1.NamespaceDefault).
			Get(context.Background(), "rlr-rlr1", metav1.GetOptions{})
		require.NoError(t, err)
		assert.Equal(t, "192.168.1.100", svc.Annotations[util.RouterLBRuleVipsAnnotation])
		assert.Equal(t, "vpc1", svc.Annotations[util.LogicalRouterAnnotation])
		assert.Equal(t, corev1.ClusterIPNone, svc.Spec.ClusterIP)

		updated, err := fc.fakeController.config.FabricClient.FabricV1().
			RouterLBRules().
			Get(context.Background(), "rlr1", metav1.GetOptions{})
		require.NoError(t, err)
		assert.Equal(t, "default/rlr-rlr1", updated.Status.Service)
		assert.Contains(t, updated.Status.Ports, "80/TCP")
	})
}

func Test_handleDelRouterLBRule(t *testing.T) {
	const (
		testVpc   = "test-vpc"
		testTCPLB = "test-tcp-lb"
		testEIP   = "192.168.1.100"
		testPort  = int32(80)
		testVip   = "192.168.1.100:80"
		svcName   = "rlr-test-rlr"
		svcNS     = metav1.NamespaceDefault
		svcUID    = "rlr-service-uid"
		owner     = "default/rlr-test-rlr"
	)

	makeSvc := func(withVipAnno bool) *corev1.Service {
		svc := &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{
				Name:      svcName,
				Namespace: svcNS,
				UID:       svcUID,
				Annotations: map[string]string{
					util.LogicalRouterAnnotation: testVpc,
				},
			},
		}
		if withVipAnno {
			svc.Annotations[util.RouterLBRuleVipsAnnotation] = testEIP
		}
		return svc
	}
	makeInfo := func() *RouterLBRuleInfo {
		return &RouterLBRuleInfo{Name: "test-rlr", Namespace: svcNS, Ports: []int32{testPort}}
	}

	t.Run("service not found exits cleanly without OVN calls", func(t *testing.T) {
		fc, err := newFakeControllerWithOptions(t, nil)
		require.NoError(t, err)

		assert.NoError(t, fc.fakeController.handleDelRouterLBRule(makeInfo()))
	})

	t.Run("service without VIP annotation only deletes the service", func(t *testing.T) {
		fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
			Services: []*corev1.Service{makeSvc(false)},
		})
		require.NoError(t, err)

		assert.NoError(t, fc.fakeController.handleDelRouterLBRule(makeInfo()))

		_, err = fc.fakeController.config.KubeClient.CoreV1().
			Services(svcNS).Get(context.Background(), svcName, metav1.GetOptions{})
		assert.True(t, k8serrors.IsNotFound(err), "service must be deleted")
	})

	t.Run("only the record of the generated Service is released, on its VPC rows", func(t *testing.T) {
		const testUDPLB = "test-udp-lb"
		fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
			Services: []*corev1.Service{makeSvc(true)},
			Vpcs: []*fabricv1.Vpc{{
				ObjectMeta: metav1.ObjectMeta{Name: testVpc},
				Status:     fabricv1.VpcStatus{TCPLoadBalancer: testTCPLB, UDPLoadBalancer: testUDPLB},
			}},
		})
		require.NoError(t, err)

		fc.mockOvnClient.EXPECT().
			LogicalRouterUpdateLoadBalancers(testVpc, ovsdb.MutateOperationDelete, gomock.Any(), gomock.Any()).
			Return(nil)
		fc.mockOvnClient.EXPECT().SetLoadBalancerHairpinSNATIP(gomock.Any(), "").Return(nil).Times(2)
		// The rule holds a record on the TCP row. The UDP row carries the same
		// address and port for another user: the release there finds no record
		// of this Service and changes nothing. Any deletion by address and port
		// is an unexpected call and fails the test.
		fc.mockOvnClient.EXPECT().LoadBalancerReleaseVip(testTCPLB, testVip, owner, svcUID).Return(true, nil)
		fc.mockOvnClient.EXPECT().LoadBalancerReleaseVip(testUDPLB, testVip, owner, svcUID).Return(false, nil)

		require.NoError(t, fc.fakeController.handleDelRouterLBRule(makeInfo()))

		_, err = fc.fakeController.config.KubeClient.CoreV1().
			Services(svcNS).Get(context.Background(), svcName, metav1.GetOptions{})
		assert.True(t, k8serrors.IsNotFound(err), "service must be deleted")
	})

	t.Run("VPC not found releases only on rows that record the Service", func(t *testing.T) {
		fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
			Services: []*corev1.Service{makeSvc(true)},
		})
		require.NoError(t, err)

		record := ovs.LoadBalancerVipOwnerKeyPrefix + testVip + "/"
		rows := []ovnnb.LoadBalancer{
			{Name: testTCPLB, Vips: map[string]string{testVip: "10.0.0.1:80"}, ExternalIDs: map[string]string{record + owner: svcUID + "||10.0.0.1:80"}},
			{Name: "other-vpc-tcp", Vips: map[string]string{testVip: "10.9.0.1:80"}},
			{Name: "other-vpc-udp", Vips: map[string]string{testVip: "10.9.0.2:80"}, ExternalIDs: map[string]string{record + "tenant/rlr-other": "other-uid||10.9.0.2:80"}},
		}
		fc.mockOvnClient.EXPECT().ListLoadBalancers(gomock.Any()).DoAndReturn(
			func(filter func(lb *ovnnb.LoadBalancer) bool) ([]ovnnb.LoadBalancer, error) {
				var matched []ovnnb.LoadBalancer
				for i := range rows {
					if filter(&rows[i]) {
						matched = append(matched, rows[i])
					}
				}
				return matched, nil
			},
		)
		fc.mockOvnClient.EXPECT().LoadBalancerReleaseVip(testTCPLB, testVip, owner, svcUID).Return(true, nil)

		assert.NoError(t, fc.fakeController.handleDelRouterLBRule(makeInfo()))
	})
}

func Test_enqueueUpdateRouterLBRule_isRecreate(t *testing.T) {
	fc, err := newFakeControllerWithOptions(t, nil)
	require.NoError(t, err)
	ctrl := fc.fakeController
	ctrl.updateRouterLBRuleQueue = newTypedRateLimitingQueue[*RouterLBRuleInfo]("UpdateRouterLBRuleTest", nil)

	base := &fabricv1.RouterLBRule{
		ObjectMeta: metav1.ObjectMeta{Name: "rlr1", ResourceVersion: "1"},
		Spec: fabricv1.RouterLBRuleSpec{
			OvnEip:    "eip1",
			Vpc:       "vpc1",
			Namespace: "default",
			Selector:  []string{"app: foo"},
		},
	}

	drainQueue := func() *RouterLBRuleInfo {
		item, _ := ctrl.updateRouterLBRuleQueue.Get()
		ctrl.updateRouterLBRuleQueue.Done(item)
		return item
	}

	tests := []struct {
		name           string
		mutate         func(*fabricv1.RouterLBRule) *fabricv1.RouterLBRule
		wantIsRecreate bool
	}{
		{
			name: "same ResourceVersion is a no-op",
			mutate: func(r *fabricv1.RouterLBRule) *fabricv1.RouterLBRule {
				return r.DeepCopy()
			},
		},
		{
			name: "OvnEip change triggers recreate",
			mutate: func(r *fabricv1.RouterLBRule) *fabricv1.RouterLBRule {
				n := r.DeepCopy()
				n.ResourceVersion = "2"
				n.Spec.OvnEip = "eip2"
				return n
			},
			wantIsRecreate: true,
		},
		{
			name: "Vpc change triggers recreate",
			mutate: func(r *fabricv1.RouterLBRule) *fabricv1.RouterLBRule {
				n := r.DeepCopy()
				n.ResourceVersion = "2"
				n.Spec.Vpc = "vpc2"
				return n
			},
			wantIsRecreate: true,
		},
		{
			name: "Namespace change triggers recreate",
			mutate: func(r *fabricv1.RouterLBRule) *fabricv1.RouterLBRule {
				n := r.DeepCopy()
				n.ResourceVersion = "2"
				n.Spec.Namespace = "other-ns"
				return n
			},
			wantIsRecreate: true,
		},
		{
			name: "selector-only change does not trigger recreate",
			mutate: func(r *fabricv1.RouterLBRule) *fabricv1.RouterLBRule {
				n := r.DeepCopy()
				n.ResourceVersion = "2"
				n.Spec.Selector = []string{"app: bar"}
				return n
			},
			wantIsRecreate: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			newRlr := tt.mutate(base)
			ctrl.enqueueUpdateRouterLBRule(base, newRlr)

			if newRlr.ResourceVersion == base.ResourceVersion {
				assert.Equal(t, 0, ctrl.updateRouterLBRuleQueue.Len(), "no-op must not enqueue")
				return
			}
			require.Equal(t, 1, ctrl.updateRouterLBRuleQueue.Len())
			info := drainQueue()
			assert.Equal(t, tt.wantIsRecreate, info.IsRecreate)
		})
	}
}

func Test_ovnDnatHoldsPort(t *testing.T) {
	rule := func(name string, age int, mutate ...func(*fabricv1.OvnDnatRule)) *fabricv1.OvnDnatRule {
		r := &fabricv1.OvnDnatRule{
			ObjectMeta: metav1.ObjectMeta{Name: name, CreationTimestamp: metav1.Unix(int64(100-age), 0)},
			Spec:       fabricv1.OvnDnatRuleSpec{OvnEip: "eip1", ExternalPort: "80", InternalPort: "80", Protocol: "tcp", Vpc: "vpc", V4Ip: "10.0.0.2"},
		}
		for _, m := range mutate {
			m(r)
		}
		return r
	}
	started := func(r *fabricv1.OvnDnatRule) { r.Status.V4Eip = "192.0.2.1" }
	ready := func(r *fabricv1.OvnDnatRule) { started(r); r.Status.Ready = true }

	// exactly one of two half programmed rules gets the port
	old, young := rule("old", 2, started), rule("young", 1, started)
	require.True(t, ovnDnatHoldsPort(old, young))
	require.False(t, ovnDnatHoldsPort(young, old))

	// a ready rule wins over an older half programmed one
	old, young = rule("old", 2, started), rule("young", 1, ready)
	require.True(t, ovnDnatHoldsPort(young, old))
	require.False(t, ovnDnatHoldsPort(old, young))

	// an older rule which its spec can never program does not block
	for _, broken := range []func(*fabricv1.OvnDnatRule){
		func(r *fabricv1.OvnDnatRule) { r.Spec.Protocol = "" },
		func(r *fabricv1.OvnDnatRule) { r.Spec.InternalPort = "" },
		func(r *fabricv1.OvnDnatRule) { r.Spec.V4Ip = "" },
		func(r *fabricv1.OvnDnatRule) { r.Spec.Vpc = "" },
	} {
		require.False(t, ovnDnatHoldsPort(rule("old", 2, broken), rule("young", 1)))
	}
	// one that takes its address from an IP can be programmed later
	byIPName := rule("old", 2, func(r *fabricv1.OvnDnatRule) { r.Spec.V4Ip, r.Spec.Vpc, r.Spec.IPName = "", "", "web.default" })
	require.True(t, ovnDnatHoldsPort(byIPName, rule("young", 1)))
}
