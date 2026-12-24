package controller

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	nadv1 "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"
	"github.com/puzpuzpuz/xsync/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	kubescheme "k8s.io/client-go/kubernetes/scheme"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/record"
	kubevirtv1 "kubevirt.io/api/core/v1"
	"kubevirt.io/client-go/kubecli"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	fabriclister "github.com/cloudyfolks-io/fabric/pkg/client/listers/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/internal"
	"github.com/cloudyfolks-io/fabric/pkg/ipam"
	"github.com/cloudyfolks-io/fabric/pkg/ovs"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

func TestGetPodFabricNetsNonPrimaryCNI(t *testing.T) {
	tests := []struct {
		name                string
		pod                 *corev1.Pod
		networkAttachments  []*nadv1.NetworkAttachmentDefinition
		subnets             []*fabricv1.Subnet
		enableNonPrimaryCNI bool
		expectedNetCount    int
		expectError         bool
		description         string
	}{
		{
			name: "Non-primary CNI mode with network attachments",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pod",
					Namespace: "default",
					Annotations: map[string]string{
						nadv1.NetworkAttachmentAnnot: `[{"name": "net1"}]`,

						fmt.Sprintf(util.LogicalSwitchAnnotationTemplate, "net1.default.fabric"): "net1-subnet",
						fmt.Sprintf(util.LogicalRouterAnnotationTemplate, "net1.default.fabric"): "net1-vpc",
						fmt.Sprintf(util.IPAddressAnnotationTemplate, "net1.default.fabric"):     "192.168.1.10",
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
			},
			enableNonPrimaryCNI: true,
			expectedNetCount:    1,
			expectError:         false,
			description:         "Should return only network attachment definitions in non-primary CNI mode",
		},
		{
			name: "Primary CNI mode vs Non-primary CNI behavior",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pod",
					Namespace: "default",
					Annotations: map[string]string{
						nadv1.NetworkAttachmentAnnot: `[{"name": "net1"}]`,

						fmt.Sprintf(util.LogicalSwitchAnnotationTemplate, "net1.default.fabric"): "net1-subnet",
						fmt.Sprintf(util.LogicalSwitchAnnotationTemplate, util.OvnProvider):      "ovn-default",
						fmt.Sprintf(util.IPAddressAnnotationTemplate, "net1.default.fabric"):     "192.168.1.10",
						fmt.Sprintf(util.IPAddressAnnotationTemplate, util.OvnProvider):          "10.244.0.5",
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
						Default:   true,
					},
				},
			},
			enableNonPrimaryCNI: false,
			expectedNetCount:    2,
			expectError:         false,
			description:         "Should handle both network attachments and default network differently in primary vs non-primary modes",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeController, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
				NetworkAttachments: tt.networkAttachments,
				Subnets:            tt.subnets,
				Pods:               []*corev1.Pod{tt.pod},
			})
			require.NoError(t, err, "Failed to create fake controller")
			controller := fakeController.fakeController

			controller.config.EnableNonPrimaryCNI = tt.enableNonPrimaryCNI

			nets, err := controller.getPodFabricNets(tt.pod)

			if tt.expectError {
				assert.Error(t, err, "Expected an error but got none: %s", tt.description)
				return
			}
			require.NoError(t, err, "Unexpected error: %s", tt.description)

			assert.Equal(t, tt.expectedNetCount, len(nets), "Network count mismatch: %s", tt.description)

			if tt.name == "Primary CNI mode vs Non-primary CNI behavior" {
				controller.config.EnableNonPrimaryCNI = true
				netsNonPrimary, err := controller.getPodFabricNets(tt.pod)
				require.NoError(t, err, "Unexpected error in non-primary mode")
				assert.Equal(t, 1, len(netsNonPrimary), "Non-primary mode should return only network attachments")
			}
		})
	}
}

func TestGetPodFabricNetsReturnsErrorWhenAttachmentProviderHasNoSubnet(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-pod",
			Namespace: "default",
			Annotations: map[string]string{
				nadv1.NetworkAttachmentAnnot: `[{"name": "attachnet-a"}]`,
			},
		},
	}
	nad := &nadv1.NetworkAttachmentDefinition{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "attachnet-a",
			Namespace: "default",
		},
		Spec: nadv1.NetworkAttachmentDefinitionSpec{
			Config: `{
				"cniVersion": "0.3.1",
				"name": "attachnet-a",
				"type": "fabric",
				"server_socket": "/run/openvswitch/fabric-daemon.sock",
				"provider": "attachnet-a.default.fabric"
			}`,
		},
	}
	subnets := []*fabricv1.Subnet{
		{
			ObjectMeta: metav1.ObjectMeta{Name: util.DefaultSubnet},
			Spec: fabricv1.SubnetSpec{
				CIDRBlock: "10.3.0.0/16",
				Provider:  util.OvnProvider,
				Default:   true,
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "mismatch-subnet"},
			Spec: fabricv1.SubnetSpec{
				CIDRBlock: "10.244.0.0/24",
				Provider:  "attachnet-b.default.fabric",
			},
		},
	}

	fakeController, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		NetworkAttachments: []*nadv1.NetworkAttachmentDefinition{nad},
		Subnets:            subnets,
		Pods:               []*corev1.Pod{pod},
	})
	require.NoError(t, err)

	nets, err := fakeController.fakeController.getPodFabricNets(pod)

	require.Error(t, err)
	require.Nil(t, nets)
	require.Contains(t, err.Error(), "provider attachnet-a.default.fabric is not bound to any subnet")
}

func TestAcquireAddressWithSpecifiedSubnet(t *testing.T) {
	tests := []struct {
		name           string
		pod            *corev1.Pod
		namespaces     []*corev1.Namespace
		subnets        []*fabricv1.Subnet
		setupIPAM      func(*Controller)
		expectError    bool
		expectedSubnet string
		description    string
	}{
		{
			name: "User specifies subnet - should succeed",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pod",
					Namespace: "default",
					Annotations: map[string]string{
						util.LogicalSwitchAnnotation: "subnet1",
						util.IPAddressAnnotation:     "10.0.1.10",
					},
				},
			},
			namespaces: []*corev1.Namespace{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "default",
						Annotations: map[string]string{
							util.LogicalSwitchAnnotation: "subnet1,subnet2",
						},
					},
				},
			},
			subnets: []*fabricv1.Subnet{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "subnet1"},
					Spec: fabricv1.SubnetSpec{
						CIDRBlock: "10.0.1.0/24",
						Protocol:  fabricv1.ProtocolIPv4,
						Provider:  util.OvnProvider,
					},
					Status: fabricv1.SubnetStatus{V4AvailableIPs: internal.NewBigInt(100)},
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "subnet2"},
					Spec: fabricv1.SubnetSpec{
						CIDRBlock: "10.0.1.0/24",
						Protocol:  fabricv1.ProtocolIPv4,
						Provider:  util.OvnProvider,
					},
					Status: fabricv1.SubnetStatus{V4AvailableIPs: internal.NewBigInt(100)},
				},
			},
			expectError:    false,
			expectedSubnet: "subnet1",
			description:    "Should allocate from specified subnet",
		},
		{
			name: "User specifies subnet but IP occupied - should NOT fallback",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pod",
					Namespace: "default",
					Annotations: map[string]string{
						util.LogicalSwitchAnnotation: "subnet1",
						util.IPAddressAnnotation:     "10.0.1.10",
					},
				},
			},
			namespaces: []*corev1.Namespace{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "default",
						Annotations: map[string]string{
							util.LogicalSwitchAnnotation: "subnet1,subnet2",
						},
					},
				},
			},
			subnets: []*fabricv1.Subnet{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "subnet1"},
					Spec: fabricv1.SubnetSpec{
						CIDRBlock: "10.0.1.0/24",
						Protocol:  fabricv1.ProtocolIPv4,
						Provider:  util.OvnProvider,
					},
					Status: fabricv1.SubnetStatus{V4AvailableIPs: internal.NewBigInt(100)},
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "subnet2"},
					Spec: fabricv1.SubnetSpec{
						CIDRBlock: "10.0.1.0/24",
						Protocol:  fabricv1.ProtocolIPv4,
						Provider:  util.OvnProvider,
					},
					Status: fabricv1.SubnetStatus{V4AvailableIPs: internal.NewBigInt(100)},
				},
			},
			setupIPAM: func(c *Controller) {
				_, _, _, _ = c.ipam.GetStaticAddress("other-pod.default", "other-pod.default", "10.0.1.10", nil, "subnet1", true)
			},
			expectError: true,
			description: "Should NOT fallback to subnet2 when IP is occupied in specified subnet1",
		},
		{
			name: "No subnet specified - should try all namespace subnets",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pod",
					Namespace: "default",
					Annotations: map[string]string{
						util.IPAddressAnnotation: "10.0.2.10",
					},
				},
			},
			namespaces: []*corev1.Namespace{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "default",
						Annotations: map[string]string{
							util.LogicalSwitchAnnotation: "subnet1,subnet2",
						},
					},
				},
			},
			subnets: []*fabricv1.Subnet{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "subnet1"},
					Spec: fabricv1.SubnetSpec{
						CIDRBlock: "10.0.1.0/24",
						Protocol:  fabricv1.ProtocolIPv4,
						Provider:  util.OvnProvider,
					},
					Status: fabricv1.SubnetStatus{V4AvailableIPs: internal.NewBigInt(100)},
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "subnet2"},
					Spec: fabricv1.SubnetSpec{
						CIDRBlock: "10.0.2.0/24",
						Protocol:  fabricv1.ProtocolIPv4,
						Provider:  util.OvnProvider,
					},
					Status: fabricv1.SubnetStatus{V4AvailableIPs: internal.NewBigInt(100)},
				},
			},
			expectError:    false,
			expectedSubnet: "subnet2",
			description:    "Should try all subnets and find matching one when no subnet specified",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeController, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
				Namespaces: tt.namespaces,
				Subnets:    tt.subnets,
				Pods:       []*corev1.Pod{tt.pod},
			})
			require.NoError(t, err)
			controller := fakeController.fakeController
			controller.ipam = newIPAMForTest(tt.subnets)

			if tt.setupIPAM != nil {
				tt.setupIPAM(controller)
			}

			podNets, err := controller.getPodFabricNets(tt.pod)
			require.NoError(t, err)
			require.Greater(t, len(podNets), 0)

			_, _, _, subnet, err := controller.acquireAddress(tt.pod, podNets[0])

			if tt.expectError {
				assert.Error(t, err, tt.description)
			} else {
				require.NoError(t, err, tt.description)
				assert.Equal(t, tt.expectedSubnet, subnet.Name, tt.description)
			}
		})
	}
}

func TestAcquireStaticAddressHelperPerInterfaceIPAMKey(t *testing.T) {
	subnetName := "test-subnet"
	testSubnet := &fabricv1.Subnet{
		ObjectMeta: metav1.ObjectMeta{Name: subnetName},
		Spec: fabricv1.SubnetSpec{
			CIDRBlock:  "10.0.0.0/24",
			Protocol:   fabricv1.ProtocolIPv4,
			ExcludeIps: []string{"10.0.0.1"},
		},
	}

	nadName := "my-nad"
	nadNamespace := "default"
	ifaceName := "net1"
	staticIP := "10.0.0.10"
	annotationKey := perInterfaceIPAnnotationKey(nadName, nadNamespace, ifaceName)

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-pod",
			Namespace: "default",
			Annotations: map[string]string{
				annotationKey: staticIP,
			},
		},
	}

	podNet := &fabricNet{
		Subnet:        testSubnet,
		ProviderName:  nadName + "." + nadNamespace + ".fabric",
		NadName:       nadName,
		NadNamespace:  nadNamespace,
		InterfaceName: ifaceName,
	}

	nsNets := []*fabricNet{podNet}
	podKey := "default/test-pod"
	portName := podKey

	fakeCtrl, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Subnets: []*fabricv1.Subnet{testSubnet},
		Pods:    []*corev1.Pod{pod},
	})
	require.NoError(t, err)
	ctrl := fakeCtrl.fakeController
	ctrl.ipam = newIPAMForTest([]*fabricv1.Subnet{testSubnet})

	v4IP, _, _, subnet, err := ctrl.acquireStaticAddressHelper(pod, podNet, portName, nil, "", nsNets, false, podKey, "")
	require.NoError(t, err)
	assert.Equal(t, staticIP, v4IP)
	assert.Equal(t, subnetName, subnet.Name)

	ipamSubnet := ctrl.ipam.Subnets[subnetName]
	require.NotNil(t, ipamSubnet)

	assert.NotEmpty(t, ipamSubnet.PodToNicList[podKey],
		"IPAM should register the IP under pod key %q, but PodToNicList has no entry for it", podKey)

	assert.Empty(t, ipamSubnet.PodToNicList[annotationKey],
		"IPAM should NOT register the IP under annotation key %q, but PodToNicList has an entry for it (variable shadowing bug)", annotationKey)

	ctrl.ipam.ReleaseAddressByNic(podKey, portName, subnetName)

	assert.Empty(t, ipamSubnet.PodToNicList[podKey],
		"After ReleaseAddressByNic with pod key, PodToNicList should be empty for %q", podKey)
	assert.Empty(t, ipamSubnet.V4IPToPod[staticIP],
		"After ReleaseAddressByNic, V4IPToPod should not map %q to any pod", staticIP)
}

