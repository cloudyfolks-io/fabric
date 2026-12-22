package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	nadv1 "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	corelisters "k8s.io/client-go/listers/core/v1"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	fabriclister "github.com/cloudyfolks-io/fabric/pkg/client/listers/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/ovs"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

func TestHealthCheckedServiceWithoutBackendsDoesNotReserveVIP(t *testing.T) {
	const subnet = "tenant-subnet"
	service := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:       "default",
			Name:            "app",
			UID:             "service-uid",
			ResourceVersion: "1",
			Annotations: map[string]string{
				util.SwitchLBRuleVipsAnnotation: "192.0.2.15",
				util.ServiceHealthCheck:         "true",
				util.LogicalSwitchAnnotation:    subnet,
				util.LogicalRouterAnnotation:    util.DefaultVpc,
				util.VpcAnnotation:              util.DefaultVpc,
			},
		},
		Spec: corev1.ServiceSpec{
			Type:      corev1.ServiceTypeClusterIP,
			ClusterIP: corev1.ClusterIPNone,
			Ports:     []corev1.ServicePort{{Name: "http", Port: 80, Protocol: corev1.ProtocolTCP}},
		},
	}
	vpc := &fabricv1.Vpc{
		ObjectMeta: metav1.ObjectMeta{Name: util.DefaultVpc},
		Status:     fabricv1.VpcStatus{TCPLoadBalancer: "tcp"},
	}
	fixture := &FakeControllerOptions{Services: []*corev1.Service{service}, Vpcs: []*fabricv1.Vpc{vpc}}
	t.Run("unchanged Service", func(t *testing.T) {
		fc, err := newFakeControllerWithOptions(t, fixture)
		require.NoError(t, err)
		fc.fakeController.virtualIpsLister = fabriclister.NewVipLister(cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{}))
		fc.mockOvnClient.EXPECT().LoadBalancerReleaseVip("tcp", "192.0.2.15:80", "default/app", "service-uid").Return(false, nil).MaxTimes(1)

		reconcileErr := fc.fakeController.handleUpdateEndpointSlice("default/app")
		_, err = fc.fakeController.config.FabricClient.FabricV1().Vips().Get(context.Background(), subnet, metav1.GetOptions{})
		require.True(t, apierrors.IsNotFound(err), "empty listener reserved a health-check VIP")
		require.NoError(t, reconcileErr)
	})

	t.Run("Service opts out before probe programming", func(t *testing.T) {
		fc, err := newFakeControllerWithOptions(t, fixture)
		require.NoError(t, err)
		disabled := service.DeepCopy()
		disabled.ResourceVersion = "2"
		disabled.Annotations[util.ServiceHealthCheck] = "false"
		client := fc.fakeController.config.KubeClient.(*fake.Clientset)
		gets := 0
		client.PrependReactor("get", "services", func(k8stesting.Action) (bool, runtime.Object, error) {
			gets++
			if gets == 1 {
				return false, nil, nil
			}
			return true, disabled, nil
		})

		err = fc.fakeController.handleUpdateEndpointSlice("default/app")
		require.ErrorContains(t, err, "changed before its health checks could be applied")
	})
}

func healthCheckBackendPod(namespace, name, ip string) *corev1.Pod {
	return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Namespace: namespace,
		Name:      name,
		Annotations: map[string]string{
			fmt.Sprintf(util.IPAddressAnnotationTemplate, util.OvnProvider):     ip,
			fmt.Sprintf(util.LogicalSwitchAnnotationTemplate, util.OvnProvider): "tenant-subnet",
		},
	}}
}

func healthCheckBackendSubnet() *fabricv1.Subnet {
	return &fabricv1.Subnet{
		ObjectMeta: metav1.ObjectMeta{Name: "tenant-subnet"},
		Spec:       fabricv1.SubnetSpec{Provider: util.OvnProvider, CIDRBlock: "10.0.0.0/24"},
	}
}

func TestHealthCheckNeverHoldsBackForwarding(t *testing.T) {
	for _, tc := range []struct {
		name       string
		addresses  []string
		probeReady bool
		lspChecked bool
		wantErr    string
	}{
		{name: "a backend without a logical port leaves the frontend unchecked", addresses: []string{"10.0.0.2", "192.0.2.100"}, probeReady: true, lspChecked: true},
		{name: "an unready probe VIP is retried after the frontend is written", addresses: []string{"10.0.0.2"}, lspChecked: true, wantErr: "is not ready"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service := &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "tenant", Name: "app", UID: "app-uid", ResourceVersion: "1",
					Annotations: map[string]string{
						util.SwitchLBRuleVipsAnnotation: "192.0.2.15",
						util.LogicalSwitchAnnotation:    "tenant-subnet",
						util.LogicalRouterAnnotation:    "vpc1",
						util.VpcAnnotation:              "vpc1",
					},
				},
				Spec: corev1.ServiceSpec{
					Type:      corev1.ServiceTypeClusterIP,
					ClusterIP: corev1.ClusterIPNone,
					Selector:  map[string]string{"app": "x"},
					Ports:     []corev1.ServicePort{{Name: "http", Port: 80, Protocol: corev1.ProtocolTCP}},
				},
			}
			vpc := &fabricv1.Vpc{ObjectMeta: metav1.ObjectMeta{Name: "vpc1"}, Status: fabricv1.VpcStatus{TCPLoadBalancer: "vpc1-tcp"}}
			fixture, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
				Services: []*corev1.Service{service}, Vpcs: []*fabricv1.Vpc{vpc},
				Pods:    []*corev1.Pod{healthCheckBackendPod("tenant", "app-0", "10.0.0.2")},
				Subnets: []*fabricv1.Subnet{healthCheckBackendSubnet()},
			})
			require.NoError(t, err)
			controller := fixture.fakeController
			slice := sharedParentSlice(service, map[string]int32{"http": 8080}, tc.addresses...)
			slice.Endpoints = nil
			for _, address := range tc.addresses {
				endpoint := discoveryv1.Endpoint{Addresses: []string{address}}
				if address == "10.0.0.2" {
					endpoint.TargetRef = &corev1.ObjectReference{Kind: util.KindPod, Namespace: "tenant", Name: "app-0"}
				}
				slice.Endpoints = append(slice.Endpoints, endpoint)
			}
			useSharedParentSlices(t, controller, slice)
			status := fabricv1.VipStatus{}
			if tc.probeReady {
				status = fabricv1.VipStatus{V4ip: "10.0.0.10", Mac: "02:00:00:00:00:10"}
			}
			_, err = controller.config.FabricClient.FabricV1().Vips().Create(context.Background(), &fabricv1.Vip{
				ObjectMeta: metav1.ObjectMeta{Name: "tenant-subnet"},
				Spec:       fabricv1.VipSpec{Subnet: "tenant-subnet"},
				Status:     status,
			}, metav1.CreateOptions{})
			require.NoError(t, err)

			if tc.lspChecked {
				fixture.mockOvnClient.EXPECT().GetLogicalSwitchPort("app-0.tenant", true).
					Return(&ovnnb.LogicalSwitchPort{Name: "app-0.tenant"}, nil).AnyTimes()
			}
			fixture.mockOvnClient.EXPECT().GetLoadBalancer("vpc1-tcp", true).Return(nil, nil)
			var claim ovs.LoadBalancerVipClaim
			fixture.mockOvnClient.EXPECT().LoadBalancerClaimVip("vpc1-tcp", "192.0.2.15:80", gomock.Any()).
				DoAndReturn(func(_, _ string, c ovs.LoadBalancerVipClaim) error { claim = c; return nil })

			err = controller.handleUpdateEndpointSlice("tenant/app")
			if tc.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.wantErr)
			}
			require.False(t, claim.HealthCheck)
			require.Empty(t, claim.IPPortMappings)
			require.Len(t, claim.Backends, len(tc.addresses))
		})
	}
}