func TestAcquireAddressWithIPFamily(t *testing.T) {
	dualSubnet := &fabricv1.Subnet{
		ObjectMeta: metav1.ObjectMeta{Name: "dual-subnet"},
		Spec: fabricv1.SubnetSpec{
			CIDRBlock: "10.0.0.0/24,2001:db8::/64",
			Protocol:  fabricv1.ProtocolDual,
			Provider:  util.OvnProvider,
		},
		Status: fabricv1.SubnetStatus{
			V4AvailableIPs: internal.NewBigInt(100),
			V6AvailableIPs: internal.NewBigInt(100),
		},
	}

	t.Run("default network ipv4 only", func(t *testing.T) {
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "pod-v4",
				Namespace: "default",
				Annotations: map[string]string{
					util.LogicalSwitchAnnotation: "dual-subnet",
					util.IPFamilyAnnotation:      "ipv4",
				},
			},
		}

		fakeCtrl, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
			Subnets: []*fabricv1.Subnet{dualSubnet},
			Pods:    []*corev1.Pod{pod},
		})
		require.NoError(t, err)
		ctrl := fakeCtrl.fakeController
		ctrl.ipam = newIPAMForTest([]*fabricv1.Subnet{dualSubnet})

		podNets, err := ctrl.getPodFabricNets(pod)
		require.NoError(t, err)
		require.Len(t, podNets, 1)

		v4, v6, _, subnet, err := ctrl.acquireAddress(pod, podNets[0])
		require.NoError(t, err)
		assert.Equal(t, "dual-subnet", subnet.Name)
		assert.Equal(t, "10.0.0.1", v4)
		assert.Empty(t, v6)
		assert.Equal(t, 1, ctrl.ipam.Subnets["dual-subnet"].V4Using.Len())
		assert.Equal(t, 0, ctrl.ipam.Subnets["dual-subnet"].V6Using.Len())
	})

	t.Run("attachment network ipv6 only", func(t *testing.T) {
		provider := "net1.default.fabric"
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "pod-v6",
				Namespace: "default",
				Annotations: map[string]string{
					fmt.Sprintf(util.LogicalSwitchAnnotationTemplate, provider): "dual-subnet",
					fmt.Sprintf(util.IPFamilyAnnotationTemplate, provider):      "ipv6",
				},
			},
		}
		podNet := &fabricNet{
			Type:         providerTypeOriginal,
			ProviderName: provider,
			Subnet:       dualSubnet,
		}

		fakeCtrl, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
			Subnets: []*fabricv1.Subnet{dualSubnet},
			Pods:    []*corev1.Pod{pod},
		})
		require.NoError(t, err)
		ctrl := fakeCtrl.fakeController
		ctrl.ipam = newIPAMForTest([]*fabricv1.Subnet{dualSubnet})

		v4, v6, _, subnet, err := ctrl.acquireAddress(pod, podNet)
		require.NoError(t, err)
		assert.Equal(t, "dual-subnet", subnet.Name)
		assert.Empty(t, v4)
		assert.Equal(t, "2001:db8::1", v6)
		assert.Equal(t, 0, ctrl.ipam.Subnets["dual-subnet"].V4Using.Len())
		assert.Equal(t, 1, ctrl.ipam.Subnets["dual-subnet"].V6Using.Len())
	})

	t.Run("named ippool honors requested ipv6 family", func(t *testing.T) {
		poolName := "dual-pool"
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "pod-pool-v6",
				Namespace: "default",
				Annotations: map[string]string{
					util.LogicalSwitchAnnotation: "dual-subnet",
					util.IPPoolAnnotation:        poolName,
					util.IPFamilyAnnotation:      "ipv6",
				},
			},
		}
		ippool := &fabricv1.IPPool{
			ObjectMeta: metav1.ObjectMeta{Name: poolName},
			Spec: fabricv1.IPPoolSpec{
				Subnet: "dual-subnet",
				IPs:    []string{"10.0.0.50", "2001:db8::50"},
			},
			Status: fabricv1.IPPoolStatus{
				V4AvailableIPs: internal.NewBigInt(1),
				V6AvailableIPs: internal.NewBigInt(1),
			},
		}

		fakeCtrl, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
			Subnets: []*fabricv1.Subnet{dualSubnet},
			IPPools: []*fabricv1.IPPool{ippool},
			Pods:    []*corev1.Pod{pod},
		})
		require.NoError(t, err)
		ctrl := fakeCtrl.fakeController
		ctrl.ipam = newIPAMForTest([]*fabricv1.Subnet{dualSubnet})
		require.NoError(t, ctrl.ipam.AddOrUpdateIPPool("dual-subnet", poolName, ippool.Spec.IPs))

		podNets, err := ctrl.getPodFabricNets(pod)
		require.NoError(t, err)
		require.Len(t, podNets, 1)

		v4, v6, _, subnet, err := ctrl.acquireAddress(pod, podNets[0])
		require.NoError(t, err)
		assert.Equal(t, "dual-subnet", subnet.Name)
		assert.Empty(t, v4)
		assert.Equal(t, "2001:db8::50", v6)
		assert.Equal(t, 0, ctrl.ipam.Subnets["dual-subnet"].IPPools[poolName].V4Using.Len())
		assert.Equal(t, 1, ctrl.ipam.Subnets["dual-subnet"].IPPools[poolName].V6Using.Len())
	})

	t.Run("same nad multiple interfaces can request different families", func(t *testing.T) {
		provider1 := "net1.default.fabric.net1"
		provider2 := "net1.default.fabric.net2"
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "pod-multi",
				Namespace: "default",
				Annotations: map[string]string{
					fmt.Sprintf(util.LogicalSwitchAnnotationTemplate, provider1): "dual-subnet",
					fmt.Sprintf(util.IPFamilyAnnotationTemplate, provider1):      "ipv4",
					fmt.Sprintf(util.LogicalSwitchAnnotationTemplate, provider2): "dual-subnet",
					fmt.Sprintf(util.IPFamilyAnnotationTemplate, provider2):      "ipv6",
				},
			},
		}

		fakeCtrl, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
			Subnets: []*fabricv1.Subnet{dualSubnet},
			Pods:    []*corev1.Pod{pod},
		})
		require.NoError(t, err)
		ctrl := fakeCtrl.fakeController
		ctrl.ipam = newIPAMForTest([]*fabricv1.Subnet{dualSubnet})

		v4, v6, _, _, err := ctrl.acquireAddress(pod, &fabricNet{Type: providerTypeOriginal, ProviderName: provider1, Subnet: dualSubnet})
		require.NoError(t, err)
		assert.Equal(t, "10.0.0.1", v4)
		assert.Empty(t, v6)

		v4, v6, _, _, err = ctrl.acquireAddress(pod, &fabricNet{Type: providerTypeOriginal, ProviderName: provider2, Subnet: dualSubnet})
		require.NoError(t, err)
		assert.Empty(t, v4)
		assert.Equal(t, "2001:db8::1", v6)
	})
}

func TestAcquireAddressNamespaceIPPoolsFollowTheSubnet(t *testing.T) {
	const poolName = "pool-a"
	subnetA := &fabricv1.Subnet{
		ObjectMeta: metav1.ObjectMeta{Name: "subnet-a"},
		Spec:       fabricv1.SubnetSpec{CIDRBlock: "10.0.1.0/24", Protocol: fabricv1.ProtocolIPv4, Provider: util.OvnProvider},
		Status:     fabricv1.SubnetStatus{V4AvailableIPs: internal.NewBigInt(100)},
	}
	subnetB := &fabricv1.Subnet{
		ObjectMeta: metav1.ObjectMeta{Name: "subnet-b"},
		Spec:       fabricv1.SubnetSpec{CIDRBlock: "10.0.2.0/24", Protocol: fabricv1.ProtocolIPv4, Provider: util.OvnProvider},
		Status:     fabricv1.SubnetStatus{V4AvailableIPs: internal.NewBigInt(100)},
	}
	ippool := &fabricv1.IPPool{
		ObjectMeta: metav1.ObjectMeta{Name: poolName},
		Spec:       fabricv1.IPPoolSpec{Subnet: "subnet-a", IPs: []string{"10.0.1.50"}},
		Status:     fabricv1.IPPoolStatus{V4AvailableIPs: internal.NewBigInt(1)},
	}
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name: "default",
		Annotations: map[string]string{
			util.LogicalSwitchAnnotation: "subnet-a,subnet-b",
			util.IPPoolAnnotation:        poolName,
		},
	}}

	acquire := func(t *testing.T, annotations map[string]string) (string, string, error) {
		t.Helper()
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "test-pod", Namespace: "default", Annotations: annotations}}
		fakeCtrl, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
			Namespaces: []*corev1.Namespace{namespace},
			Subnets:    []*fabricv1.Subnet{subnetA, subnetB},
			IPPools:    []*fabricv1.IPPool{ippool},
			Pods:       []*corev1.Pod{pod},
		})
		require.NoError(t, err)
		ctrl := fakeCtrl.fakeController
		ctrl.ipam = newIPAMForTest([]*fabricv1.Subnet{subnetA, subnetB})
		require.NoError(t, ctrl.ipam.AddOrUpdateIPPool("subnet-a", poolName, ippool.Spec.IPs))

		podNets, err := ctrl.getPodFabricNets(pod)
		require.NoError(t, err)
		require.NotEmpty(t, podNets)
		v4, _, _, subnet, err := ctrl.acquireAddress(pod, podNets[0])
		if err != nil {
			return "", "", err
		}
		return v4, subnet.Name, nil
	}

	for annotation, want := range map[string]string{
		"deleted":             "10.0.1.1",
		"deleted,deleted-2":   "10.0.1.1",
		"deleted," + poolName: "10.0.1.50",
	} {
		t.Run("namespace lists "+annotation, func(t *testing.T) {
			namespace.Annotations[util.IPPoolAnnotation] = annotation
			defer func() { namespace.Annotations[util.IPPoolAnnotation] = poolName }()
			v4, subnet, err := acquire(t, nil)
			require.NoError(t, err)
			assert.Equal(t, want, v4)
			assert.Equal(t, "subnet-a", subnet)
		})
	}

	t.Run("pod without explicit subnet uses the namespace pool", func(t *testing.T) {
		v4, subnet, err := acquire(t, nil)
		require.NoError(t, err)
		assert.Equal(t, "10.0.1.50", v4)
		assert.Equal(t, "subnet-a", subnet)
	})

	t.Run("pod with explicit subnet of the pool uses the namespace pool", func(t *testing.T) {
		v4, subnet, err := acquire(t, map[string]string{util.LogicalSwitchAnnotation: "subnet-a"})
		require.NoError(t, err)
		assert.Equal(t, "10.0.1.50", v4)
		assert.Equal(t, "subnet-a", subnet)
	})

	t.Run("pod with explicit subnet outside the pool ignores the namespace pool", func(t *testing.T) {
		v4, subnet, err := acquire(t, map[string]string{util.LogicalSwitchAnnotation: "subnet-b"})
		require.NoError(t, err)
		assert.Equal(t, "10.0.2.1", v4)
		assert.Equal(t, "subnet-b", subnet)
	})
}

func TestIPPoolHasAvailableIPFamily(t *testing.T) {
	ippool := &fabricv1.IPPool{
		Status: fabricv1.IPPoolStatus{
			V4AvailableIPs: internal.NewBigInt(1),
			V6AvailableIPs: internal.NewBigInt(0),
		},
	}

	assert.True(t, ippoolHasAvailableIPFamily(ippool, fabricv1.ProtocolDual, fabricv1.ProtocolIPv4))
	assert.False(t, ippoolHasAvailableIPFamily(ippool, fabricv1.ProtocolDual, fabricv1.ProtocolIPv6))
	assert.False(t, ippoolHasAvailableIPFamily(ippool, fabricv1.ProtocolDual, ""))
}

func TestGetPodDefaultSubnetUsesNamedIPPoolSubnet(t *testing.T) {
	const (
		namespaceName   = "test-ns"
		namespaceSubnet = "namespace-subnet"
		poolName        = "pool-a"
		poolSubnet      = "pool-subnet"
	)

	ctrl, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Namespaces: []*corev1.Namespace{{
			ObjectMeta: metav1.ObjectMeta{
				Name: namespaceName,
				Annotations: map[string]string{
					util.LogicalSwitchAnnotation: namespaceSubnet,
				},
			},
		}},
		Subnets: []*fabricv1.Subnet{
			{ObjectMeta: metav1.ObjectMeta{Name: namespaceSubnet}},
			{ObjectMeta: metav1.ObjectMeta{Name: poolSubnet}},
		},
		IPPools: []*fabricv1.IPPool{{
			ObjectMeta: metav1.ObjectMeta{Name: poolName},
			Spec:       fabricv1.IPPoolSpec{Subnet: poolSubnet},
		}},
	})
	require.NoError(t, err)

	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name:      "test-pod",
		Namespace: namespaceName,
		Annotations: map[string]string{
			util.IPPoolAnnotation: poolName,
		},
	}}

	subnet, err := ctrl.fakeController.getPodDefaultSubnet(pod)
	require.NoError(t, err)
	require.NotNil(t, subnet)
	assert.Equal(t, poolSubnet, subnet.Name)

	for _, staticPool := range []string{
		"10.0.0.10",
		"10.0.0.10,10.0.0.11",
		"10.0.0.10;10.0.0.11",
	} {
		t.Run("legacy static pool "+staticPool, func(t *testing.T) {
			pod.Annotations[util.IPPoolAnnotation] = staticPool
			subnet, err := ctrl.fakeController.getPodDefaultSubnet(pod)
			require.NoError(t, err)
			require.NotNil(t, subnet)
			assert.Equal(t, namespaceSubnet, subnet.Name)
		})
	}
}

func TestDHCPOptionsForPodIPFamily(t *testing.T) {
	dhcpOptions := &ovs.DHCPOptionsUUIDs{
		DHCPv4OptionsUUID: "v4-uuid",
		DHCPv6OptionsUUID: "v6-uuid",
	}

	filtered, dhcpV4, dhcpV6 := dhcpOptionsForPodIPFamily(dhcpOptions, "10.0.0.10", "lease_time=3600", "server_id=00:00:00:00:00:01")
	require.NotNil(t, filtered)
	assert.Equal(t, "v4-uuid", filtered.DHCPv4OptionsUUID)
	assert.Empty(t, filtered.DHCPv6OptionsUUID)
	assert.Equal(t, "lease_time=3600", dhcpV4)
	assert.Empty(t, dhcpV6)

	filtered, dhcpV4, dhcpV6 = dhcpOptionsForPodIPFamily(dhcpOptions, "2001:db8::10", "lease_time=3600", "server_id=00:00:00:00:00:01")
	require.NotNil(t, filtered)
	assert.Empty(t, filtered.DHCPv4OptionsUUID)
	assert.Equal(t, "v6-uuid", filtered.DHCPv6OptionsUUID)
	assert.Empty(t, dhcpV4)
	assert.Equal(t, "server_id=00:00:00:00:00:01", dhcpV6)

	filtered, dhcpV4, dhcpV6 = dhcpOptionsForPodIPFamily(dhcpOptions, "10.0.0.10,2001:db8::10", "lease_time=3600", "server_id=00:00:00:00:00:01")
	require.NotNil(t, filtered)
	assert.Equal(t, "v4-uuid", filtered.DHCPv4OptionsUUID)
	assert.Equal(t, "v6-uuid", filtered.DHCPv6OptionsUUID)
	assert.Equal(t, "lease_time=3600", dhcpV4)
	assert.Equal(t, "server_id=00:00:00:00:00:01", dhcpV6)

	filtered, dhcpV4, dhcpV6 = dhcpOptionsForPodIPFamily(dhcpOptions, "", "lease_time=3600", "server_id=00:00:00:00:00:01")
	require.NotNil(t, filtered)
	assert.Equal(t, "v4-uuid", filtered.DHCPv4OptionsUUID)
	assert.Equal(t, "v6-uuid", filtered.DHCPv6OptionsUUID)
	assert.Equal(t, "lease_time=3600", dhcpV4)
	assert.Equal(t, "server_id=00:00:00:00:00:01", dhcpV6)
}

func TestAcquireStaticAddressHelperReturnsConflictForGatewayLiteralIPPool(t *testing.T) {
	subnetName := "test-subnet"
	staticIP := "10.0.0.2"
	testSubnet := &fabricv1.Subnet{
		ObjectMeta: metav1.ObjectMeta{Name: subnetName},
		Spec: fabricv1.SubnetSpec{
			CIDRBlock:  "10.0.0.0/30",
			Gateway:    staticIP,
			Protocol:   fabricv1.ProtocolIPv4,
			Provider:   util.OvnProvider,
			ExcludeIps: []string{staticIP},
		},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-pod",
			Namespace: "default",
			Annotations: map[string]string{
				util.IPPoolAnnotation: staticIP,
			},
		},
	}
	podNet := &fabricNet{
		Subnet:       testSubnet,
		ProviderName: util.OvnProvider,
	}

	fakeCtrl, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Subnets: []*fabricv1.Subnet{testSubnet},
		Pods:    []*corev1.Pod{pod},
	})
	require.NoError(t, err)
	ctrl := fakeCtrl.fakeController
	ctrl.ipam = newIPAMForTest([]*fabricv1.Subnet{testSubnet})
	ctrl.ipam.Subnets[subnetName].V4Gw = staticIP

	_, _, _, _, err = ctrl.acquireStaticAddressHelper(
		pod,
		podNet,
		"default.test-pod",
		nil,
		staticIP,
		[]*fabricNet{podNet},
		false,
		"default/test-pod",
		"",
	)
	require.ErrorIs(t, err, ipam.ErrConflict)
}

func newIPAMForTest(subnets []*fabricv1.Subnet) *ipam.IPAM {
	ipamInstance := ipam.NewIPAM()
	for _, subnet := range subnets {
		excludeIPs := subnet.Spec.ExcludeIps
		if len(excludeIPs) == 0 {
			excludeIPs = []string{}
		}
		s, err := ipam.NewSubnet(subnet.Name, subnet.Spec.CIDRBlock, excludeIPs)
		if err != nil {
			panic(err)
		}
		ipamInstance.Subnets[subnet.Name] = s
	}
	return ipamInstance
}

func TestGetNamedPortByNsReturnsCopy(t *testing.T) {
	np := NewNamedPort()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "test-ns",
			Name:      "test-pod",
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{
					Ports: []corev1.ContainerPort{
						{Name: "http", ContainerPort: 80},
					},
				},
			},
		},
	}

	np.AddNamedPortByPod(pod)

	result := np.GetNamedPortByNs("test-ns", nil)
	require.NotNil(t, result)
	assert.Contains(t, result, "http")

	delete(result, "http")

	result2 := np.GetNamedPortByNs("test-ns", nil)
	require.NotNil(t, result2)
	assert.Contains(t, result2, "http", "internal map should not be affected by mutation of returned copy")
}

func TestNamedPortFollowsTheLivePods(t *testing.T) {
	finished := namedPortPod("old", "web", 80)
	finished.Status.Phase = corev1.PodSucceeded
	finished.Spec.RestartPolicy = corev1.RestartPolicyNever
	evicted := namedPortPod("old", "web", 80)
	evicted.Status = corev1.PodStatus{Phase: corev1.PodFailed, Reason: "Evicted"}
	for name, last := range map[string]*corev1.Pod{
		"finished":                    finished,
		"evicted":                     evicted,
		"recreated with another port": namedPortPod("old", "web", 8080),
	} {
		t.Run(name, func(t *testing.T) {
			np := NewNamedPort()
			np.AddNamedPortByPod(namedPortPod("old", "web", 80))
			np.AddNamedPortByPod(namedPortPod("new", "web", 8080))
			require.NotContains(t, np.GetNamedPortByNs("default", nil), "http")

			np.AddNamedPortByPod(last)

			ports := np.GetNamedPortByNs("default", nil)
			require.Contains(t, ports, "http")
			require.Equal(t, int32(8080), ports["http"].PortID)
		})
	}
}

func TestDeleteNamedPortByPodWithRestartableInitContainers(t *testing.T) {
	restartAlways := corev1.ContainerRestartPolicyAlways
	np := NewNamedPort()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "test-ns",
			Name:      "test-pod",
		},
		Spec: corev1.PodSpec{
			InitContainers: []corev1.Container{
				{
					Name:          "sidecar",
					RestartPolicy: &restartAlways,
					Ports: []corev1.ContainerPort{
						{Name: "metrics", ContainerPort: 9090},
					},
				},
			},
			Containers: []corev1.Container{
				{
					Ports: []corev1.ContainerPort{
						{Name: "http", ContainerPort: 80},
					},
				},
			},
		},
	}

	np.AddNamedPortByPod(pod)
	result := np.GetNamedPortByNs("test-ns", nil)
	require.NotNil(t, result)
	assert.Contains(t, result, "http")
	assert.Contains(t, result, "metrics")

	np.DeleteNamedPortByPod(pod)
	result = np.GetNamedPortByNs("test-ns", nil)
	assert.Empty(t, result, "both regular and sidecar init container named ports should be deleted")
}

func TestHasAliveSiblingVMPod(t *testing.T) {
	vmiOwner := func(vmName string) []metav1.OwnerReference {
		return []metav1.OwnerReference{
			{
				APIVersion: kubevirtv1.SchemeGroupVersion.String(),
				Kind:       util.KindVirtualMachineInstance,
				Name:       vmName,
			},
		}
	}
	vmPod := func(name, vmName string, phase corev1.PodPhase, deleted bool) *corev1.Pod {
		p := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Namespace:       "ns",
				Name:            name,
				OwnerReferences: vmiOwner(vmName),
			},
			Status: corev1.PodStatus{Phase: phase},
		}
		if deleted {
			now := metav1.Now()
			p.DeletionTimestamp = &now
			grace := int64(0)
			p.DeletionGracePeriodSeconds = &grace
		}
		return p
	}

	tests := []struct {
		name           string
		pods           []*corev1.Pod
		vmName         string
		excludePodName string
		want           bool
	}{
		{
			name:           "no siblings",
			pods:           []*corev1.Pod{vmPod("virt-launcher-vm-aaa", "vm", corev1.PodRunning, false)},
			vmName:         "vm",
			excludePodName: "virt-launcher-vm-aaa",
			want:           false,
		},
		{
			name: "alive sibling exists",
			pods: []*corev1.Pod{
				vmPod("virt-launcher-vm-aaa", "vm", corev1.PodSucceeded, true),
				vmPod("virt-launcher-vm-bbb", "vm", corev1.PodRunning, false),
			},
			vmName:         "vm",
			excludePodName: "virt-launcher-vm-aaa",
			want:           true,
		},
		{
			name: "only completed siblings",
			pods: []*corev1.Pod{
				vmPod("virt-launcher-vm-aaa", "vm", corev1.PodSucceeded, true),
				vmPod("virt-launcher-vm-bbb", "vm", corev1.PodSucceeded, false),
			},
			vmName:         "vm",
			excludePodName: "virt-launcher-vm-aaa",
			want:           false,
		},
		{
			name: "sibling belongs to different vm",
			pods: []*corev1.Pod{
				vmPod("virt-launcher-other-xxx", "other", corev1.PodRunning, false),
			},
			vmName:         "vm",
			excludePodName: "virt-launcher-vm-aaa",
			want:           false,
		},
		{
			name: "non-vm pod ignored",
			pods: []*corev1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "plain-pod"},
					Status:     corev1.PodStatus{Phase: corev1.PodRunning},
				},
			},
			vmName:         "vm",
			excludePodName: "virt-launcher-vm-aaa",
			want:           false,
		},
		{
			name: "excluded pod ignored even when alive",
			pods: []*corev1.Pod{
				vmPod("virt-launcher-vm-aaa", "vm", corev1.PodRunning, false),
			},
			vmName:         "vm",
			excludePodName: "virt-launcher-vm-aaa",
			want:           false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := hasAliveSiblingVMPod(tt.pods, tt.vmName, tt.excludePodName)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestGetPodAttachmentNetDefaultSubnetGone(t *testing.T) {
	now := metav1.Now()
	grace := int64(0)
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:                       "test-pod",
			Namespace:                  metav1.NamespaceDefault,
			DeletionTimestamp:          &now,
			DeletionGracePeriodSeconds: &grace,
			Annotations: map[string]string{
				nadv1.NetworkAttachmentAnnot: `[{"name": "net1"}]`,

				util.LogicalSwitchAnnotation: "deleted-subnet",
			},
		},
	}

	fakeController, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		NetworkAttachments: []*nadv1.NetworkAttachmentDefinition{
			{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "net1",
					Namespace: metav1.NamespaceDefault,
				},
				Spec: nadv1.NetworkAttachmentDefinitionSpec{
					Config: `{"cniVersion": "0.3.1", "name": "net1", "type": "fabric"}`,
				},
			},
		},
	})
	require.NoError(t, err)
	controller := fakeController.fakeController

	nets, err := controller.getPodAttachmentNet(pod)
	require.NoError(t, err)
	assert.Empty(t, nets)
}

func TestGetPodAttachmentNetIPAMOnlyNADGone(t *testing.T) {
	now := metav1.Now()
	grace := int64(0)
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:                       "test-pod",
			Namespace:                  metav1.NamespaceDefault,
			DeletionTimestamp:          &now,
			DeletionGracePeriodSeconds: &grace,
			Annotations: map[string]string{
				nadv1.NetworkAttachmentAnnot: `[{"name": "net1"}]`,
			},
		},
	}

	fakeController, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Subnets: []*fabricv1.Subnet{
			{
				ObjectMeta: metav1.ObjectMeta{Name: "ipam-net1"},
				Spec: fabricv1.SubnetSpec{
					CIDRBlock: "10.1.0.0/16",

					Provider: "net1.default",
				},
			},
		},
	})
	require.NoError(t, err)
	controller := fakeController.fakeController

	nets, err := controller.getPodAttachmentNet(pod)
	require.NoError(t, err)
	require.Len(t, nets, 1)
	assert.Equal(t, "net1.default", nets[0].ProviderName)
	assert.Equal(t, "ipam-net1", nets[0].Subnet.Name)
}

func TestHandleAddOrUpdatePodRecordsIPAMSubnetMissingEvent(t *testing.T) {
	controller := newIPAMSubnetMissingController(t, ipamNADConfig(util.CniTypeName))

	err := controller.handleAddOrUpdatePod("default/test-pod")
	require.Error(t, err)

	assertPodEvent(t, controller, "Warning PodNetworkUpdateFailed", "stage=getPodFabricNets", "provider net1.default is not bound to any subnet")
}

func TestHandleAddOrUpdatePodSyncFailureRecordsOriginalPod(t *testing.T) {
	pod, subnet := podEventFixture()
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Pods: []*corev1.Pod{pod}, Subnets: []*fabricv1.Subnet{subnet}})
	require.NoError(t, err)
	injectedErr := errors.New("list ports failed")
	fc.mockOvnClient.EXPECT().ListNormalLogicalSwitchPorts(true, gomock.Any()).Return(nil, injectedErr)
	events := useRealPodEventRecorder(t, fc.fakeController)

	err = fc.fakeController.handleAddOrUpdatePod("default/test-pod")

	require.ErrorIs(t, err, injectedErr)
	assertRecordedPodEvent(t, events, pod, "PodNetworkUpdateFailed", "stage=syncFabricNet")
}

func TestEnqueueUpdatePodRecordsIPAMSubnetMissingEvent(t *testing.T) {
	controller := newIPAMSubnetMissingController(t, ipamNADConfig(util.CniTypeName))
	oldPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "test-pod",
			Namespace:       metav1.NamespaceDefault,
			ResourceVersion: "1",
			Annotations:     map[string]string{},
		},
	}
	newPod, err := controller.podsLister.Pods(metav1.NamespaceDefault).Get("test-pod")
	require.NoError(t, err)
	newPod = newPod.DeepCopy()
	newPod.ResourceVersion = "2"

	controller.enqueueUpdatePod(oldPod, newPod)

	assertPodEvent(t, controller, "Warning PodNetworkUpdateFailed", "stage=getPodFabricNets", "provider net1.default is not bound to any subnet")
}

func TestHandleUpdatePodSecurityRecordsIPAMSubnetMissingEvent(t *testing.T) {
	controller := newIPAMSubnetMissingController(t, ipamNADConfig(util.CniTypeName))

	err := controller.handleUpdatePodSecurity("default/test-pod")
	require.Error(t, err)

	assertPodEvent(t, controller, "Warning PodSecurityUpdateFailed", "stage=getPodFabricNets", "provider net1.default is not bound to any subnet")
}

func TestPodNetworkEventDetailsIncludesMultipleNetworks(t *testing.T) {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name:      "test-pod",
		Namespace: metav1.NamespaceDefault,
		Annotations: map[string]string{
			util.IPAddressAnnotation:  "10.0.0.2",
			util.MacAddressAnnotation: "00:00:00:00:00:01",
			fmt.Sprintf(util.IPAddressAnnotationTemplate, "net1.default.fabric"):  "10.1.0.2",
			fmt.Sprintf(util.MacAddressAnnotationTemplate, "net1.default.fabric"): "00:00:00:00:00:02",
		},
	}}
	controller := newFakeController(t).fakeController
	nets := []*fabricNet{
		{ProviderName: util.OvnProvider, Subnet: &fabricv1.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "subnet-a"}}},
		{ProviderName: "net1.default.fabric", Subnet: &fabricv1.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "subnet-b"}}},
	}

	details := controller.podNetworkEventDetails(pod, nets)

	for _, part := range []string{
		"provider=fabric", "subnet=subnet-a", "ip=10.0.0.2", "mac=00:00:00:00:00:01", "logicalSwitchPort=test-pod.default",
		"provider=net1.default.fabric", "subnet=subnet-b", "ip=10.1.0.2", "mac=00:00:00:00:00:02", "logicalSwitchPort=test-pod.default.net1.default.fabric",
		"; ",
	} {
		assert.Contains(t, details, part)
	}
}

func TestSyncFabricNetReportsAnnotationChange(t *testing.T) {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "test-pod", Namespace: metav1.NamespaceDefault, Annotations: map[string]string{}}}
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Pods: []*corev1.Pod{pod}})
	require.NoError(t, err)
	fc.mockOvnClient.EXPECT().ListNormalLogicalSwitchPorts(true, gomock.Any()).Return(nil, nil)

	updatedPod, details, err := fc.fakeController.syncFabricNet(pod, []*fabricNet{{
		ProviderName: util.OvnProvider,
		IPRequest:    "10.0.0.2",
		Subnet:       &fabricv1.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "subnet-a"}},
	}})

	require.NoError(t, err)
	assert.NotEmpty(t, details)
	assert.Equal(t, "10.0.0.2", updatedPod.Annotations[util.IPAddressAnnotation])
}

func TestSyncFabricNetReportsNoChange(t *testing.T) {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name:        "test-pod",
		Namespace:   metav1.NamespaceDefault,
		Annotations: map[string]string{util.IPAddressAnnotation: "10.0.0.2"},
	}}
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Pods: []*corev1.Pod{pod}})
	require.NoError(t, err)
	fc.mockOvnClient.EXPECT().ListNormalLogicalSwitchPorts(true, gomock.Any()).Return(nil, nil)

	_, details, err := fc.fakeController.syncFabricNet(pod, []*fabricNet{{
		ProviderName: util.OvnProvider,
		IPRequest:    "10.0.0.2",
	}})

	require.NoError(t, err)
	assert.Empty(t, details)
	assertNoPodEvent(t, fc.fakeController)
}