func TestEndpointSliceReconcileServiceOwnership(t *testing.T) {
	service := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:       "default",
			Name:            "app",
			UID:             "current-service",
			ResourceVersion: "2",
			Annotations: map[string]string{
				util.SwitchLBRuleVipsAnnotation: "192.0.2.15",
				util.ServiceHealthCheck:         "false",
			},
		},
		Spec: corev1.ServiceSpec{
			Type:      corev1.ServiceTypeClusterIP,
			ClusterIP: corev1.ClusterIPNone,
			Ports:     []corev1.ServicePort{{Name: "http", Port: 80, Protocol: corev1.ProtocolTCP}},
		},
	}
	vpc := &fabricv1.Vpc{
		ObjectMeta: metav1.ObjectMeta{Name: util.DefaultVpc},
		Status: fabricv1.VpcStatus{
			TCPLoadBalancer:        "tcp",
			TCPSessionLoadBalancer: "tcp-affinity",
		},
	}

	t.Run("ignore the replaced Service", func(t *testing.T) {
		fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Services: []*corev1.Service{service}, Vpcs: []*fabricv1.Vpc{vpc}})
		require.NoError(t, err)
		old := service.DeepCopy()
		old.UID = "previous-service"
		indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
		require.NoError(t, indexer.Add(old))
		fc.fakeController.servicesLister = corelisters.NewServiceLister(indexer)

		err = fc.fakeController.handleUpdateEndpointSlice("default/app")
		require.ErrorContains(t, err, "changed before its endpoints could be applied")
		current, err := fc.fakeController.config.KubeClient.CoreV1().Services("default").Get(context.Background(), "app", metav1.GetOptions{})
		require.NoError(t, err)
		require.NotContains(t, current.Annotations, util.VpcAnnotation)
	})

	t.Run("require the Service revision when stamping the VPC", func(t *testing.T) {
		fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Services: []*corev1.Service{service}, Vpcs: []*fabricv1.Vpc{vpc}})
		require.NoError(t, err)
		fc.mockOvnClient.EXPECT().LoadBalancerReleaseVip("tcp", "192.0.2.15:80", "default/app", "current-service").Return(false, nil)
		client := fc.fakeController.config.KubeClient.(*fake.Clientset)
		client.PrependReactor("patch", "services", func(action k8stesting.Action) (bool, runtime.Object, error) {
			patch := action.(k8stesting.PatchAction)
			require.Equal(t, types.MergePatchType, patch.GetPatchType())
			require.Equal(t, "app", patch.GetName())
			require.Equal(t, "default", patch.GetNamespace())

			expected, err := json.Marshal(map[string]any{
				"metadata": map[string]any{
					"uid":             "current-service",
					"resourceVersion": "2",
					"annotations":     map[string]string{util.VpcAnnotation: util.DefaultVpc},
				},
			})
			require.NoError(t, err)
			require.JSONEq(t, string(expected), string(patch.GetPatch()))
			return true, nil, apierrors.NewConflict(schema.GroupResource{Resource: "services"}, "app", errors.New("service changed"))
		})

		err = fc.fakeController.handleUpdateEndpointSlice("default/app")
		require.True(t, apierrors.IsConflict(err), "%v", err)
	})

	t.Run("retain a shared socket in the opposite affinity row", func(t *testing.T) {
		empty := service.DeepCopy()
		empty.Annotations[util.VpcAnnotation] = util.DefaultVpc
		other := empty.DeepCopy()
		other.Name, other.UID = "affinity", "affinity-service"
		other.Spec.SessionAffinity = corev1.ServiceAffinityClientIP
		fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
			Services: []*corev1.Service{empty, other},
			Vpcs:     []*fabricv1.Vpc{vpc},
		})
		require.NoError(t, err)
		fc.fakeController.config.EnableOVNLBPreferLocal = true
		// Only this Service's own record on its own row is released; the row of
		// the other affinity and its user are not referenced at all.
		fc.mockOvnClient.EXPECT().LoadBalancerReleaseVip("tcp", "192.0.2.15:80", "default/app", "current-service").Return(false, nil)

		require.NoError(t, fc.fakeController.handleUpdateEndpointSlice("default/app"))
	})
}

func TestFindServiceKey(t *testing.T) {
	tests := []struct {
		name          string
		endpointSlice *discoveryv1.EndpointSlice
		expectedKey   string
	}{
		{
			name: "valid endpoint slice with service name",
			endpointSlice: &discoveryv1.EndpointSlice{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "default",
					Labels: map[string]string{
						discoveryv1.LabelServiceName: "test-service",
					},
				},
			},
			expectedKey: "default/test-service",
		},
		{
			name: "endpoint slice with empty service name",
			endpointSlice: &discoveryv1.EndpointSlice{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "default",
					Labels: map[string]string{
						discoveryv1.LabelServiceName: "",
					},
				},
			},
			expectedKey: "",
		},
		{
			name: "endpoint slice with no labels",
			endpointSlice: &discoveryv1.EndpointSlice{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "default",
				},
			},
			expectedKey: "",
		},
		{
			name:          "nil endpoint slice",
			endpointSlice: nil,
			expectedKey:   "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := findServiceKey(tt.endpointSlice)
			if result != tt.expectedKey {
				t.Errorf("findServiceKey() = %q, want %q", result, tt.expectedKey)
			}
		})
	}
}