func TestSyncFabricNetParsesStalePortProviders(t *testing.T) {
	const (
		provider = "net1.default.fabric"
		keepKey  = "example.com/keep"
	)

	t.Run("default OVN port", func(t *testing.T) {
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
			Name: "test-pod", Namespace: metav1.NamespaceDefault,
			Annotations: map[string]string{util.AllocatedAnnotation: "true", keepKey: "true"},
		}}
		fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Pods: []*corev1.Pod{pod}})
		require.NoError(t, err)
		portName := ovs.PodNameToPortName(pod.Name, pod.Namespace, util.OvnProvider)
		fc.mockOvnClient.EXPECT().ListNormalLogicalSwitchPorts(true, gomock.Any()).Return([]ovnnb.LogicalSwitchPort{{Name: portName}}, nil)
		fc.mockOvnClient.EXPECT().DeleteLogicalSwitchPort(portName).Return(nil)

		updatedPod, details, err := fc.fakeController.syncFabricNet(pod, nil)

		require.NoError(t, err)
		assert.Equal(t, "true", updatedPod.Annotations[util.AllocatedAnnotation])
		assert.Equal(t, "true", updatedPod.Annotations[keepKey])
		assert.Contains(t, details, "provider="+util.OvnProvider)
		assert.Contains(t, details, "logicalSwitchPort="+portName)
	})

	t.Run("attachment provider containing dots", func(t *testing.T) {
		providerKey := fmt.Sprintf(util.AllocatedAnnotationTemplate, provider)
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
			Name: "test-pod", Namespace: metav1.NamespaceDefault,
			Annotations: map[string]string{providerKey: "true", keepKey: "true"},
		}}
		fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Pods: []*corev1.Pod{pod}})
		require.NoError(t, err)
		portName := ovs.PodNameToPortName(pod.Name, pod.Namespace, provider)
		fc.mockOvnClient.EXPECT().ListNormalLogicalSwitchPorts(true, gomock.Any()).Return([]ovnnb.LogicalSwitchPort{{Name: portName}}, nil)
		fc.mockOvnClient.EXPECT().DeleteLogicalSwitchPort(portName).Return(nil)

		updatedPod, details, err := fc.fakeController.syncFabricNet(pod, nil)

		require.NoError(t, err)
		assert.NotContains(t, updatedPod.Annotations, providerKey)
		assert.Equal(t, "true", updatedPod.Annotations[keepKey])
		assert.Contains(t, details, "provider="+provider)
		assert.Contains(t, details, "logicalSwitchPort="+portName)
	})

	t.Run("VM name containing dots", func(t *testing.T) {
		providerKey := fmt.Sprintf(util.AllocatedAnnotationTemplate, provider)
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
			Name: "virt-launcher-test", Namespace: metav1.NamespaceDefault,
			Annotations: map[string]string{providerKey: "true", keepKey: "true"},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: kubevirtv1.SchemeGroupVersion.String(), Kind: util.KindVirtualMachineInstance, Name: "test.vm",
			}},
		}}
		fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Pods: []*corev1.Pod{pod}})
		require.NoError(t, err)
		fc.fakeController.config.EnableKeepVMIP = true
		portName := ovs.PodNameToPortName("test.vm", pod.Namespace, provider)
		fc.mockOvnClient.EXPECT().ListNormalLogicalSwitchPorts(true, gomock.Any()).Return([]ovnnb.LogicalSwitchPort{{Name: portName}}, nil)
		fc.mockOvnClient.EXPECT().DeleteLogicalSwitchPort(portName).Return(nil)

		updatedPod, details, err := fc.fakeController.syncFabricNet(pod, nil)

		require.NoError(t, err)
		assert.NotContains(t, updatedPod.Annotations, providerKey)
		assert.Equal(t, "true", updatedPod.Annotations[keepKey])
		assert.Contains(t, details, "provider="+provider)
		assert.Contains(t, details, "logicalSwitchPort="+portName)
	})

	t.Run("unmatched pod prefix", func(t *testing.T) {
		providerKey := fmt.Sprintf(util.AllocatedAnnotationTemplate, provider)
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
			Name: "test-pod", Namespace: metav1.NamespaceDefault,
			Annotations: map[string]string{providerKey: "true", keepKey: "true"},
		}}
		_, subnet := podEventFixture()
		portName := "legacy-port-name"
		ipCR := &fabricv1.IP{ObjectMeta: metav1.ObjectMeta{Name: portName}, Spec: fabricv1.IPSpec{Subnet: subnet.Name}}
		fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
			Pods: []*corev1.Pod{pod}, Subnets: []*fabricv1.Subnet{subnet}, IPs: []*fabricv1.IP{ipCR},
		})
		require.NoError(t, err)
		fc.fakeController.config.EnableNonPrimaryCNI = true
		require.NoError(t, fc.fakeController.ipam.AddOrUpdateSubnet(subnet.Name, subnet.Spec.CIDRBlock, subnet.Spec.Gateway, nil))
		_, _, _, err = fc.fakeController.ipam.GetStaticAddress("default/test-pod", portName, "10.0.0.2", nil, subnet.Name, false)
		require.NoError(t, err)
		fc.mockOvnClient.EXPECT().ListNormalLogicalSwitchPorts(true, gomock.Any()).Return([]ovnnb.LogicalSwitchPort{{
			Name: portName,
			ExternalIDs: map[string]string{
				"pod": "default/test-pod",
				"ls":  subnet.Name,
			},
		}}, nil)
		fc.mockOvnClient.EXPECT().DeleteLogicalSwitchPort(portName).Return(nil)

		err = fc.fakeController.handleAddOrUpdatePod("default/test-pod")

		require.NoError(t, err)
		updatedPod, err := fc.fakeController.config.KubeClient.CoreV1().Pods(pod.Namespace).Get(context.Background(), pod.Name, metav1.GetOptions{})
		require.NoError(t, err)
		assert.Equal(t, "true", updatedPod.Annotations[providerKey])
		assert.Equal(t, "true", updatedPod.Annotations[keepKey])
		_, err = fc.fakeController.config.FabricClient.FabricV1().IPs().Get(context.Background(), portName, metav1.GetOptions{})
		assert.True(t, k8serrors.IsNotFound(err))
		assert.Empty(t, fc.fakeController.ipam.GetPodAddress("default/test-pod"))
		event := assertPodEvent(t, fc.fakeController, "Normal PodNetworkUpdated", "provider=unknown", "subnet="+subnet.Name, "logicalSwitchPort="+portName)
		assert.NotContains(t, event, "provider="+provider)
		assert.NotContains(t, event, "provider= ")
		assertNoPodEvent(t, fc.fakeController)
	})
}

func TestHandleUpdatePodSecurityRecordsSuccess(t *testing.T) {
	pod, subnet := podEventFixture()
	pod.Annotations[util.AllocatedAnnotation] = "true"
	pod.Annotations[util.IPAddressAnnotation] = "10.0.0.2"
	pod.Annotations[util.MacAddressAnnotation] = "00:00:00:00:00:01"
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Pods: []*corev1.Pod{pod}, Subnets: []*fabricv1.Subnet{subnet}})
	require.NoError(t, err)
	portName := ovs.PodNameToPortName(pod.Name, pod.Namespace, util.OvnProvider)
	fc.mockOvnClient.EXPECT().SetLogicalSwitchPortSecurity(false, portName, "00:00:00:00:00:01", "10.0.0.2", "").Return(nil)
	fc.mockOvnClient.EXPECT().GetLogicalSwitchPort(portName, false).Return(&ovnnb.LogicalSwitchPort{Name: portName, ExternalIDs: map[string]string{}}, nil)
	fc.mockOvnClient.EXPECT().SetLogicalSwitchPortExternalIDs(portName, map[string]string{"security_groups": ""}).Return(nil)

	err = fc.fakeController.handleUpdatePodSecurity("default/test-pod")

	require.NoError(t, err)
	assertPodEvent(t, fc.fakeController, "Normal PodSecurityUpdated", "provider=fabric", "subnet=subnet-a", "ip=10.0.0.2", "mac=00:00:00:00:00:01", "logicalSwitchPort=test-pod.default")
}

func TestHandleUpdatePodSecurityRecordsFailure(t *testing.T) {
	pod, subnet := podEventFixture()
	pod.Annotations[util.AllocatedAnnotation] = "true"
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Pods: []*corev1.Pod{pod}, Subnets: []*fabricv1.Subnet{subnet}})
	require.NoError(t, err)
	portName := ovs.PodNameToPortName(pod.Name, pod.Namespace, util.OvnProvider)
	fc.mockOvnClient.EXPECT().SetLogicalSwitchPortSecurity(false, portName, "", "", "").Return(errors.New("set security failed"))

	err = fc.fakeController.handleUpdatePodSecurity("default/test-pod")

	require.EqualError(t, err, "set security failed")
	assertPodEvent(t, fc.fakeController, "Warning PodSecurityUpdateFailed", "stage=setLogicalSwitchPortSecurity", "set security failed")
}

func TestHandleUpdatePodSecuritySkipsNonOVNNetworkWithoutSuccess(t *testing.T) {
	controller := newIPAMNetworkController(t)

	err := controller.handleUpdatePodSecurity("default/test-pod")

	require.NoError(t, err)
	assertNoPodEvent(t, controller)
}

func TestHandleUpdatePodSecurityReportsOnlyProcessedOVNNetworks(t *testing.T) {
	const ipamProvider = "net1.default"
	pod, ovnSubnet := podEventFixture()
	pod.Annotations[util.AllocatedAnnotation] = "true"
	pod.Annotations[util.IPAddressAnnotation] = "10.0.0.2"
	pod.Annotations[util.MacAddressAnnotation] = "00:00:00:00:00:01"
	pod.Annotations[nadv1.NetworkAttachmentAnnot] = `[{"name":"net1"}]`
	pod.Annotations[fmt.Sprintf(util.AllocatedAnnotationTemplate, ipamProvider)] = "true"
	pod.Annotations[fmt.Sprintf(util.IPAddressAnnotationTemplate, ipamProvider)] = "10.1.0.2"
	ipamSubnet := &fabricv1.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "ipam-subnet"}, Spec: fabricv1.SubnetSpec{
		CIDRBlock: "10.1.0.0/24", Protocol: fabricv1.ProtocolIPv4, Provider: ipamProvider,
	}}
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Pods:    []*corev1.Pod{pod},
		Subnets: []*fabricv1.Subnet{ovnSubnet, ipamSubnet},
		NetworkAttachments: []*nadv1.NetworkAttachmentDefinition{{
			ObjectMeta: metav1.ObjectMeta{Name: "net1", Namespace: metav1.NamespaceDefault},
			Spec:       nadv1.NetworkAttachmentDefinitionSpec{Config: ipamNADConfig(util.CniTypeName)},
		}},
	})
	require.NoError(t, err)
	portName := ovs.PodNameToPortName(pod.Name, pod.Namespace, util.OvnProvider)
	fc.mockOvnClient.EXPECT().SetLogicalSwitchPortSecurity(false, portName, "00:00:00:00:00:01", "10.0.0.2", "").Return(nil)
	fc.mockOvnClient.EXPECT().GetLogicalSwitchPort(portName, false).Return(&ovnnb.LogicalSwitchPort{Name: portName, ExternalIDs: map[string]string{}}, nil)
	fc.mockOvnClient.EXPECT().SetLogicalSwitchPortExternalIDs(portName, map[string]string{"security_groups": ""}).Return(nil)

	err = fc.fakeController.handleUpdatePodSecurity("default/test-pod")

	require.NoError(t, err)
	event := assertPodEvent(t, fc.fakeController, "Normal PodSecurityUpdated", "provider=fabric", "logicalSwitchPort=test-pod.default")
	assert.NotContains(t, event, "provider="+ipamProvider)
	assert.NotContains(t, event, "logicalSwitchPort=test-pod.default.net1.default")
}

func TestHandleDeletePodRecordsReleasedPort(t *testing.T) {
	pod, subnet := podEventFixture()
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Pods: []*corev1.Pod{pod}, Subnets: []*fabricv1.Subnet{subnet}})
	require.NoError(t, err)
	portName := ovs.PodNameToPortName(pod.Name, pod.Namespace, util.OvnProvider)
	fc.mockOvnClient.EXPECT().ListNormalLogicalSwitchPorts(true, map[string]string{"pod": "default/test-pod"}).Return([]ovnnb.LogicalSwitchPort{{Name: portName}}, nil)
	fc.mockOvnClient.EXPECT().DeleteLogicalSwitchPort(portName).Return(nil)
	storeDeletingPod(fc.fakeController, pod)

	err = fc.fakeController.handleDeletePod("default/test-pod")

	require.NoError(t, err)
	assertPodEvent(t, fc.fakeController, "Normal PodNetworkReleased", "provider=fabric", "subnet=subnet-a", "logicalSwitchPort=test-pod.default")
}

func TestHandleDeletePodRecordsFailure(t *testing.T) {
	pod, subnet := podEventFixture()
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Pods: []*corev1.Pod{pod}, Subnets: []*fabricv1.Subnet{subnet}})
	require.NoError(t, err)
	portName := ovs.PodNameToPortName(pod.Name, pod.Namespace, util.OvnProvider)
	fc.mockOvnClient.EXPECT().ListNormalLogicalSwitchPorts(true, map[string]string{"pod": "default/test-pod"}).Return([]ovnnb.LogicalSwitchPort{{Name: portName}}, nil)
	fc.mockOvnClient.EXPECT().DeleteLogicalSwitchPort(portName).Return(errors.New("delete lsp failed"))
	storeDeletingPod(fc.fakeController, pod)

	err = fc.fakeController.handleDeletePod("default/test-pod")

	require.EqualError(t, err, "delete lsp failed")
	assertPodEvent(t, fc.fakeController, "Warning PodNetworkReleaseFailed", "stage=deleteLogicalSwitchPort", "delete lsp failed")
}

func TestHandleDeletePodRetriesOrphanedVMPortIPLookupFailure(t *testing.T) {
	pod, subnet := podEventFixture()
	now := metav1.Now()
	pod.DeletionTimestamp = &now
	pod.OwnerReferences = []metav1.OwnerReference{{
		APIVersion: kubevirtv1.SchemeGroupVersion.String(),
		Kind:       util.KindVirtualMachineInstance,
		Name:       "test-vm",
	}}
	portName := ovs.PodNameToPortName("test-vm", pod.Namespace, "old.default.fabric")
	ipCR := &fabricv1.IP{ObjectMeta: metav1.ObjectMeta{Name: portName}, Spec: fabricv1.IPSpec{
		PodName: "test-vm", Namespace: pod.Namespace, Subnet: subnet.Name,
	}}
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Pods: []*corev1.Pod{pod}, Subnets: []*fabricv1.Subnet{subnet}, IPs: []*fabricv1.IP{ipCR},
	})
	require.NoError(t, err)
	fc.fakeController.config.EnableKeepVMIP = true
	ipLister := &errorOnceIPLister{ip: ipCR, err: errors.New("get ip failed")}
	fc.fakeController.ipsLister = ipLister
	require.NoError(t, fc.fakeController.ipam.AddOrUpdateSubnet(subnet.Name, subnet.Spec.CIDRBlock, subnet.Spec.Gateway, nil))
	_, _, _, err = fc.fakeController.ipam.GetStaticAddress("default/test-vm", portName, "10.0.0.2", nil, subnet.Name, false)
	require.NoError(t, err)

	mockCtrl := gomock.NewController(t)
	mockVMIs := kubecli.NewMockVirtualMachineInstanceInterface(mockCtrl)
	mockVMs := kubecli.NewMockVirtualMachineInterface(mockCtrl)
	mockKubevirt := kubecli.NewMockKubevirtClient(mockCtrl)
	mockKubevirt.EXPECT().VirtualMachineInstance(metav1.NamespaceDefault).Return(mockVMIs).Times(2)
	mockVMIs.EXPECT().Get(gomock.Any(), "test-vm", gomock.Any()).Return(&kubevirtv1.VirtualMachineInstance{}, nil).Times(2)
	mockKubevirt.EXPECT().VirtualMachine(metav1.NamespaceDefault).Return(mockVMs).Times(4)
	vm := &kubevirtv1.VirtualMachine{Spec: kubevirtv1.VirtualMachineSpec{Template: &kubevirtv1.VirtualMachineInstanceTemplateSpec{
		ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{util.LogicalSwitchAnnotation: subnet.Name}},
		Spec: kubevirtv1.VirtualMachineInstanceSpec{Networks: []kubevirtv1.Network{{
			Name: "net1",
			NetworkSource: kubevirtv1.NetworkSource{Multus: &kubevirtv1.MultusNetwork{
				NetworkName: "default/net1",
			}},
		}}},
	}}}
	mockVMs.EXPECT().Get(gomock.Any(), "test-vm", gomock.Any()).Return(vm, nil).Times(4)
	fc.fakeController.config.KubevirtClient = mockKubevirt

	fc.mockOvnClient.EXPECT().ListNormalLogicalSwitchPorts(true, map[string]string{"pod": "default/test-vm"}).Return([]ovnnb.LogicalSwitchPort{{Name: portName}}, nil).Times(2)
	fc.mockOvnClient.EXPECT().CleanLogicalSwitchPortMigrateOptions(portName).Return(nil).Times(2)
	deleteCalls := 0
	fc.mockOvnClient.EXPECT().DeleteLogicalSwitchPort(portName).DoAndReturn(func(string) error {
		deleteCalls++
		return nil
	}).AnyTimes()
	storeDeletingPod(fc.fakeController, pod)

	err = fc.fakeController.handleDeletePod("default/test-pod")

	require.EqualError(t, err, "get ip failed")
	assertPodEvent(t, fc.fakeController, "Warning PodNetworkReleaseFailed", "stage=getIPCR", "get ip failed")
	assertNoPodEvent(t, fc.fakeController)
	assert.Zero(t, deleteCalls)
	_, err = fc.fakeController.config.FabricClient.FabricV1().IPs().Get(context.Background(), portName, metav1.GetOptions{})
	require.NoError(t, err)
	assert.NotEmpty(t, fc.fakeController.ipam.GetPodAddress("default/test-vm"))

	err = fc.fakeController.handleDeletePod("default/test-pod")

	require.NoError(t, err)
	assert.Equal(t, 1, deleteCalls)
	_, err = fc.fakeController.config.FabricClient.FabricV1().IPs().Get(context.Background(), portName, metav1.GetOptions{})
	assert.True(t, k8serrors.IsNotFound(err))
	assert.Empty(t, fc.fakeController.ipam.GetPodAddress("default/test-vm"))
	event := assertPodEvent(t, fc.fakeController, "Normal PodNetworkReleased", "logicalSwitchPort="+portName, "ipCR="+portName, "ipam="+portName)
	assert.NotContains(t, event, "provider=fabric")
	assertNoPodEvent(t, fc.fakeController)
}

// deleteOldVMPodController returns a controller that handles the delete of
// the completed virt-launcher pod "test-pod" of the VM "test-vm" while the
// pod "virt-launcher-test-vm-new" of the same VM runs on aliveNode, and the
// port of the VM has the given requested-chassis.
func deleteOldVMPodController(t *testing.T, aliveNode, requestedChassis string) *fakeController {
	t.Helper()
	vmiOwner := []metav1.OwnerReference{{
		APIVersion: kubevirtv1.SchemeGroupVersion.String(),
		Kind:       util.KindVirtualMachineInstance,
		Name:       "test-vm",
	}}
	old, subnet := podEventFixture()
	now := metav1.Now()
	old.DeletionTimestamp = &now
	old.OwnerReferences = vmiOwner
	old.Spec.NodeName = "node-old"
	old.Status.Phase = corev1.PodSucceeded
	alive := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "virt-launcher-test-vm-new", Namespace: metav1.NamespaceDefault, OwnerReferences: vmiOwner},
		Spec:       corev1.PodSpec{NodeName: aliveNode},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning},
	}
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Pods: []*corev1.Pod{old, alive}, Subnets: []*fabricv1.Subnet{subnet}})
	require.NoError(t, err)
	fc.fakeController.config.EnableKeepVMIP = true

	mockCtrl := gomock.NewController(t)
	mockVMIs := kubecli.NewMockVirtualMachineInstanceInterface(mockCtrl)
	mockVMs := kubecli.NewMockVirtualMachineInterface(mockCtrl)
	mockKubevirt := kubecli.NewMockKubevirtClient(mockCtrl)
	mockKubevirt.EXPECT().VirtualMachineInstance(metav1.NamespaceDefault).Return(mockVMIs).AnyTimes()
	mockVMIs.EXPECT().Get(gomock.Any(), "test-vm", gomock.Any()).Return(&kubevirtv1.VirtualMachineInstance{}, nil).AnyTimes()
	mockKubevirt.EXPECT().VirtualMachine(metav1.NamespaceDefault).Return(mockVMs).AnyTimes()
	vm := &kubevirtv1.VirtualMachine{Spec: kubevirtv1.VirtualMachineSpec{Template: &kubevirtv1.VirtualMachineInstanceTemplateSpec{
		ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{util.LogicalSwitchAnnotation: subnet.Name}},
	}}}
	mockVMs.EXPECT().Get(gomock.Any(), "test-vm", gomock.Any()).Return(vm, nil).AnyTimes()
	fc.fakeController.config.KubevirtClient = mockKubevirt

	portName := ovs.PodNameToPortName("test-vm", old.Namespace, util.OvnProvider)
	fc.mockOvnClient.EXPECT().ListNormalLogicalSwitchPorts(true, map[string]string{"pod": "default/test-vm"}).
		Return([]ovnnb.LogicalSwitchPort{{Name: portName, Options: map[string]string{"requested-chassis": requestedChassis}}}, nil).AnyTimes()
	fc.mockOvnClient.EXPECT().DeleteLogicalSwitchPort(gomock.Any()).Times(0)
	storeDeletingPod(fc.fakeController, old)
	return fc
}

// TestHandleDeletePodKeepsMigrateOptionsOfAnAliveSibling is the regression
// test of the 17 s EIP loss after a live migration (S1-25): KubeVirt deleted
// the completed source pod of an earlier migration while the next one ended,
// and the delete cleared requested-chassis that the migration had just set
// to the target, so the source chassis, whose interface was still plugged,
// took the port back every 2 s until its pod went away.
func TestHandleDeletePodKeepsMigrateOptionsOfAnAliveSibling(t *testing.T) {
	fc := deleteOldVMPodController(t, "node-dst", "node-dst")
	fc.mockOvnClient.EXPECT().CleanLogicalSwitchPortMigrateOptions(gomock.Any()).Times(0)

	require.NoError(t, fc.fakeController.handleDeletePod("default/test-pod"))
}

// A VM restarted on another node after its node was lost must get its port:
// the delete of the old pod clears a requested-chassis that names only the
// old node, although the new pod is alive.
func TestHandleDeletePodCleansMigrateOptionsOfALostNode(t *testing.T) {
	fc := deleteOldVMPodController(t, "node-new", "node-old")
	fc.mockOvnClient.EXPECT().CleanLogicalSwitchPortMigrateOptions(gomock.Any()).Return(nil).Times(1)

	require.NoError(t, fc.fakeController.handleDeletePod("default/test-pod"))
}

func TestHandleDeletePodReportsStatefulSetOwnerCheckStage(t *testing.T) {
	pod, subnet := podEventFixture()
	pod.Name = "test-sts-0"
	now := metav1.Now()
	pod.DeletionTimestamp = &now
	pod.OwnerReferences = []metav1.OwnerReference{{
		APIVersion: appsv1.SchemeGroupVersion.String(),
		Kind:       util.KindStatefulSet,
		Name:       "test-sts",
		UID:        "sts-uid",
	}}
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Pods: []*corev1.Pod{pod}, Subnets: []*fabricv1.Subnet{subnet}})
	require.NoError(t, err)
	fc.fakeController.config.KubeClient.(*k8sfake.Clientset).PrependReactor("get", "statefulsets", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("get statefulset failed")
	})
	storeDeletingPod(fc.fakeController, pod)

	err = fc.fakeController.handleDeletePod("default/test-pod")

	require.EqualError(t, err, "get statefulset failed")
	assertPodEvent(t, fc.fakeController, "Warning PodNetworkReleaseFailed", "stage=checkStatefulSetOwner", "get statefulset failed")
}

func TestHandleDeletePodWithoutResourcesDoesNotRecordSuccess(t *testing.T) {
	pod, subnet := podEventFixture()
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Pods: []*corev1.Pod{pod}, Subnets: []*fabricv1.Subnet{subnet}})
	require.NoError(t, err)
	fc.mockOvnClient.EXPECT().ListNormalLogicalSwitchPorts(true, map[string]string{"pod": "default/test-pod"}).Return(nil, nil)
	storeDeletingPod(fc.fakeController, pod)

	err = fc.fakeController.handleDeletePod("default/test-pod")

	require.NoError(t, err)
	assertNoPodEvent(t, fc.fakeController)
}

func TestHandleDeletePodWithReplacementDoesNotRecordSuccess(t *testing.T) {
	deletedPod, subnet := podEventFixture()
	livePod := deletedPod.DeepCopy()
	livePod.UID = "replacement-uid"
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Pods: []*corev1.Pod{livePod}, Subnets: []*fabricv1.Subnet{subnet}})
	require.NoError(t, err)
	storeDeletingPod(fc.fakeController, deletedPod)

	err = fc.fakeController.handleDeletePod("default/test-pod")

	require.NoError(t, err)
	assertNoPodEvent(t, fc.fakeController)
}

func TestHandleAddOrUpdatePodRecordsAllocationSuccess(t *testing.T) {
	pod, subnet := podEventFixture()
	pod.Annotations[util.MacAddressAnnotation] = "00:00:00:00:00:01"
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Pods: []*corev1.Pod{pod}, Subnets: []*fabricv1.Subnet{subnet}})
	require.NoError(t, err)
	require.NoError(t, fc.fakeController.ipam.AddOrUpdateSubnet(subnet.Name, subnet.Spec.CIDRBlock, subnet.Spec.Gateway, nil))
	expectNoPortHoldsAddress(fc)
	portName := ovs.PodNameToPortName(pod.Name, pod.Namespace, util.OvnProvider)
	fc.mockOvnClient.EXPECT().ListNormalLogicalSwitchPorts(true, gomock.Any()).Return(nil, nil)
	fc.mockOvnClient.EXPECT().ReconcilePortDHCPOptions(subnet.Name, portName, gomock.Any(), subnet.Spec.CIDRBlock, "", "", "", 0).Return(&ovs.DHCPOptionsUUIDs{}, false, nil).Times(2)
	fc.mockOvnClient.EXPECT().GetLogicalSwitchPort(gomock.Any(), true).Return(nil, nil)
	fc.mockOvnClient.EXPECT().CreateLogicalSwitchPort(subnet.Name, portName, gomock.Any(), gomock.Any(), pod.Name, pod.Namespace, false, "", "", false, gomock.Any(), util.DefaultVpc).Return(nil)

	err = fc.fakeController.handleAddOrUpdatePod("default/test-pod")

	require.NoError(t, err)
	assertPodEvent(t, fc.fakeController, "Normal PodNetworkAllocated", "provider=fabric", "subnet=subnet-a", "ip=10.0.0.", "mac=00:00:00:00:00:01", "logicalSwitchPort=test-pod.default")
}

func TestHandleAddOrUpdatePodReportsOnlyAllocatedNetworks(t *testing.T) {
	const provider = "net1.default.fabric"
	pod, defaultSubnet := podEventFixture()
	pod.Annotations[util.AllocatedAnnotation] = "true"
	pod.Annotations[util.RoutedAnnotation] = "true"
	pod.Annotations[util.IPAddressAnnotation] = "10.0.0.2"
	pod.Annotations[nadv1.NetworkAttachmentAnnot] = `[{"name":"net1"}]`
	pod.Annotations[fmt.Sprintf(util.LogicalSwitchAnnotationTemplate, provider)] = "subnet-b"
	attachmentSubnet := &fabricv1.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "subnet-b"}, Spec: fabricv1.SubnetSpec{
		CIDRBlock: "10.1.0.0/24", Gateway: "10.1.0.1", Protocol: fabricv1.ProtocolIPv4, Provider: provider, Vpc: util.DefaultVpc,
	}}
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Pods:    []*corev1.Pod{pod},
		Subnets: []*fabricv1.Subnet{defaultSubnet, attachmentSubnet},
		NetworkAttachments: []*nadv1.NetworkAttachmentDefinition{{
			ObjectMeta: metav1.ObjectMeta{Name: "net1", Namespace: metav1.NamespaceDefault},
			Spec:       nadv1.NetworkAttachmentDefinitionSpec{Config: `{"cniVersion":"0.3.1","name":"net1","type":"fabric","provider":"net1.default.fabric"}`},
		}},
	})
	require.NoError(t, err)
	require.NoError(t, fc.fakeController.ipam.AddOrUpdateSubnet(attachmentSubnet.Name, attachmentSubnet.Spec.CIDRBlock, attachmentSubnet.Spec.Gateway, nil))
	expectNoPortHoldsAddress(fc)
	defaultPort := ovs.PodNameToPortName(pod.Name, pod.Namespace, util.OvnProvider)
	attachmentPort := ovs.PodNameToPortName(pod.Name, pod.Namespace, provider)
	fc.mockOvnClient.EXPECT().ListNormalLogicalSwitchPorts(true, gomock.Any()).Return([]ovnnb.LogicalSwitchPort{{Name: defaultPort}}, nil)
	fc.mockOvnClient.EXPECT().ReconcilePortDHCPOptions(attachmentSubnet.Name, attachmentPort, gomock.Any(), attachmentSubnet.Spec.CIDRBlock, "", "", "", 0).Return(&ovs.DHCPOptionsUUIDs{}, false, nil).Times(2)
	fc.mockOvnClient.EXPECT().ReconcilePortDHCPOptions(defaultSubnet.Name, defaultPort, gomock.Any(), defaultSubnet.Spec.CIDRBlock, "", "", "", 0).Return(&ovs.DHCPOptionsUUIDs{}, false, nil)
	fc.mockOvnClient.EXPECT().GetLogicalSwitchPort(gomock.Any(), true).Return(nil, nil)
	fc.mockOvnClient.EXPECT().CreateLogicalSwitchPort(attachmentSubnet.Name, attachmentPort, gomock.Any(), gomock.Any(), pod.Name, pod.Namespace, false, "", "", false, gomock.Any(), util.DefaultVpc).Return(nil)

	err = fc.fakeController.handleAddOrUpdatePod("default/test-pod")

	require.NoError(t, err)
	event := assertPodEvent(t, fc.fakeController, "Normal PodNetworkAllocated", "provider="+provider, "subnet=subnet-b", "logicalSwitchPort="+attachmentPort)
	assert.NotContains(t, event, "provider=fabric")
}