func TestEndpointBackendTerminatingFallback(t *testing.T) {
	yes, no := true, false
	portName, port := "http", int32(8080)
	endpoint := func(address string, ready, serving, terminating *bool) discoveryv1.Endpoint {
		return discoveryv1.Endpoint{
			Addresses:  []string{address},
			Conditions: discoveryv1.EndpointConditions{Ready: ready, Serving: serving, Terminating: terminating},
		}
	}
	draining := endpoint("10.0.0.2", &no, &yes, &yes)
	stopped := endpoint("10.0.0.3", &no, &no, &yes)
	starting := endpoint("10.0.0.4", &no, &no, &no)
	ready := endpoint("10.0.0.5", &yes, &yes, &no)

	for _, tc := range []struct {
		name      string
		endpoints []discoveryv1.Endpoint
		want      []string
	}{
		{name: "serving terminating endpoints keep the traffic", endpoints: []discoveryv1.Endpoint{draining, stopped, starting}, want: []string{"10.0.0.2:8080"}},
		{name: "a ready endpoint takes over", endpoints: []discoveryv1.Endpoint{draining, ready}, want: []string{"10.0.0.5:8080"}},
		{name: "nothing serves", endpoints: []discoveryv1.Endpoint{stopped, starting}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			slices := []*discoveryv1.EndpointSlice{{
				Ports:     []discoveryv1.EndpointPort{{Name: &portName, Port: &port}},
				Endpoints: tc.endpoints,
			}}
			got := (&Controller{}).getEndpointBackend(slices, corev1.ServicePort{Name: "http"}, "192.0.2.1")
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestEndpointReady(t *testing.T) {
	trueVal := true
	falseVal := false
	tests := []struct {
		name     string
		endpoint discoveryv1.Endpoint
		want     bool
	}{
		{
			name: "Ready is nil (should be ready)",
			endpoint: discoveryv1.Endpoint{
				Conditions: discoveryv1.EndpointConditions{
					Ready: nil,
				},
			},
			want: true,
		},
		{
			name: "Ready is true",
			endpoint: discoveryv1.Endpoint{
				Conditions: discoveryv1.EndpointConditions{
					Ready: &trueVal,
				},
			},
			want: true,
		},
		{
			name: "Ready is false",
			endpoint: discoveryv1.Endpoint{
				Conditions: discoveryv1.EndpointConditions{
					Ready: &falseVal,
				},
			},
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := endpointReady(tt.endpoint)
			if got != tt.want {
				t.Errorf("endpointReady() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestGetEndpointTargetLSPNameFromProvider(t *testing.T) {
	tests := []struct {
		name     string
		pod      *corev1.Pod
		provider string
		expected string
	}{
		{
			name: "No provider, faulty pod",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "",
					Namespace: "",
				},
			},
			provider: "",
			expected: ".",
		},
		{
			name: "Endpoint empty with default provider and faulty pod",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "",
					Namespace: "",
				},
			},
			provider: util.OvnProvider,
			expected: ".",
		},
		{
			name: "Pod target with no provider",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "some-pod-1d8fn",
					Namespace: "default",
				},
			},
			provider: "",
			expected: "some-pod-1d8fn.default",
		},
		{
			name: "Pod target with default provider",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "some-pod-1d8fn",
					Namespace: "default",
				},
			},
			provider: util.OvnProvider,
			expected: "some-pod-1d8fn.default",
		},
		{
			name: "Pod target with custom provider",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "some-pod-1d8fn",
					Namespace: "default",
				},
			},
			provider: "custom.provider",
			expected: "some-pod-1d8fn.default.custom.provider",
		},
		{
			name: "VM target with no provider",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "virt-launcher-some-vm-67jd3",
					Namespace: "default",
					Annotations: map[string]string{
						fmt.Sprintf(util.VMAnnotationTemplate, util.OvnProvider): "some-vm",
					},
				},
			},
			provider: "",
			expected: "some-vm.default",
		},
		{
			name: "VM target with default provider",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "virt-launcher-some-vm-67jd3",
					Namespace: "default",
					Annotations: map[string]string{
						fmt.Sprintf(util.VMAnnotationTemplate, util.OvnProvider): "some-vm",
					},
				},
			},
			provider: util.OvnProvider,
			expected: "some-vm.default",
		},
		{
			name: "VM target with custom provider",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "virt-launcher-some-vm-67jd3",
					Namespace: "default",
					Annotations: map[string]string{
						fmt.Sprintf(util.VMAnnotationTemplate, "custom.provider"): "some-vm",
					},
				},
			},
			provider: "custom.provider",
			expected: "some-vm.default.custom.provider",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := getEndpointTargetLSPNameFromProvider(tt.pod, tt.provider)
			if result != tt.expected {
				t.Errorf("getEndpointTargetLSPName() = %q, want %q", result, tt.expected)
			}
		})
	}
}

func TestGetMatchingProviderForAddress(t *testing.T) {
	tests := []struct {
		name      string
		pod       *corev1.Pod
		providers []string
		address   string
		expected  string
	}{
		{
			name: "IP is on default provider and single stack",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						fmt.Sprintf(util.IPAddressAnnotationTemplate, util.OvnProvider): "1.1.1.1",
					},
				},
			},
			providers: []string{util.OvnProvider},
			address:   "1.1.1.1",
			expected:  util.OvnProvider,
		},
		{
			name: "IP is on default provider and dual stack",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						fmt.Sprintf(util.IPAddressAnnotationTemplate, util.OvnProvider): "1.1.1.1,fd00::a",
					},
				},
			},
			providers: []string{util.OvnProvider},
			address:   "fd00::a",
			expected:  util.OvnProvider,
		},
		{
			name: "IP is on custom provider and dual stack",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						fmt.Sprintf(util.IPAddressAnnotationTemplate, "custom.provider"): "1.1.1.1,fd00::a",
					},
				},
			},
			providers: []string{"custom.provider"},
			address:   "fd00::a",
			expected:  "custom.provider",
		},
		{
			name: "IP is on custom provider with multiple other providers present on the pod",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						fmt.Sprintf(util.IPAddressAnnotationTemplate, util.OvnProvider):  "10.0.0.1,fd10:0:0::1",
						fmt.Sprintf(util.IPAddressAnnotationTemplate, "first.provider"):  "1.1.1.1,fd00::a",
						fmt.Sprintf(util.IPAddressAnnotationTemplate, "second.provider"): "2.2.2.2,fd00::b",
						fmt.Sprintf(util.IPAddressAnnotationTemplate, "third.provider"):  "3.3.3.3,fd00::c",
					},
				},
			},
			providers: []string{util.OvnProvider, "first.provider", "second.provider", "third.provider"},
			address:   "fd00::b",
			expected:  "second.provider",
		},
		{
			name: "No provider is matching",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						fmt.Sprintf(util.IPAddressAnnotationTemplate, util.OvnProvider): "10.0.0.1,fd10:0:0::1",
					},
				},
			},
			providers: []string{util.OvnProvider},
			address:   "fd00::b",
			expected:  "",
		},
		{
			name: "No annotation is present",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: nil,
				},
			},
			providers: []string{},
			address:   "fd00::b",
			expected:  "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := getMatchingProviderForAddress(tt.pod, tt.providers, tt.address)
			if result != tt.expected {
				t.Errorf("getMatchingProviderForAddress() = %q, want %q", result, tt.expected)
			}
		})
	}
}

func TestServiceHasSelector(t *testing.T) {
	tests := []struct {
		name     string
		service  *corev1.Service
		expected bool
	}{
		{
			name: "Service has no selector",
			service: &corev1.Service{Spec: corev1.ServiceSpec{
				Selector: nil,
			}},
			expected: false,
		},
		{
			name: "Service has empty selectors",
			service: &corev1.Service{Spec: corev1.ServiceSpec{
				Selector: map[string]string{},
			}},
			expected: false,
		},
		{
			name: "Service has one selector",
			service: &corev1.Service{Spec: corev1.ServiceSpec{
				Selector: map[string]string{
					"a": "b",
				},
			}},
			expected: true,
		},
		{
			name: "Service has multiple selectors",
			service: &corev1.Service{Spec: corev1.ServiceSpec{
				Selector: map[string]string{
					"a": "b",
					"c": "d",
				},
			}},
			expected: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := serviceHasSelector(tt.service)
			if result != tt.expected {
				t.Errorf("serviceHasSelector() = %t, want %t", result, tt.expected)
			}
		})
	}
}

func TestServiceHealthChecksDisabled(t *testing.T) {
	tests := []struct {
		name     string
		svc      *corev1.Service
		expected bool
	}{
		{
			name: "no annotation on the service",
			svc: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "default",
				},
			},
			expected: false,
		},
		{
			name: "unrelated annotation on the service",
			svc: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Namespace:   "default",
					Annotations: map[string]string{"key": "value"},
				},
			},
			expected: false,
		},
		{
			name: "annotation to enable checks",
			svc: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Namespace:   "default",
					Annotations: map[string]string{util.ServiceHealthCheck: "true"},
				},
			},
			expected: false,
		},
		{
			name: "malformed annotation to enable checks (will be ignored)",
			svc: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Namespace:   "default",
					Annotations: map[string]string{util.ServiceHealthCheck: "invalid"},
				},
			},
			expected: false,
		},
		{
			name: "annotation to disable checks",
			svc: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Namespace:   "default",
					Annotations: map[string]string{util.ServiceHealthCheck: "false"},
				},
			},
			expected: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := serviceHealthChecksDisabled(tt.svc)
			if result != tt.expected {
				t.Errorf("findServiceKey() = %t, want %t", result, tt.expected)
			}
		})
	}
}