func TestHandleAddOrUpdatePodCombinesAllocatedAndRemovedNetworks(t *testing.T) {
	const (
		allocatedProvider = "net1.default.fabric"
		removedProvider   = "old.default.fabric"
	)
	pod, defaultSubnet := podEventFixture()
	pod.Annotations[util.AllocatedAnnotation] = "true"
	pod.Annotations[util.RoutedAnnotation] = "true"
	pod.Annotations[util.IPAddressAnnotation] = "10.0.0.2"
	pod.Annotations[nadv1.NetworkAttachmentAnnot] = `[{"name":"net1"}]`
	pod.Annotations[fmt.Sprintf(util.LogicalSwitchAnnotationTemplate, allocatedProvider)] = "subnet-b"
	pod.Annotations[fmt.Sprintf(util.AllocatedAnnotationTemplate, removedProvider)] = "true"
	pod.Annotations[fmt.Sprintf(util.LogicalSwitchAnnotationTemplate, removedProvider)] = "subnet-old"
	attachmentSubnet := &fabricv1.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "subnet-b"}, Spec: fabricv1.SubnetSpec{
		CIDRBlock: "10.1.0.0/24", Gateway: "10.1.0.1", Protocol: fabricv1.ProtocolIPv4, Provider: allocatedProvider, Vpc: util.DefaultVpc,
	}}
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Pods:    []*corev1.Pod{pod},
		Subnets: []*fabricv1.Subnet{defaultSubnet, attachmentSubnet},
		NetworkAttachments: []*nadv1.NetworkAttachmentDefinition{{
			ObjectMeta: metav1.ObjectMeta{Name: "net1", Namespace: metav1.NamespaceDefault},
			Spec:       nadv1.NetworkAttachmentDefinitionSpec{Config: `{"cniVersion":"0.3.1","name":"net1","type":"fabric","provider":"net1.default.fabric"}`},
		}},
	})
	require.NoError(t, err)
	require.NoError(t, fc.fakeController.ipam.AddOrUpdateSubnet(attachmentSubnet.Name, attachmentSubnet.Spec.CIDRBlock, attachmentSubnet.Spec.Gateway, nil))
	expectNoPortHoldsAddress(fc)
	defaultPort := ovs.PodNameToPortName(pod.Name, pod.Namespace, util.OvnProvider)
	allocatedPort := ovs.PodNameToPortName(pod.Name, pod.Namespace, allocatedProvider)
	removedPort := ovs.PodNameToPortName(pod.Name, pod.Namespace, removedProvider)
	fc.mockOvnClient.EXPECT().ListNormalLogicalSwitchPorts(true, gomock.Any()).Return([]ovnnb.LogicalSwitchPort{
		{Name: defaultPort},
		{Name: removedPort, ExternalIDs: map[string]string{"ls": "subnet-old"}},
	}, nil)
	fc.mockOvnClient.EXPECT().DeleteLogicalSwitchPort(removedPort).Return(nil)
	fc.mockOvnClient.EXPECT().ReconcilePortDHCPOptions(attachmentSubnet.Name, allocatedPort, gomock.Any(), attachmentSubnet.Spec.CIDRBlock, "", "", "", 0).Return(&ovs.DHCPOptionsUUIDs{}, false, nil).Times(2)
	fc.mockOvnClient.EXPECT().ReconcilePortDHCPOptions(defaultSubnet.Name, defaultPort, gomock.Any(), defaultSubnet.Spec.CIDRBlock, "", "", "", 0).Return(&ovs.DHCPOptionsUUIDs{}, false, nil)
	fc.mockOvnClient.EXPECT().GetLogicalSwitchPort(gomock.Any(), true).Return(nil, nil)
	fc.mockOvnClient.EXPECT().CreateLogicalSwitchPort(attachmentSubnet.Name, allocatedPort, gomock.Any(), gomock.Any(), pod.Name, pod.Namespace, false, "", "", false, gomock.Any(), util.DefaultVpc).Return(nil)

	err = fc.fakeController.handleAddOrUpdatePod("default/test-pod")

	require.NoError(t, err)
	assertPodEvent(t, fc.fakeController,
		"Normal PodNetworkAllocated",
		"provider="+allocatedProvider,
		"logicalSwitchPort="+allocatedPort,
		"provider="+removedProvider,
		"logicalSwitchPort="+removedPort,
	)
	assertNoPodEvent(t, fc.fakeController)
}

func TestHandleAddOrUpdatePodReportsOnlyRoutedNetworks(t *testing.T) {
	const provider = "net1.default.fabric"
	pod, defaultSubnet := podEventFixture()
	pod.Spec.NodeName = "node-a"
	pod.Annotations[util.AllocatedAnnotation] = "true"
	pod.Annotations[util.RoutedAnnotation] = "true"
	pod.Annotations[util.IPAddressAnnotation] = "10.0.0.2"
	pod.Annotations[nadv1.NetworkAttachmentAnnot] = `[{"name":"net1"}]`
	pod.Annotations[fmt.Sprintf(util.AllocatedAnnotationTemplate, provider)] = "true"
	pod.Annotations[fmt.Sprintf(util.LogicalSwitchAnnotationTemplate, provider)] = "subnet-b"
	pod.Annotations[fmt.Sprintf(util.IPAddressAnnotationTemplate, provider)] = "10.1.0.2"
	attachmentSubnet := &fabricv1.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "subnet-b"}, Spec: fabricv1.SubnetSpec{
		CIDRBlock: "10.1.0.0/24", Gateway: "10.1.0.1", Protocol: fabricv1.ProtocolIPv4, Provider: provider, Vpc: "other-vpc",
	}}
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Pods:    []*corev1.Pod{pod},
		Nodes:   []*corev1.Node{{ObjectMeta: metav1.ObjectMeta{Name: pod.Spec.NodeName}}},
		Subnets: []*fabricv1.Subnet{defaultSubnet, attachmentSubnet},
		NetworkAttachments: []*nadv1.NetworkAttachmentDefinition{{
			ObjectMeta: metav1.ObjectMeta{Name: "net1", Namespace: metav1.NamespaceDefault},
			Spec:       nadv1.NetworkAttachmentDefinitionSpec{Config: `{"cniVersion":"0.3.1","name":"net1","type":"fabric","provider":"net1.default.fabric"}`},
		}},
	})
	require.NoError(t, err)
	defaultPort := ovs.PodNameToPortName(pod.Name, pod.Namespace, util.OvnProvider)
	attachmentPort := ovs.PodNameToPortName(pod.Name, pod.Namespace, provider)
	fc.mockOvnClient.EXPECT().ListNormalLogicalSwitchPorts(true, gomock.Any()).Return([]ovnnb.LogicalSwitchPort{{Name: defaultPort}, {Name: attachmentPort}}, nil)
	fc.mockOvnClient.EXPECT().ReconcilePortDHCPOptions(defaultSubnet.Name, defaultPort, gomock.Any(), defaultSubnet.Spec.CIDRBlock, "", "", "", 0).Return(&ovs.DHCPOptionsUUIDs{}, false, nil)
	fc.mockOvnClient.EXPECT().ReconcilePortDHCPOptions(attachmentSubnet.Name, attachmentPort, gomock.Any(), attachmentSubnet.Spec.CIDRBlock, "", "", "", 0).Return(&ovs.DHCPOptionsUUIDs{}, false, nil)
	fc.mockOvnClient.EXPECT().ListPortGroups(gomock.Any()).Return(nil, nil).Times(2)

	err = fc.fakeController.handleAddOrUpdatePod("default/test-pod")

	require.NoError(t, err)
	event := assertPodEvent(t, fc.fakeController, "Normal PodNetworkUpdated", "provider="+provider, "subnet=subnet-b", "logicalSwitchPort="+attachmentPort)
	assert.NotContains(t, event, "provider=fabric")
}

func TestHandleAddOrUpdatePodRecordsAllocationDHCPFailureOnce(t *testing.T) {
	pod, subnet := podEventFixture()
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Pods: []*corev1.Pod{pod}, Subnets: []*fabricv1.Subnet{subnet}})
	require.NoError(t, err)
	require.NoError(t, fc.fakeController.ipam.AddOrUpdateSubnet(subnet.Name, subnet.Spec.CIDRBlock, subnet.Spec.Gateway, nil))
	expectNoPortHoldsAddress(fc)
	portName := ovs.PodNameToPortName(pod.Name, pod.Namespace, util.OvnProvider)
	fc.mockOvnClient.EXPECT().ListNormalLogicalSwitchPorts(true, gomock.Any()).Return(nil, nil)
	fc.mockOvnClient.EXPECT().ReconcilePortDHCPOptions(subnet.Name, portName, gomock.Any(), subnet.Spec.CIDRBlock, "", "", "", 0).Return(nil, false, errors.New("allocate dhcp failed"))

	err = fc.fakeController.handleAddOrUpdatePod("default/test-pod")

	require.EqualError(t, err, "allocate dhcp failed")
	assertPodEvent(t, fc.fakeController, "Warning PodNetworkAllocationFailed", "stage=reconcilePortDHCPOptions", "allocate dhcp failed")
	assertNoPodEvent(t, fc.fakeController)
}

func TestReconcileAllocateSubnetsSpecificFailureEventsIncludeStage(t *testing.T) {
	t.Run("acquire address", func(t *testing.T) {
		pod, subnet := podEventFixture()
		fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Pods: []*corev1.Pod{pod}, Subnets: []*fabricv1.Subnet{subnet}})
		require.NoError(t, err)

		_, err = fc.fakeController.reconcileAllocateSubnets(pod, []*fabricNet{{Type: providerTypeOriginal, ProviderName: util.OvnProvider, Subnet: subnet, IsDefault: true}})

		require.Error(t, err)
		assertPodEvent(t, fc.fakeController, "Warning AcquireAddressFailed", "stage=acquireAddress", err.Error())
	})

	t.Run("validate network broadcast", func(t *testing.T) {
		pod, subnet := podEventFixture()
		pod.Annotations[util.VipAnnotation] = "broadcast-vip"
		fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Pods: []*corev1.Pod{pod}, Subnets: []*fabricv1.Subnet{subnet}})
		require.NoError(t, err)
		vip := &fabricv1.Vip{
			ObjectMeta: metav1.ObjectMeta{Name: "broadcast-vip", Labels: map[string]string{}},
			Spec:       fabricv1.VipSpec{Subnet: subnet.Name},
			Status:     fabricv1.VipStatus{V4ip: "10.0.0.0", Mac: "00:00:00:00:00:01"},
		}
		_, err = fc.fakeController.config.FabricClient.FabricV1().Vips().Create(context.Background(), vip, metav1.CreateOptions{})
		require.NoError(t, err)
		indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
		require.NoError(t, indexer.Add(vip))
		fc.fakeController.virtualIpsLister = fabriclister.NewVipLister(indexer)

		_, err = fc.fakeController.reconcileAllocateSubnets(pod, []*fabricNet{{Type: providerTypeOriginal, ProviderName: util.OvnProvider, Subnet: subnet, IsDefault: true}})

		require.Error(t, err)
		assertPodEvent(t, fc.fakeController, "Warning ValidatePodNetworkFailed", "stage=validateNetworkBroadcast", err.Error())
	})

	t.Run("get vlan info", func(t *testing.T) {
		pod, subnet := podEventFixture()
		subnet.Spec.Vlan = "missing-vlan"
		fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Pods: []*corev1.Pod{pod}, Subnets: []*fabricv1.Subnet{subnet}})
		require.NoError(t, err)
		require.NoError(t, fc.fakeController.ipam.AddOrUpdateSubnet(subnet.Name, subnet.Spec.CIDRBlock, subnet.Spec.Gateway, nil))
		expectNoPortHoldsAddress(fc)

		_, err = fc.fakeController.reconcileAllocateSubnets(pod, []*fabricNet{{Type: providerTypeOriginal, ProviderName: util.OvnProvider, Subnet: subnet, IsDefault: true}})

		require.Error(t, err)
		assertPodEvent(t, fc.fakeController, "Warning GetVlanInfoFailed", "stage=getVlanInfo", err.Error())
	})

	t.Run("create logical switch port", func(t *testing.T) {
		pod, subnet := podEventFixture()
		fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Pods: []*corev1.Pod{pod}, Subnets: []*fabricv1.Subnet{subnet}})
		require.NoError(t, err)
		require.NoError(t, fc.fakeController.ipam.AddOrUpdateSubnet(subnet.Name, subnet.Spec.CIDRBlock, subnet.Spec.Gateway, nil))
		expectNoPortHoldsAddress(fc)
		fc.mockOvnClient.EXPECT().ReconcilePortDHCPOptions(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(&ovs.DHCPOptionsUUIDs{}, false, nil)
		fc.mockOvnClient.EXPECT().GetLogicalSwitchPort(gomock.Any(), true).Return(nil, nil)
		fc.mockOvnClient.EXPECT().CreateLogicalSwitchPort(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(errors.New("create port failed"))

		_, err = fc.fakeController.reconcileAllocateSubnets(pod, []*fabricNet{{Type: providerTypeOriginal, ProviderName: util.OvnProvider, Subnet: subnet, IsDefault: true}})

		require.EqualError(t, err, "create port failed")
		assertPodEvent(t, fc.fakeController, "Warning CreateOVNPortFailed", "stage=createLogicalSwitchPort", err.Error())
	})

	t.Run("set logical switch port layer2 forward", func(t *testing.T) {
		pod, subnet := podEventFixture()
		pod.Annotations[fmt.Sprintf(util.Layer2ForwardAnnotationTemplate, util.OvnProvider)] = "true"
		fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Pods: []*corev1.Pod{pod}, Subnets: []*fabricv1.Subnet{subnet}})
		require.NoError(t, err)
		require.NoError(t, fc.fakeController.ipam.AddOrUpdateSubnet(subnet.Name, subnet.Spec.CIDRBlock, subnet.Spec.Gateway, nil))
		expectNoPortHoldsAddress(fc)
		fc.mockOvnClient.EXPECT().ReconcilePortDHCPOptions(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(&ovs.DHCPOptionsUUIDs{}, false, nil)
		fc.mockOvnClient.EXPECT().GetLogicalSwitchPort(gomock.Any(), true).Return(nil, nil)
		fc.mockOvnClient.EXPECT().CreateLogicalSwitchPort(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
		fc.mockOvnClient.EXPECT().EnablePortLayer2forward(gomock.Any()).Return(errors.New("enable layer2 forward failed"))

		_, err = fc.fakeController.reconcileAllocateSubnets(pod, []*fabricNet{{Type: providerTypeOriginal, ProviderName: util.OvnProvider, Subnet: subnet, IsDefault: true}})

		require.EqualError(t, err, "enable layer2 forward failed")
		assertPodEvent(t, fc.fakeController, "Warning SetOVNPortL2ForwardFailed", "stage=setLogicalSwitchPortLayer2Forward", err.Error())
	})
}