func TestReplaceEndpointAddressesWithSecondaryIPs(t *testing.T) {
	tests := []struct {
		name               string
		endpointSlices     []*discoveryv1.EndpointSlice
		pods               []*corev1.Pod
		networkAttachments []*nadv1.NetworkAttachmentDefinition
		subnets            []*fabricv1.Subnet
		expectedChanges    map[string]string
		expectError        bool
		description        string
	}{
		{
			name: "Replace primary IP with secondary IP from network attachment",
			endpointSlices: []*discoveryv1.EndpointSlice{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-service-slice",
						Namespace: "default",
					},
					Endpoints: []discoveryv1.Endpoint{
						{
							Addresses: []string{"10.244.0.5"},
							TargetRef: &corev1.ObjectReference{
								Kind: util.KindPod,
								Name: "test-pod-1",
							},
						},
					},
				},
			},
			pods: []*corev1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-pod-1",
						Namespace: "default",
						Annotations: map[string]string{
							nadv1.NetworkAttachmentAnnot: `[{"name": "net1"}]`,

							fmt.Sprintf(util.LogicalSwitchAnnotationTemplate, "net1.default.fabric"): "net1-subnet",
							fmt.Sprintf(util.LogicalRouterAnnotationTemplate, "net1.default.fabric"): "net1-vpc",
							fmt.Sprintf(util.IPAddressAnnotationTemplate, "net1.default.fabric"):     "192.168.1.10",
						},
					},
					Status: corev1.PodStatus{
						PodIP: "10.244.0.5",
					},
				},
			},
			networkAttachments: []*nadv1.NetworkAttachmentDefinition{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "net1",
						Namespace: "default",
					},
					Spec: nadv1.NetworkAttachmentDefinitionSpec{
						Config: `{
							"cniVersion": "0.3.1",
							"name": "net1",
							"type": "fabric",
							"server_socket": "/run/openvswitch/fabric-daemon.sock",
							"provider": "net1.default.fabric"
						}`,
					},
				},
			},
			subnets: []*fabricv1.Subnet{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "net1-subnet",
					},
					Spec: fabricv1.SubnetSpec{
						CIDRBlock: "192.168.1.0/24",
						Provider:  "net1.default.fabric",
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "ovn-default",
					},
					Spec: fabricv1.SubnetSpec{
						CIDRBlock: "10.244.0.0/24",
						Provider:  util.OvnProvider,
					},
				},
			},
			expectedChanges: map[string]string{
				"10.244.0.5": "192.168.1.10",
			},
			expectError: false,
			description: "Should replace primary IP with secondary IP from first provider",
		},
		{
			name: "Replace primary IP with secondary IP from network attachment with format <namespace>/<name>",
			endpointSlices: []*discoveryv1.EndpointSlice{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-service-slice",
						Namespace: "default",
					},
					Endpoints: []discoveryv1.Endpoint{
						{
							Addresses: []string{"10.244.0.5"},
							TargetRef: &corev1.ObjectReference{
								Kind: util.KindPod,
								Name: "test-pod-1",
							},
						},
					},
				},
			},
			pods: []*corev1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-pod-1",
						Namespace: "default",
						Annotations: map[string]string{
							nadv1.NetworkAttachmentAnnot: "default/net1",

							fmt.Sprintf(util.LogicalSwitchAnnotationTemplate, "net1.default.fabric"): "net1-subnet",
							fmt.Sprintf(util.LogicalRouterAnnotationTemplate, "net1.default.fabric"): "net1-vpc",
							fmt.Sprintf(util.IPAddressAnnotationTemplate, "net1.default.fabric"):     "192.168.1.10",
						},
					},
					Status: corev1.PodStatus{
						PodIP: "10.244.0.5",
					},
				},
			},
			networkAttachments: []*nadv1.NetworkAttachmentDefinition{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "net1",
						Namespace: "default",
					},
					Spec: nadv1.NetworkAttachmentDefinitionSpec{
						Config: `{
							"cniVersion": "0.3.1",
							"name": "net1",
							"type": "fabric",
							"server_socket": "/run/openvswitch/fabric-daemon.sock",
							"provider": "net1.default.fabric"
						}`,
					},
				},
			},
			subnets: []*fabricv1.Subnet{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "net1-subnet",
					},
					Spec: fabricv1.SubnetSpec{
						CIDRBlock: "192.168.1.0/24",
						Provider:  "net1.default.fabric",
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "ovn-default",
					},
					Spec: fabricv1.SubnetSpec{
						CIDRBlock: "10.244.0.0/24",
						Provider:  util.OvnProvider,
					},
				},
			},
			expectedChanges: map[string]string{
				"10.244.0.5": "192.168.1.10",
			},
			expectError: false,
			description: "Should replace primary IP with secondary IP from first provider",
		},
		{
			name: "Pod without network attachment - no changes",
			endpointSlices: []*discoveryv1.EndpointSlice{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-service-slice",
						Namespace: "default",
					},
					Endpoints: []discoveryv1.Endpoint{
						{
							Addresses: []string{"10.244.0.5"},
							TargetRef: &corev1.ObjectReference{
								Kind: util.KindPod,
								Name: "test-pod-1",
							},
						},
					},
				},
			},
			pods: []*corev1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-pod-1",
						Namespace: "default",

						Annotations: map[string]string{
							fmt.Sprintf(util.LogicalSwitchAnnotationTemplate, util.OvnProvider): "default-subnet",
							fmt.Sprintf(util.LogicalRouterAnnotationTemplate, util.OvnProvider): "ovn-cluster",
							fmt.Sprintf(util.IPAddressAnnotationTemplate, util.OvnProvider):     "10.244.0.5",
						},
					},
					Status: corev1.PodStatus{
						PodIP: "10.244.0.5",
					},
				},
			},
			networkAttachments: []*nadv1.NetworkAttachmentDefinition{},
			subnets: []*fabricv1.Subnet{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "default-subnet",
					},
					Spec: fabricv1.SubnetSpec{
						CIDRBlock: "10.244.0.0/24",
						Provider:  util.OvnProvider,
					},
				},
			},
			expectedChanges: map[string]string{},
			expectError:     false,
			description:     "Should not change endpoints for pods without network attachments",
		},
		{
			name: "Pod with multiple network attachments",
			endpointSlices: []*discoveryv1.EndpointSlice{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-service-slice",
						Namespace: "default",
					},
					Endpoints: []discoveryv1.Endpoint{
						{
							Addresses: []string{"10.244.0.5"},
							TargetRef: &corev1.ObjectReference{
								Kind: util.KindPod,
								Name: "test-pod-1",
							},
						},
					},
				},
			},
			pods: []*corev1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-pod-1",
						Namespace: "default",
						Annotations: map[string]string{
							nadv1.NetworkAttachmentAnnot: `[{"name": "net1"}, {"name": "net2"}]`,

							fmt.Sprintf(util.LogicalSwitchAnnotationTemplate, "net1.default.fabric"): "net1-subnet",
							fmt.Sprintf(util.LogicalRouterAnnotationTemplate, "net1.default.fabric"): "net1-vpc",
							fmt.Sprintf(util.IPAddressAnnotationTemplate, "net1.default.fabric"):     "192.168.1.10",

							fmt.Sprintf(util.LogicalSwitchAnnotationTemplate, "net2.default.fabric"): "net2-subnet",
							fmt.Sprintf(util.LogicalRouterAnnotationTemplate, "net2.default.fabric"): "net2-vpc",
							fmt.Sprintf(util.IPAddressAnnotationTemplate, "net2.default.fabric"):     "192.168.2.10",
						},
					},
					Status: corev1.PodStatus{
						PodIP: "10.244.0.5",
					},
				},
			},
			networkAttachments: []*nadv1.NetworkAttachmentDefinition{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "net1",
						Namespace: "default",
					},
					Spec: nadv1.NetworkAttachmentDefinitionSpec{
						Config: `{
							"cniVersion": "0.3.1",
							"name": "net1",
							"type": "fabric",
							"server_socket": "/run/openvswitch/fabric-daemon.sock",
							"provider": "net1.default.fabric"
						}`,
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "net2",
						Namespace: "default",
					},
					Spec: nadv1.NetworkAttachmentDefinitionSpec{
						Config: `{
							"cniVersion": "0.3.1",
							"name": "net2",
							"type": "fabric",
							"server_socket": "/run/openvswitch/fabric-daemon.sock",
							"provider": "net2.default.fabric"
						}`,
					},
				},
			},
			subnets: []*fabricv1.Subnet{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "net1-subnet",
					},
					Spec: fabricv1.SubnetSpec{
						CIDRBlock: "192.168.1.0/24",
						Provider:  "net1.default.fabric",
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "net2-subnet",
					},
					Spec: fabricv1.SubnetSpec{
						CIDRBlock: "192.168.2.0/24",
						Provider:  "net2.default.fabric",
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "ovn-default",
					},
					Spec: fabricv1.SubnetSpec{
						CIDRBlock: "10.244.0.0/24",
						Provider:  util.OvnProvider,
					},
				},
			},

			expectedChanges: map[string]string{
				"10.244.0.5": "192.168.1.10",
			},
			expectError: false,
			description: "Should replace primary IP with secondary IP from first provider",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeController, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
				NetworkAttachments: tt.networkAttachments,
				Subnets:            tt.subnets,
				Pods:               tt.pods,
			})
			require.NoError(t, err, "Failed to create fake controller")

			controller := fakeController.fakeController

			originalAddresses := make(map[string][]string)
			for i, slice := range tt.endpointSlices {
				for j, endpoint := range slice.Endpoints {
					key := fmt.Sprintf("%d-%d", i, j)
					originalAddresses[key] = make([]string, len(endpoint.Addresses))
					copy(originalAddresses[key], endpoint.Addresses)
				}
			}

			err = controller.replaceEndpointAddressesWithSecondaryIPs(tt.endpointSlices, tt.pods)

			if tt.expectError {
				assert.Error(t, err, "Expected an error but got none")
				return
			}
			require.NoError(t, err, "Unexpected error from replaceEndpointAddressesWithSecondaryIPs")

			changesFound := make(map[string]string)
			for i, slice := range tt.endpointSlices {
				for j, endpoint := range slice.Endpoints {
					key := fmt.Sprintf("%d-%d", i, j)
					originalAddrs := originalAddresses[key]

					for k, newAddr := range endpoint.Addresses {
						if k < len(originalAddrs) && originalAddrs[k] != newAddr {
							changesFound[originalAddrs[k]] = newAddr
						}
					}
				}
			}

			assert.Equal(t, len(tt.expectedChanges), len(changesFound),
				"Number of changes mismatch. Expected: %v, Got: %v", tt.expectedChanges, changesFound)

			for originalIP, expectedNewIP := range tt.expectedChanges {
				actualNewIP, exists := changesFound[originalIP]
				assert.True(t, exists, "Expected change from %s to %s, but no change found", originalIP, expectedNewIP)
				if exists {
					assert.Equal(t, expectedNewIP, actualNewIP, "Expected change from %s to %s, but got %s", originalIP, expectedNewIP, actualNewIP)
				}
			}
		})
	}
}