func TestReconcileAllocateSubnetsRefetchFailureRecordsOriginalPod(t *testing.T) {
	pod, subnet := podEventFixture()
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Pods: []*corev1.Pod{pod}, Subnets: []*fabricv1.Subnet{subnet}})
	require.NoError(t, err)
	require.NoError(t, fc.fakeController.ipam.AddOrUpdateSubnet(subnet.Name, subnet.Spec.CIDRBlock, subnet.Spec.Gateway, nil))
	injectedErr := errors.New("get patched pod failed")
	fc.fakeController.config.KubeClient.(*k8sfake.Clientset).PrependReactor("get", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, injectedErr
	})
	events := useRealPodEventRecorder(t, fc.fakeController)

	updatedPod, err := fc.fakeController.reconcileAllocateSubnets(pod, []*fabricNet{{
		Type: providerTypeIPAM, ProviderName: util.OvnProvider, Subnet: subnet, IsDefault: true,
	}})

	require.Nil(t, updatedPod)
	require.ErrorIs(t, err, injectedErr)
	assertRecordedPodEvent(t, events, pod, "PodNetworkAllocationFailed", "stage=getPatchedPod")
}

func TestHandleAddOrUpdatePodReportsActualAllocatedSubnet(t *testing.T) {
	pod, subnetA := podEventFixture()
	pod.Annotations = map[string]string{
		util.IPAddressAnnotation:                                      "10.1.0.2",
		util.MacAddressAnnotation:                                     "00:00:00:00:00:01",
		fmt.Sprintf(util.PortVipAnnotationTemplate, util.OvnProvider): "10.1.0.100",
	}
	subnetB := subnetA.DeepCopy()
	subnetB.Name = "subnet-b"
	subnetB.Spec.CIDRBlock = "10.1.0.0/24"
	subnetB.Spec.Gateway = "10.1.0.1"
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name: metav1.NamespaceDefault,
		Annotations: map[string]string{
			util.LogicalSwitchAnnotation: "subnet-a,subnet-b",
		},
	}}
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Pods:       []*corev1.Pod{pod},
		Subnets:    []*fabricv1.Subnet{subnetA, subnetB},
		Namespaces: []*corev1.Namespace{namespace},
	})
	require.NoError(t, err)
	require.NoError(t, fc.fakeController.ipam.AddOrUpdateSubnet(subnetA.Name, subnetA.Spec.CIDRBlock, subnetA.Spec.Gateway, nil))
	require.NoError(t, fc.fakeController.ipam.AddOrUpdateSubnet(subnetB.Name, subnetB.Spec.CIDRBlock, subnetB.Spec.Gateway, nil))
	expectNoPortHoldsAddress(fc)
	fc.mockOvnClient.EXPECT().ListNormalLogicalSwitchPorts(true, gomock.Any()).Return(nil, nil)
	fc.mockOvnClient.EXPECT().ReconcilePortDHCPOptions(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(&ovs.DHCPOptionsUUIDs{}, false, nil).Times(2)
	fc.mockOvnClient.EXPECT().GetLogicalSwitchPort(gomock.Any(), true).Return(nil, nil)
	fc.mockOvnClient.EXPECT().CreateLogicalSwitchPort("subnet-b", gomock.Any(), "10.1.0.2", "00:00:00:00:00:01", pod.Name, pod.Namespace, false, "", "10.1.0.100", false, gomock.Any(), util.DefaultVpc).Return(nil)

	err = fc.fakeController.handleAddOrUpdatePod("default/test-pod")

	require.NoError(t, err)
	event := assertPodEvent(t, fc.fakeController, "Normal PodNetworkAllocated", "provider=fabric", "subnet=subnet-b", "ip=10.1.0.2")
	assert.NotContains(t, event, "subnet=subnet-a")
}

func TestHandleAddOrUpdatePodRecordsHotplugUpdate(t *testing.T) {
	const provider = "net1.default.fabric"
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name:      "test-pod",
		Namespace: metav1.NamespaceDefault,
		Annotations: map[string]string{
			nadv1.NetworkAttachmentAnnot:                                `[{"name":"net1","ips":["10.1.0.2"]}]`,
			fmt.Sprintf(util.AllocatedAnnotationTemplate, provider):     "true",
			fmt.Sprintf(util.LogicalSwitchAnnotationTemplate, provider): "subnet-b",
			fmt.Sprintf(util.MacAddressAnnotationTemplate, provider):    "00:00:00:00:00:02",
			fmt.Sprintf(util.RoutedAnnotationTemplate, provider):        "true",
		},
	}}
	subnet := &fabricv1.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "subnet-b"}, Spec: fabricv1.SubnetSpec{
		CIDRBlock: "10.1.0.0/24", Gateway: "10.1.0.1", Protocol: fabricv1.ProtocolIPv4, Provider: provider, Vpc: util.DefaultVpc,
	}}
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Pods:    []*corev1.Pod{pod},
		Subnets: []*fabricv1.Subnet{subnet},
		NetworkAttachments: []*nadv1.NetworkAttachmentDefinition{{
			ObjectMeta: metav1.ObjectMeta{Name: "net1", Namespace: metav1.NamespaceDefault},
			Spec:       nadv1.NetworkAttachmentDefinitionSpec{Config: `{"cniVersion":"0.3.1","name":"net1","type":"fabric","provider":"net1.default.fabric"}`},
		}},
	})
	require.NoError(t, err)
	fc.fakeController.config.EnableNonPrimaryCNI = true
	portName := ovs.PodNameToPortName(pod.Name, pod.Namespace, provider)
	fc.mockOvnClient.EXPECT().ListNormalLogicalSwitchPorts(true, gomock.Any()).Return(nil, nil)
	fc.mockOvnClient.EXPECT().ReconcilePortDHCPOptions(subnet.Name, portName, gomock.Any(), subnet.Spec.CIDRBlock, "", "", "", 0).Return(&ovs.DHCPOptionsUUIDs{}, false, nil)

	err = fc.fakeController.handleAddOrUpdatePod("default/test-pod")

	require.NoError(t, err)
	assertPodEvent(t, fc.fakeController, "Normal PodNetworkUpdated", "provider=net1.default.fabric", "subnet=subnet-b", "ip=10.1.0.2", "mac=00:00:00:00:00:02", "logicalSwitchPort=test-pod.default.net1.default.fabric")
}

func TestHandleAddOrUpdatePodReportsRemovedHotplugNetwork(t *testing.T) {
	const removedProvider = "old.default.fabric"
	pod, subnet := podEventFixture()
	pod.Annotations[util.AllocatedAnnotation] = "true"
	pod.Annotations[util.RoutedAnnotation] = "true"
	pod.Annotations[util.IPAddressAnnotation] = "10.0.0.2"
	pod.Annotations[fmt.Sprintf(util.AllocatedAnnotationTemplate, removedProvider)] = "true"
	pod.Annotations[fmt.Sprintf(util.RoutedAnnotationTemplate, removedProvider)] = "true"
	pod.Annotations[fmt.Sprintf(util.LogicalSwitchAnnotationTemplate, removedProvider)] = "subnet-old"
	pod.Annotations[fmt.Sprintf(util.IPAddressAnnotationTemplate, removedProvider)] = "10.2.0.2"
	pod.Annotations[fmt.Sprintf(util.MacAddressAnnotationTemplate, removedProvider)] = "00:00:00:00:00:03"
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Pods: []*corev1.Pod{pod}, Subnets: []*fabricv1.Subnet{subnet}})
	require.NoError(t, err)
	defaultPort := ovs.PodNameToPortName(pod.Name, pod.Namespace, util.OvnProvider)
	removedPort := ovs.PodNameToPortName(pod.Name, pod.Namespace, removedProvider)
	fc.mockOvnClient.EXPECT().ListNormalLogicalSwitchPorts(true, gomock.Any()).Return([]ovnnb.LogicalSwitchPort{
		{Name: defaultPort},
		{Name: removedPort, ExternalIDs: map[string]string{"ls": "subnet-old"}},
	}, nil)
	fc.mockOvnClient.EXPECT().DeleteLogicalSwitchPort(removedPort).Return(nil)
	fc.mockOvnClient.EXPECT().ReconcilePortDHCPOptions(subnet.Name, defaultPort, gomock.Any(), subnet.Spec.CIDRBlock, "", "", "", 0).Return(&ovs.DHCPOptionsUUIDs{}, false, nil)

	err = fc.fakeController.handleAddOrUpdatePod("default/test-pod")

	require.NoError(t, err)
	event := assertPodEvent(t, fc.fakeController, "Normal PodNetworkUpdated", "provider="+removedProvider, "subnet=subnet-old", "logicalSwitchPort="+removedPort)
	assert.NotContains(t, event, "provider=fabric")
}

func TestHandleAddOrUpdatePodRecordsDHCPUpdateFailure(t *testing.T) {
	pod, subnet := podEventFixture()
	pod.Annotations[util.AllocatedAnnotation] = "true"
	pod.Annotations[util.RoutedAnnotation] = "true"
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Pods: []*corev1.Pod{pod}, Subnets: []*fabricv1.Subnet{subnet}})
	require.NoError(t, err)
	fc.mockOvnClient.EXPECT().ListNormalLogicalSwitchPorts(true, gomock.Any()).Return(nil, nil)
	fc.mockOvnClient.EXPECT().ReconcilePortDHCPOptions(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, false, errors.New("update dhcp failed"))

	err = fc.fakeController.handleAddOrUpdatePod("default/test-pod")

	require.EqualError(t, err, "update dhcp failed")
	assertPodEvent(t, fc.fakeController, "Warning PodNetworkUpdateFailed", "stage=reconcilePodDHCPOptions", "update dhcp failed")
}

func TestHandleAddOrUpdatePodRecordsRouteFailure(t *testing.T) {
	pod, subnet := podEventFixture()
	pod.Spec.NodeName = "missing-node"
	pod.Annotations[util.AllocatedAnnotation] = "true"
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Pods: []*corev1.Pod{pod}, Subnets: []*fabricv1.Subnet{subnet}})
	require.NoError(t, err)
	fc.mockOvnClient.EXPECT().ListNormalLogicalSwitchPorts(true, gomock.Any()).Return(nil, nil)
	fc.mockOvnClient.EXPECT().ReconcilePortDHCPOptions(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(&ovs.DHCPOptionsUUIDs{}, false, nil)

	err = fc.fakeController.handleAddOrUpdatePod("default/test-pod")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "missing-node")
	assertPodEvent(t, fc.fakeController, "Warning PodNetworkUpdateFailed", "stage=reconcileRouteSubnets", "missing-node")
}

func TestHandleAddOrUpdatePodWithoutWorkDoesNotRecordSuccess(t *testing.T) {
	pod, subnet := podEventFixture()
	pod.Annotations[util.AllocatedAnnotation] = "true"
	pod.Annotations[util.RoutedAnnotation] = "true"
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Pods: []*corev1.Pod{pod}, Subnets: []*fabricv1.Subnet{subnet}})
	require.NoError(t, err)
	fc.mockOvnClient.EXPECT().ListNormalLogicalSwitchPorts(true, gomock.Any()).Return(nil, nil)
	fc.mockOvnClient.EXPECT().ReconcilePortDHCPOptions(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(&ovs.DHCPOptionsUUIDs{}, false, nil)

	err = fc.fakeController.handleAddOrUpdatePod("default/test-pod")

	require.NoError(t, err)
	assertNoPodEvent(t, fc.fakeController)
}

func podEventFixture() (*corev1.Pod, *fabricv1.Subnet) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pod", Namespace: metav1.NamespaceDefault, UID: "pod-uid", Annotations: map[string]string{
			util.LogicalSwitchAnnotation: "subnet-a",
		}},
	}
	subnet := &fabricv1.Subnet{
		ObjectMeta: metav1.ObjectMeta{Name: "subnet-a"},
		Spec: fabricv1.SubnetSpec{
			CIDRBlock: "10.0.0.0/24",
			Gateway:   "10.0.0.1",
			Protocol:  fabricv1.ProtocolIPv4,
			Provider:  util.OvnProvider,
			Vpc:       util.DefaultVpc,
			Default:   true,
		},
		Status: fabricv1.SubnetStatus{V4AvailableIPs: internal.NewBigInt(253)},
	}
	return pod, subnet
}

func storeDeletingPod(controller *Controller, pod *corev1.Pod) {
	controller.deletingPodObjMap = xsync.NewMap[string, *corev1.Pod]()
	controller.deletingPodObjMap.Store("default/test-pod", pod)
}

type errorOnceIPLister struct {
	ip    *fabricv1.IP
	err   error
	calls int
}

func (l *errorOnceIPLister) List(labels.Selector) ([]*fabricv1.IP, error) {
	return []*fabricv1.IP{l.ip}, nil
}

func (l *errorOnceIPLister) Get(string) (*fabricv1.IP, error) {
	l.calls++
	if l.calls == 1 {
		return nil, l.err
	}
	return l.ip, nil
}

func newIPAMNetworkController(t *testing.T) *Controller {
	t.Helper()
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name:      "test-pod",
		Namespace: metav1.NamespaceDefault,
		Annotations: map[string]string{
			nadv1.NetworkAttachmentAnnot: `[{"name":"net1"}]`,
		},
	}}
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Pods: []*corev1.Pod{pod},
		Subnets: []*fabricv1.Subnet{{ObjectMeta: metav1.ObjectMeta{Name: "ipam-subnet"}, Spec: fabricv1.SubnetSpec{
			CIDRBlock: "10.1.0.0/24", Provider: "net1.default", Protocol: fabricv1.ProtocolIPv4,
		}}},
		NetworkAttachments: []*nadv1.NetworkAttachmentDefinition{{
			ObjectMeta: metav1.ObjectMeta{Name: "net1", Namespace: metav1.NamespaceDefault},
			Spec:       nadv1.NetworkAttachmentDefinitionSpec{Config: ipamNADConfig(util.CniTypeName)},
		}},
	})
	require.NoError(t, err)
	fc.fakeController.config.EnableNonPrimaryCNI = true
	return fc.fakeController
}