const twoInterfaceProvider = "vpc.kube-system." + util.OvnProvider

func twoInterfaceTestOptions(pod *corev1.Pod) *FakeControllerOptions {
	return &FakeControllerOptions{
		Pods: []*corev1.Pod{pod},
		NetworkAttachments: []*nadv1.NetworkAttachmentDefinition{{
			ObjectMeta: metav1.ObjectMeta{Name: "vpc", Namespace: "kube-system"},
			Spec: nadv1.NetworkAttachmentDefinitionSpec{
				Config: `{"cniVersion": "0.3.1", "name": "vpc", "type": "fabric", "provider": "` + twoInterfaceProvider + `"}`,
			},
		}},
		Subnets: []*fabricv1.Subnet{
			{
				ObjectMeta: metav1.ObjectMeta{Name: util.DefaultSubnet},
				Spec:       fabricv1.SubnetSpec{CIDRBlock: "10.244.0.0/24", Vpc: util.DefaultVpc, Provider: util.OvnProvider},
			},
			{
				ObjectMeta: metav1.ObjectMeta{Name: "customer"},
				Spec:       fabricv1.SubnetSpec{CIDRBlock: "192.168.1.0/24", Vpc: "tenant-vpc", Provider: util.OvnProvider},
			},
		},
	}
}

func twoInterfacePod(secondaryIPs string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "backend",
			Namespace: "default",
			Annotations: map[string]string{
				nadv1.NetworkAttachmentAnnot: "kube-system/vpc",

				fmt.Sprintf(util.LogicalSwitchAnnotationTemplate, util.OvnProvider): util.DefaultSubnet,
				fmt.Sprintf(util.LogicalRouterAnnotationTemplate, util.OvnProvider): util.DefaultVpc,
				fmt.Sprintf(util.IPAddressAnnotationTemplate, util.OvnProvider):     "10.244.0.5",

				fmt.Sprintf(util.LogicalSwitchAnnotationTemplate, twoInterfaceProvider): "customer",
				fmt.Sprintf(util.LogicalRouterAnnotationTemplate, twoInterfaceProvider): "tenant-vpc",
				fmt.Sprintf(util.IPAddressAnnotationTemplate, twoInterfaceProvider):     secondaryIPs,
			},
		},
		Status: corev1.PodStatus{PodIP: "10.244.0.5"},
	}
}

func twoInterfaceService(annotations, selector map[string]string) *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "svc", Namespace: "default", Annotations: annotations},
		Spec:       corev1.ServiceSpec{Selector: selector},
	}
}

func twoInterfaceSlice(addressType discoveryv1.AddressType, address string) *discoveryv1.EndpointSlice {
	return &discoveryv1.EndpointSlice{
		ObjectMeta:  metav1.ObjectMeta{Name: "svc-slice-" + string(addressType), Namespace: "default"},
		AddressType: addressType,
		Ports:       []discoveryv1.EndpointPort{{Name: new("http"), Port: new(int32(80))}},
		Endpoints: []discoveryv1.Endpoint{{
			Addresses: []string{address},
			TargetRef: &corev1.ObjectReference{Kind: util.KindPod, Namespace: "default", Name: "backend"},
		}},
	}
}

func TestReplaceEndpointAddressesWithVpcIPs(t *testing.T) {
	selector := map[string]string{"app": "db"}
	tests := []struct {
		name        string
		annotations map[string]string
		selector    map[string]string
		secondary   string
		want        string
	}{
		{
			name:        "vpc of the secondary interface",
			annotations: map[string]string{util.LogicalRouterAnnotation: "tenant-vpc"},
			selector:    selector,
			secondary:   "192.168.1.10",
			want:        "192.168.1.10",
		},
		{
			name:        "vpc and subnet of the secondary interface",
			annotations: map[string]string{util.LogicalRouterAnnotation: "tenant-vpc", util.LogicalSwitchAnnotation: "customer"},
			selector:    selector,
			secondary:   "192.168.1.10",
			want:        "192.168.1.10",
		},
		{
			name:        "subnet only",
			annotations: map[string]string{util.LogicalSwitchAnnotation: "customer"},
			selector:    selector,
			secondary:   "192.168.1.10",
			want:        "192.168.1.10",
		},
		{
			name:        "vpc of the primary interface keeps the primary address",
			annotations: map[string]string{util.LogicalRouterAnnotation: util.DefaultVpc},
			selector:    selector,
			secondary:   "192.168.1.10",
			want:        "10.244.0.5",
		},
		{
			name:        "subnet of the primary interface keeps the primary address",
			annotations: map[string]string{util.LogicalSwitchAnnotation: util.DefaultSubnet},
			selector:    selector,
			secondary:   "192.168.1.10",
			want:        "10.244.0.5",
		},
		{
			name:        "vpc matches but subnet does not",
			annotations: map[string]string{util.LogicalRouterAnnotation: "tenant-vpc", util.LogicalSwitchAnnotation: "other"},
			selector:    selector,
			secondary:   "192.168.1.10",
			want:        "10.244.0.5",
		},
		{
			name:        "unknown vpc",
			annotations: map[string]string{util.LogicalRouterAnnotation: "other-vpc"},
			selector:    selector,
			secondary:   "192.168.1.10",
			want:        "10.244.0.5",
		},
		{
			name:      "service without vpc or subnet",
			selector:  selector,
			secondary: "192.168.1.10",
			want:      "10.244.0.5",
		},
		{
			name:        "service without selector",
			annotations: map[string]string{util.LogicalRouterAnnotation: "tenant-vpc"},
			secondary:   "192.168.1.10",
			want:        "10.244.0.5",
		},
		{
			name:        "secondary interface without address",
			annotations: map[string]string{util.LogicalRouterAnnotation: "tenant-vpc"},
			selector:    selector,
			secondary:   "",
			want:        "10.244.0.5",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fc, err := newFakeControllerWithOptions(t, twoInterfaceTestOptions(twoInterfacePod(tt.secondary)))
			require.NoError(t, err)

			original := twoInterfaceSlice(discoveryv1.AddressTypeIPv4, "10.244.0.5")
			slices := []*discoveryv1.EndpointSlice{original}

			err = fc.fakeController.replaceEndpointAddressesWithVpcIPs(twoInterfaceService(tt.annotations, tt.selector), slices)
			require.NoError(t, err)

			require.Len(t, slices, 1)
			require.Len(t, slices[0].Endpoints, 1)
			assert.Equal(t, []string{tt.want}, slices[0].Endpoints[0].Addresses)
			assert.Equal(t, []string{"10.244.0.5"}, original.Endpoints[0].Addresses, "the shared slice must not be mutated")
		})
	}
}