func TestGetPodAttachmentNetIgnoresNonFabricIPAMWithoutSubnet(t *testing.T) {
	controller := newIPAMSubnetMissingController(t, ipamNADConfig("host-local"))
	pod, err := controller.podsLister.Pods(metav1.NamespaceDefault).Get("test-pod")
	require.NoError(t, err)

	nets, err := controller.getPodAttachmentNet(pod)
	require.NoError(t, err)
	assert.Empty(t, nets)
}

func TestGetPodAttachmentNetIPAMConflistWithoutSubnet(t *testing.T) {
	tests := []struct {
		name    string
		config  string
		wantErr bool
	}{
		{
			name:    "fabric IPAM returns an error",
			config:  `{"cniVersion":"0.3.1","name":"net1","plugins":[{"type":"macvlan","ipam":{"type":"fabric"}}]}`,
			wantErr: true,
		},
		{
			name:   "non-fabric IPAM is ignored",
			config: `{"cniVersion":"0.3.1","name":"net1","plugins":[{"type":"macvlan","ipam":{"type":"host-local"}}]}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			controller := newIPAMSubnetMissingController(t, tt.config)
			pod, err := controller.podsLister.Pods(metav1.NamespaceDefault).Get("test-pod")
			require.NoError(t, err)

			nets, err := controller.getPodAttachmentNet(pod)
			if tt.wantErr {
				require.EqualError(t, err, "provider net1.default is not bound to any subnet")
				return
			}
			require.NoError(t, err)
			assert.Empty(t, nets)
		})
	}
}

func TestGetPodAttachmentNetIgnoresMissingFabricIPAMSubnetForDeletingPod(t *testing.T) {
	controller := newIPAMSubnetMissingController(t, ipamNADConfig(util.CniTypeName))
	pod, err := controller.podsLister.Pods(metav1.NamespaceDefault).Get("test-pod")
	require.NoError(t, err)
	pod = pod.DeepCopy()
	now := metav1.Now()
	pod.DeletionTimestamp = &now

	nets, err := controller.getPodAttachmentNet(pod)
	require.NoError(t, err)
	assert.Empty(t, nets)
}

func newIPAMSubnetMissingController(t *testing.T, config string) *Controller {
	t.Helper()

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-pod",
			Namespace: metav1.NamespaceDefault,
			Annotations: map[string]string{
				nadv1.NetworkAttachmentAnnot: `[{"name": "net1"}]`,
			},
		},
	}

	fakeController, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Pods: []*corev1.Pod{pod},
		NetworkAttachments: []*nadv1.NetworkAttachmentDefinition{
			{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "net1",
					Namespace: metav1.NamespaceDefault,
				},
				Spec: nadv1.NetworkAttachmentDefinitionSpec{
					Config: config,
				},
			},
		},
	})
	require.NoError(t, err)
	controller := fakeController.fakeController
	controller.config.EnableNonPrimaryCNI = true
	return controller
}

func ipamNADConfig(ipamType string) string {
	return fmt.Sprintf(`{"cniVersion":"0.3.1","name":"net1","type":"macvlan","ipam":{"type":%q}}`, ipamType)
}

func assertPodEvent(t *testing.T, controller *Controller, parts ...string) string {
	t.Helper()

	recorder := controller.recorder.(*record.FakeRecorder)
	select {
	case event := <-recorder.Events:
		for _, part := range parts {
			assert.Contains(t, event, part)
		}
		return event
	case <-time.After(time.Second):
		t.Fatal("expected pod event")
		return ""
	}
}

func assertNoPodEvent(t *testing.T, controller *Controller) {
	t.Helper()

	recorder := controller.recorder.(*record.FakeRecorder)
	select {
	case event := <-recorder.Events:
		t.Fatalf("unexpected pod event: %s", event)
	default:
	}
}

func useRealPodEventRecorder(t *testing.T, controller *Controller) <-chan *corev1.Event {
	t.Helper()

	events := make(chan *corev1.Event, 1)
	broadcaster := record.NewBroadcaster()
	watcher := broadcaster.StartEventWatcher(func(event *corev1.Event) {
		events <- event
	})
	t.Cleanup(func() {
		watcher.Stop()
		broadcaster.Shutdown()
	})
	controller.recorder = broadcaster.NewRecorder(kubescheme.Scheme, corev1.EventSource{Component: controllerAgentName})
	return events
}

func assertRecordedPodEvent(t *testing.T, events <-chan *corev1.Event, pod *corev1.Pod, reason string, messageParts ...string) {
	t.Helper()

	select {
	case event := <-events:
		assert.Equal(t, corev1.EventTypeWarning, event.Type)
		assert.Equal(t, reason, event.Reason)
		assert.Equal(t, "Pod", event.InvolvedObject.Kind)
		assert.Equal(t, pod.Namespace, event.InvolvedObject.Namespace)
		assert.Equal(t, pod.Name, event.InvolvedObject.Name)
		assert.Equal(t, pod.UID, event.InvolvedObject.UID)
		for _, part := range messageParts {
			assert.Contains(t, event.Message, part)
		}
	case <-time.After(time.Second):
		t.Fatal("expected pod event")
	}
}

func TestReconcileRouteSubnetsKeepsPortInPolicyGroupsOnSingleNode(t *testing.T) {
	const nodeName = "node-a"
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "loki-0",
			Namespace: "monitoring",
			Annotations: map[string]string{
				fmt.Sprintf(util.AllocatedAnnotationTemplate, util.OvnProvider):     "true",
				fmt.Sprintf(util.IPAddressAnnotationTemplate, util.OvnProvider):     "10.16.0.5",
				fmt.Sprintf(util.LogicalSwitchAnnotationTemplate, util.OvnProvider): util.DefaultSubnet,
			},
		},
		Spec: corev1.PodSpec{NodeName: nodeName},
	}
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Name:        nodeName,
		Annotations: map[string]string{util.PortNameAnnotation: "ovn-node-a"},
	}}
	subnet := &fabricv1.Subnet{
		ObjectMeta: metav1.ObjectMeta{Name: util.DefaultSubnet},
		Spec:       fabricv1.SubnetSpec{Provider: util.OvnProvider, Vpc: util.DefaultVpc},
	}

	fakeController, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Pods:    []*corev1.Pod{pod},
		Nodes:   []*corev1.Node{node},
		Subnets: []*fabricv1.Subnet{subnet},
	})
	require.NoError(t, err)
	controller := fakeController.fakeController
	mockOvnClient := fakeController.mockOvnClient

	mockOvnClient.EXPECT().ListPortGroups(gomock.Any()).Return([]ovnnb.PortGroup{{Name: "ovn.node.a"}}, nil).AnyTimes()
	mockOvnClient.EXPECT().PortGroupAddPorts("ovn.node.a", "loki-0.monitoring").Return(nil)
	mockOvnClient.EXPECT().DeleteLogicalRouterStaticRoute(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)

	err = controller.reconcileRouteSubnets(pod, []*fabricNet{{ProviderName: util.OvnProvider, Subnet: subnet}})
	require.NoError(t, err)
}

// expectNoPortHoldsAddress lets the address owner check of an allocation find
// no logical switch port that holds the offered address.
func expectNoPortHoldsAddress(fc *fakeController) {
	fc.mockOvnClient.EXPECT().ListLogicalSwitchPorts(true, gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
}

func TestReconcileAllocateSubnetsSyncsSecurityGroupsOfReusedPort(t *testing.T) {
	for _, l2Fails := range []bool{false, true} {
		t.Run(fmt.Sprintf("layer2 failure %v", l2Fails), func(t *testing.T) {
			pod, subnet := podEventFixture()
			pod.Annotations[fmt.Sprintf(util.SecurityGroupAnnotationTemplate, util.OvnProvider)] = "kept"
			pod.Annotations[fmt.Sprintf(util.Layer2ForwardAnnotationTemplate, util.OvnProvider)] = "true"
			fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Pods: []*corev1.Pod{pod}, Subnets: []*fabricv1.Subnet{subnet}})
			require.NoError(t, err)
			c := fc.fakeController
			c.syncSgPortsQueue = newTypedRateLimitingQueue[string]("SyncSgPorts", nil)
			t.Cleanup(c.syncSgPortsQueue.ShutDown)
			require.NoError(t, c.ipam.AddOrUpdateSubnet(subnet.Name, subnet.Spec.CIDRBlock, subnet.Spec.Gateway, nil))
			expectNoPortHoldsAddress(fc)

			var l2Err error
			if l2Fails {
				l2Err = errors.New("layer2 failed")
			}
			fc.mockOvnClient.EXPECT().ReconcilePortDHCPOptions(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(&ovs.DHCPOptionsUUIDs{}, false, nil)
			fc.mockOvnClient.EXPECT().GetLogicalSwitchPort("test-pod.default", true).Return(&ovnnb.LogicalSwitchPort{
				ExternalIDs: map[string]string{"associated_sg_removed": "true", "associated_sg_kept": "true"},
			}, nil)
			fc.mockOvnClient.EXPECT().CreateLogicalSwitchPort(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), "kept", gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			fc.mockOvnClient.EXPECT().EnablePortLayer2forward("test-pod.default").Return(l2Err)

			_, err = c.reconcileAllocateSubnets(pod, []*fabricNet{{Type: providerTypeOriginal, ProviderName: util.OvnProvider, Subnet: subnet, IsDefault: true}})
			require.ErrorIs(t, err, l2Err)

			queued := []string{}
			for c.syncSgPortsQueue.Len() != 0 {
				name, _ := c.syncSgPortsQueue.Get()
				queued = append(queued, name)
				c.syncSgPortsQueue.Done(name)
			}
			assert.ElementsMatch(t, []string{"removed", "kept"}, queued)
		})
	}
}

func TestRestartedWorkloadKeepsTheSubnetOfItsRetainedIP(t *testing.T) {
	controller := true
	vmPod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "virt-launcher-vm-x", Namespace: "default", OwnerReferences: []metav1.OwnerReference{{
		APIVersion: kubevirtv1.SchemeGroupVersion.String(), Kind: util.KindVirtualMachineInstance, Name: "vm", Controller: &controller,
	}}}}
	stsPod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "web-0", Namespace: "default", OwnerReferences: []metav1.OwnerReference{{
		APIVersion: "apps/v1", Kind: util.KindStatefulSet, Name: "web", Controller: &controller,
	}}}}
	subnet := func(name string, free int) *fabricv1.Subnet {
		return &fabricv1.Subnet{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec:       fabricv1.SubnetSpec{Protocol: fabricv1.ProtocolIPv4},
			Status:     fabricv1.SubnetStatus{V4AvailableIPs: internal.NewBigInt(int64(free))},
		}
	}

	for _, tc := range []struct {
		name, ipName, ipSubnet, want string
		pod                          *corev1.Pod
	}{
		{name: "VM on a full subnet", pod: vmPod, ipName: "vm.default", ipSubnet: "second", want: "second"},
		{name: "StatefulSet on a full subnet", pod: stsPod, ipName: "web-0.default", ipSubnet: "second", want: "second"},
		{name: "namespace left the subnet", pod: stsPod, ipName: "web-0.default", ipSubnet: "gone", want: "first"},
		{name: "no retained IP", pod: stsPod, ipName: "other.default", ipSubnet: "second", want: "first"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
				Namespaces: []*corev1.Namespace{{ObjectMeta: metav1.ObjectMeta{Name: "default", Annotations: map[string]string{util.LogicalSwitchAnnotation: "first,second"}}}},
				Subnets:    []*fabricv1.Subnet{subnet("first", 10), subnet("second", 0)},
				IPs:        []*fabricv1.IP{{ObjectMeta: metav1.ObjectMeta{Name: tc.ipName}, Spec: fabricv1.IPSpec{Subnet: tc.ipSubnet}}},
			})
			require.NoError(t, err)
			fc.fakeController.config.EnableKeepVMIP = true

			got, err := fc.fakeController.getPodDefaultSubnet(tc.pod)
			require.NoError(t, err)
			require.Equal(t, tc.want, got.Name)
		})
	}
}

// The restored IPAM holds the address of the stopped workload, so its subnet is
// full: the restart must still get that address.
func TestRestartedStatefulSetKeepsItsAddressAfterIPAMRestore(t *testing.T) {
	controller := true
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "web-0", Namespace: "default", OwnerReferences: []metav1.OwnerReference{{
		APIVersion: "apps/v1", Kind: util.KindStatefulSet, Name: "web", Controller: &controller,
	}}}}
	subnet := func(name, cidr, gateway string, free int) *fabricv1.Subnet {
		return &fabricv1.Subnet{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec:       fabricv1.SubnetSpec{Protocol: fabricv1.ProtocolIPv4, CIDRBlock: cidr, Gateway: gateway, Provider: util.OvnProvider, ExcludeIps: []string{gateway}},
			Status:     fabricv1.SubnetStatus{V4AvailableIPs: internal.NewBigInt(int64(free))},
		}
	}
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Pods:       []*corev1.Pod{pod},
		Namespaces: []*corev1.Namespace{{ObjectMeta: metav1.ObjectMeta{Name: "default", Annotations: map[string]string{util.LogicalSwitchAnnotation: "first,second"}}}},
		Subnets:    []*fabricv1.Subnet{subnet("first", "10.0.0.0/24", "10.0.0.1", 253), subnet("second", "10.1.0.0/30", "10.1.0.1", 0)},
		IPs: []*fabricv1.IP{{
			ObjectMeta: metav1.ObjectMeta{Name: "web-0.default"},
			Spec:       fabricv1.IPSpec{Subnet: "second", PodName: "web-0", Namespace: "default", PodType: util.KindStatefulSet, IPAddress: "10.1.0.2", V4IPAddress: "10.1.0.2", MacAddress: "00:00:00:00:00:02"},
		}},
	})
	require.NoError(t, err)
	c := fc.fakeController
	fc.mockOvnClient.EXPECT().ListLogicalRouterPorts(gomock.Nil(), gomock.Any()).Return(nil, nil)
	require.NoError(t, c.InitIPAM())
	expectNoPortHoldsAddress(fc)

	podNets, err := c.getPodFabricNets(pod)
	require.NoError(t, err)
	v4, _, mac, got, err := c.acquireUnownedAddress(pod, podNets[0])

	require.NoError(t, err)
	require.Equal(t, "second", got.Name)
	require.Equal(t, "10.1.0.2", v4)
	require.Equal(t, "00:00:00:00:00:02", mac)
}