func TestReplaceEndpointAddressesWithVpcIPsDualStack(t *testing.T) {
	fc, err := newFakeControllerWithOptions(t, twoInterfaceTestOptions(twoInterfacePod("192.168.1.10,fd00:1::10")))
	require.NoError(t, err)

	slices := []*discoveryv1.EndpointSlice{
		twoInterfaceSlice(discoveryv1.AddressTypeIPv4, "10.244.0.5"),
		twoInterfaceSlice(discoveryv1.AddressTypeIPv6, "fd00:244::5"),
	}
	svc := twoInterfaceService(map[string]string{util.LogicalRouterAnnotation: "tenant-vpc"}, map[string]string{"app": "db"})

	require.NoError(t, fc.fakeController.replaceEndpointAddressesWithVpcIPs(svc, slices))
	assert.Equal(t, []string{"192.168.1.10"}, slices[0].Endpoints[0].Addresses)
	assert.Equal(t, []string{"fd00:1::10"}, slices[1].Endpoints[0].Addresses)
}

func TestReplaceEndpointAddressesWithVpcIPsDropsFamilyWithoutSecondaryAddress(t *testing.T) {
	fc, err := newFakeControllerWithOptions(t, twoInterfaceTestOptions(twoInterfacePod("192.168.1.10")))
	require.NoError(t, err)

	slices := []*discoveryv1.EndpointSlice{twoInterfaceSlice(discoveryv1.AddressTypeIPv6, "fd00:244::5")}
	svc := twoInterfaceService(map[string]string{util.LogicalRouterAnnotation: "tenant-vpc"}, map[string]string{"app": "db"})

	require.NoError(t, fc.fakeController.replaceEndpointAddressesWithVpcIPs(svc, slices))
	assert.Empty(t, slices[0].Endpoints[0].Addresses)
}

func TestReplaceEndpointAddressesWithVpcIPsSkipsMissingPod(t *testing.T) {
	fc, err := newFakeControllerWithOptions(t, twoInterfaceTestOptions(twoInterfacePod("192.168.1.10")))
	require.NoError(t, err)

	slice := twoInterfaceSlice(discoveryv1.AddressTypeIPv4, "10.244.0.9")
	slice.Endpoints[0].TargetRef.Name = "gone"
	slices := []*discoveryv1.EndpointSlice{slice}
	svc := twoInterfaceService(map[string]string{util.LogicalRouterAnnotation: "tenant-vpc"}, map[string]string{"app": "db"})

	require.NoError(t, fc.fakeController.replaceEndpointAddressesWithVpcIPs(svc, slices))
	assert.Equal(t, []string{"10.244.0.9"}, slices[0].Endpoints[0].Addresses)
}

func TestSecondaryAddressMovesLoadBalancerToTheSecondaryVpc(t *testing.T) {
	fc, err := newFakeControllerWithOptions(t, twoInterfaceTestOptions(twoInterfacePod("192.168.1.10")))
	require.NoError(t, err)
	ctrl := fc.fakeController

	slices := []*discoveryv1.EndpointSlice{twoInterfaceSlice(discoveryv1.AddressTypeIPv4, "10.244.0.5")}
	svc := twoInterfaceService(map[string]string{util.LogicalRouterAnnotation: "tenant-vpc"}, map[string]string{"app": "db"})

	vpcName, subnetName, err := ctrl.getVpcAndSubnetForEndpoints(slices, svc)
	require.NoError(t, err)
	assert.Equal(t, util.DefaultVpc, vpcName, "the primary address sits in the default vpc")
	assert.Equal(t, util.DefaultSubnet, subnetName)

	require.NoError(t, ctrl.replaceEndpointAddressesWithVpcIPs(svc, slices))
	vpcName, subnetName, err = ctrl.getVpcAndSubnetForEndpoints(slices, svc)
	require.NoError(t, err)
	assert.Equal(t, "tenant-vpc", vpcName)
	assert.Equal(t, "customer", subnetName)

	backends := ctrl.getEndpointBackend(slices, corev1.ServicePort{Name: "http"}, "192.168.1.100")
	assert.Equal(t, []string{"192.168.1.10:80"}, backends)
}

func TestStaticSwitchLoadBalancerKeepsItsDeclaredVPC(t *testing.T) {
	fc, err := newFakeControllerWithOptions(t, twoInterfaceTestOptions(twoInterfacePod("192.168.1.10")))
	require.NoError(t, err)
	svc := twoInterfaceService(map[string]string{
		util.LogicalRouterAnnotation:    "tenant-vpc",
		util.SwitchLBRuleVipsAnnotation: "100.69.0.10",
	}, map[string]string{"app": "db"})
	vpcName, _, err := fc.fakeController.getVpcAndSubnetForEndpoints(nil, svc)
	require.NoError(t, err)
	require.Equal(t, "tenant-vpc", vpcName)
	slices := []*discoveryv1.EndpointSlice{twoInterfaceSlice(discoveryv1.AddressTypeIPv4, "10.244.0.5")}
	_, _, err = fc.fakeController.getVpcAndSubnetForEndpoints(slices, svc)
	require.ErrorContains(t, err, "differs from its declared VPC")
}

// checkedFrontend runs one reconcile of a Service whose frontend already has a health check.
// A static one lists plain addresses, as the endpoints of a load balancer rule.
func checkedFrontend(t *testing.T, static, probeReady bool, pods []*corev1.Pod, addresses map[string]string, lb *ovnnb.LoadBalancer) (ovs.LoadBalancerVipClaim, error) {
	t.Helper()
	service := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "tenant", Name: "app", UID: "app-uid", ResourceVersion: "1",
			Annotations: map[string]string{
				util.SwitchLBRuleVipsAnnotation: "192.0.2.15",
				util.LogicalSwitchAnnotation:    "tenant-subnet",
				util.LogicalRouterAnnotation:    "vpc1",
				util.VpcAnnotation:              "vpc1",
			},
		},
		Spec: corev1.ServiceSpec{
			Type: corev1.ServiceTypeClusterIP, ClusterIP: corev1.ClusterIPNone, Selector: map[string]string{"app": "x"},
			Ports: []corev1.ServicePort{{Name: "http", Port: 80, Protocol: corev1.ProtocolTCP}},
		},
	}
	if static {
		service.Spec.Selector = nil
	}
	fixture, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Services: []*corev1.Service{service}, Pods: pods,
		Vpcs:    []*fabricv1.Vpc{{ObjectMeta: metav1.ObjectMeta{Name: "vpc1"}, Status: fabricv1.VpcStatus{TCPLoadBalancer: "vpc1-tcp"}}},
		Subnets: []*fabricv1.Subnet{healthCheckBackendSubnet()},
	})
	require.NoError(t, err)
	controller := fixture.fakeController
	slice := sharedParentSlice(service, map[string]int32{"http": 8080})
	slice.Endpoints = nil
	for name, address := range addresses {
		target := &corev1.ObjectReference{Kind: util.KindPod, Namespace: "tenant", Name: name}
		if static {
			target = &corev1.ObjectReference{Namespace: "tenant"}
		}
		slice.Endpoints = append(slice.Endpoints, discoveryv1.Endpoint{Addresses: []string{address}, TargetRef: target})
	}
	useSharedParentSlices(t, controller, slice)
	status := fabricv1.VipStatus{}
	if probeReady {
		status = fabricv1.VipStatus{V4ip: "10.0.0.10", Mac: "02:00:00:00:00:10"}
	}
	_, err = controller.config.FabricClient.FabricV1().Vips().Create(context.Background(), &fabricv1.Vip{
		ObjectMeta: metav1.ObjectMeta{Name: "tenant-subnet"},
		Spec:       fabricv1.VipSpec{Subnet: "tenant-subnet"},
		Status:     status,
	}, metav1.CreateOptions{})
	require.NoError(t, err)

	mock := fixture.mockOvnClient.EXPECT()
	mock.GetLogicalSwitchPort(gomock.Any(), true).Return(&ovnnb.LogicalSwitchPort{}, nil).AnyTimes()
	mock.GetLoadBalancer("vpc1-tcp", true).Return(lb, nil).AnyTimes()
	mock.ListLoadBalancerHealthChecks(gomock.Any()).
		DoAndReturn(func(filter func(*ovnnb.LoadBalancerHealthCheck) bool) ([]ovnnb.LoadBalancerHealthCheck, error) {
			check := ovnnb.LoadBalancerHealthCheck{UUID: "check", Vip: "192.0.2.15:80"}
			if lb != nil && filter(&check) {
				return []ovnnb.LoadBalancerHealthCheck{check}, nil
			}
			return nil, nil
		}).AnyTimes()
	var claim ovs.LoadBalancerVipClaim
	mock.LoadBalancerClaimVip("vpc1-tcp", "192.0.2.15:80", gomock.Any()).
		DoAndReturn(func(_, _ string, c ovs.LoadBalancerVipClaim) error { claim = c; return nil })

	err = controller.handleUpdateEndpointSlice("tenant/app")
	return claim, err
}

func TestAnUnreadyProbeVIPKeepsAnExistingHealthCheck(t *testing.T) {
	lb := &ovnnb.LoadBalancer{
		Name: "vpc1-tcp", HealthCheck: []string{"check"},
		Vips:           map[string]string{"192.0.2.15:80": "10.0.0.2:8080"},
		IPPortMappings: map[string]string{"10.0.0.2": "app-0.tenant:10.0.0.10"},
	}
	pods := []*corev1.Pod{healthCheckBackendPod("tenant", "app-0", "10.0.0.2"), healthCheckBackendPod("tenant", "app-1", "10.0.0.3")}

	claim, err := checkedFrontend(t, false, false, pods, map[string]string{"app-0": "10.0.0.2", "app-1": "10.0.0.3"}, lb)

	require.ErrorContains(t, err, "is not ready")
	require.True(t, claim.HealthCheck)
	require.Len(t, claim.Backends, 2)
	// new backends are probed from the address which the frontend already uses
	require.Equal(t, map[string]string{"10.0.0.2": "app-0.tenant:10.0.0.10", "10.0.0.3": "app-1.tenant:10.0.0.10"}, claim.IPPortMappings)
}

func TestATerminatingBackendKeepsTheHealthCheckOfTheOthers(t *testing.T) {
	terminating := healthCheckBackendPod("tenant", "app-1", "10.0.0.3")
	terminating.DeletionTimestamp = new(metav1.Now())
	terminating.Finalizers = []string{"test"}
	pods := []*corev1.Pod{healthCheckBackendPod("tenant", "app-0", "10.0.0.2"), terminating}

	claim, err := checkedFrontend(t, false, true, pods, map[string]string{"app-0": "10.0.0.2", "app-1": "10.0.0.3"}, nil)

	require.NoError(t, err)
	require.True(t, claim.HealthCheck)
	require.Equal(t, map[string]string{"10.0.0.2": "app-0.tenant:10.0.0.10"}, claim.IPPortMappings)

	// with nothing else to serve, a check would drop all the traffic
	claim, err = checkedFrontend(t, false, true, pods[1:], map[string]string{"app-1": "10.0.0.3"}, nil)
	require.NoError(t, err)
	require.False(t, claim.HealthCheck)
}

func TestAStoppedStaticBackendKeepsTheHealthCheck(t *testing.T) {
	// app-1 is a stopped VM: no pod has its address, but it was probed before
	lb := &ovnnb.LoadBalancer{
		Name: "vpc1-tcp", HealthCheck: []string{"check"},
		Vips:           map[string]string{"192.0.2.15:80": "10.0.0.2:8080,10.0.0.3:8080"},
		IPPortMappings: map[string]string{"10.0.0.2": "app-0.tenant:10.0.0.10", "10.0.0.3": "app-1.tenant:10.0.0.10"},
	}
	pods := []*corev1.Pod{healthCheckBackendPod("tenant", "app-0", "10.0.0.2")}
	addresses := map[string]string{"app-0": "10.0.0.2", "app-1": "10.0.0.3"}

	claim, err := checkedFrontend(t, true, true, pods, addresses, lb)
	require.NoError(t, err)
	require.True(t, claim.HealthCheck)
	require.Equal(t, lb.IPPortMappings, claim.IPPortMappings)

	// all stopped: without the mappings the check would go when the first one starts
	claim, err = checkedFrontend(t, true, true, nil, addresses, lb)
	require.NoError(t, err)
	require.True(t, claim.HealthCheck)
	require.Equal(t, lb.IPPortMappings, claim.IPPortMappings)

	// OVN never had a port for this address, so it cannot probe it
	delete(lb.IPPortMappings, "10.0.0.3")
	claim, err = checkedFrontend(t, true, true, pods, addresses, lb)
	require.NoError(t, err)
	require.False(t, claim.HealthCheck)
}
