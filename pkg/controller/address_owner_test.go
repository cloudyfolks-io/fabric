package controller

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/ovs"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

// ipObject is an IP object as a controller writes it for a pod port.
func ipObject(podName, subnet, address, mac string) *fabricv1.IP {
	portName := ovs.PodNameToPortName(podName, metav1.NamespaceDefault, util.OvnProvider)
	v4IP, v6IP := util.SplitStringIP(address)
	return &fabricv1.IP{
		ObjectMeta: metav1.ObjectMeta{Name: portName, Labels: map[string]string{util.SubnetNameLabel: subnet}},
		Spec: fabricv1.IPSpec{
			PodName:     podName,
			Namespace:   metav1.NamespaceDefault,
			Subnet:      subnet,
			IPAddress:   address,
			V4IPAddress: v4IP,
			V6IPAddress: v6IP,
			MacAddress:  mac,
		},
	}
}

// firstOfferedAddress returns the address the IPAM of a new leader offers
// first in the subnet, and gives it back.
func firstOfferedAddress(t *testing.T, fc *fakeController, subnet *fabricv1.Subnet) string {
	t.Helper()
	v4IP, _, _, err := fc.fakeController.ipam.GetRandomAddress("probe/probe", "probe", nil, subnet.Name, "", nil, true)
	require.NoError(t, err)
	fc.fakeController.ipam.ReleaseAddressByPod("probe/probe", subnet.Name)
	return v4IP
}

func TestFindAddressOwner(t *testing.T) {
	_, subnet := podEventFixture()
	deleting := ipObject("deleting-pod", subnet.Name, "10.0.0.5", "00:00:00:00:00:05")
	now := metav1.Now()
	deleting.DeletionTimestamp = &now
	deleting.Finalizers = []string{util.FabricControllerFinalizer}
	other := ipObject("other-pod", subnet.Name, "10.0.0.2", "00:00:00:00:00:02")
	own := ipObject("test-pod", subnet.Name, "10.0.0.3", "00:00:00:00:00:03")
	elsewhere := ipObject("elsewhere-pod", "subnet-b", "10.0.0.4", "00:00:00:00:00:04")
	dual := ipObject("dual-pod", subnet.Name, "10.0.0.6,fd00::6", "00:00:00:00:00:06")

	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Subnets: []*fabricv1.Subnet{subnet},
		IPs:     []*fabricv1.IP{deleting, other, own, elsewhere, dual},
	})
	require.NoError(t, err)
	c := fc.fakeController
	key, portName := "default/test-pod", ovs.PodNameToPortName("test-pod", metav1.NamespaceDefault, util.OvnProvider)

	owner, err := c.findAddressOwner(subnet, key, portName, false, "10.0.0.2")
	require.NoError(t, err)
	require.NotNil(t, owner, "an IP object of another pod holds the address")
	require.Equal(t, "IP", owner.kind)
	require.Equal(t, other.Name, owner.name)
	require.Equal(t, "default/other-pod", owner.key)
	require.Equal(t, other.Name, owner.nic)
	require.Equal(t, "00:00:00:00:00:02", owner.mac)

	for name, address := range map[string]string{
		"own IP object":               "10.0.0.3",
		"IP object of another subnet": "10.0.0.4",
		"IP object being deleted":     "10.0.0.5",
		"free address":                "10.0.0.9",
	} {
		owner, err := c.findAddressOwner(subnet, key, portName, false, address)
		require.NoError(t, err)
		require.Nil(t, owner, name)
	}

	owner, err = c.findAddressOwner(subnet, key, portName, false, "", "fd00:0:0:0:0:0:0:6")
	require.NoError(t, err)
	require.NotNil(t, owner, "an IPv6 address matches in any notation")
	require.Equal(t, "fd00::6", owner.address)

	owner, err = c.findAddressOwner(subnet, key, portName, false)
	require.NoError(t, err)
	require.Nil(t, owner, "no address to check")

	t.Run("logical switch port", func(t *testing.T) {
		fc.mockOvnClient.EXPECT().ListLogicalSwitchPorts(true, map[string]string{ovs.LogicalSwitchKey: subnet.Name}, gomock.Any()).
			DoAndReturn(func(_ bool, _ map[string]string, filter func(*ovnnb.LogicalSwitchPort) bool) ([]ovnnb.LogicalSwitchPort, error) {
				ports := []ovnnb.LogicalSwitchPort{
					{Name: portName, Addresses: []string{"00:00:00:00:00:07 10.0.0.7"}, ExternalIDs: map[string]string{"pod": key}},
					{Name: "port-pod.default", Addresses: []string{"00:00:00:00:00:07 10.0.0.7"}, ExternalIDs: map[string]string{"pod": "default/port-pod"}},
				}
				var matched []ovnnb.LogicalSwitchPort
				for i := range ports {
					if filter(&ports[i]) {
						matched = append(matched, ports[i])
					}
				}
				return matched, nil
			})

		owner, err := c.findAddressOwner(subnet, key, portName, true, "10.0.0.7")
		require.NoError(t, err)
		require.NotNil(t, owner, "a logical switch port of another pod holds the address")
		require.Equal(t, "LogicalSwitchPort", owner.kind)
		require.Equal(t, "port-pod.default", owner.name)
		require.Equal(t, "default/port-pod", owner.key)
		require.Equal(t, "00:00:00:00:00:07", owner.mac)
	})
}

// TestReconcileAllocateSubnetsRefusesAddressOfAnotherController reproduces
// the allocation of a second leader: its IPAM was built before the other
// leader handed out an address, so the IPAM offers that address again. The
// IP object or the logical switch port that the other leader wrote must stop
// the allocation and the pod must get another address.
func TestReconcileAllocateSubnetsRefusesAddressOfAnotherController(t *testing.T) {
	for _, source := range []string{"IP", "LogicalSwitchPort"} {
		t.Run(source, func(t *testing.T) {
			pod, subnet := podEventFixture()
			probe, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Subnets: []*fabricv1.Subnet{subnet}})
			require.NoError(t, err)
			require.NoError(t, probe.fakeController.ipam.AddOrUpdateSubnet(subnet.Name, subnet.Spec.CIDRBlock, subnet.Spec.Gateway, nil))
			taken := firstOfferedAddress(t, probe, subnet)

			opts := &FakeControllerOptions{Pods: []*corev1.Pod{pod}, Subnets: []*fabricv1.Subnet{subnet}}
			if source == "IP" {
				opts.IPs = []*fabricv1.IP{ipObject("other-pod", subnet.Name, taken, "00:00:00:00:00:02")}
			}
			fc, err := newFakeControllerWithOptions(t, opts)
			require.NoError(t, err)
			c := fc.fakeController
			require.NoError(t, c.ipam.AddOrUpdateSubnet(subnet.Name, subnet.Spec.CIDRBlock, subnet.Spec.Gateway, nil))

			otherPort := ovs.PodNameToPortName("other-pod", metav1.NamespaceDefault, util.OvnProvider)
			var ports []ovnnb.LogicalSwitchPort
			if source == "LogicalSwitchPort" {
				ports = []ovnnb.LogicalSwitchPort{{
					Name:        otherPort,
					Addresses:   []string{"00:00:00:00:00:02 " + taken},
					ExternalIDs: map[string]string{"pod": "default/other-pod", ovs.LogicalSwitchKey: subnet.Name},
				}}
			}
			fc.mockOvnClient.EXPECT().ListLogicalSwitchPorts(true, gomock.Any(), gomock.Any()).Return(ports, nil).AnyTimes()
			portName := ovs.PodNameToPortName(pod.Name, pod.Namespace, util.OvnProvider)
			fc.mockOvnClient.EXPECT().ReconcilePortDHCPOptions(subnet.Name, portName, gomock.Any(), subnet.Spec.CIDRBlock, "", "", "", 0).Return(&ovs.DHCPOptionsUUIDs{}, false, nil)
			var created string
			fc.mockOvnClient.EXPECT().GetLogicalSwitchPort(gomock.Any(), true).Return(nil, nil)
			fc.mockOvnClient.EXPECT().CreateLogicalSwitchPort(subnet.Name, portName, gomock.Any(), gomock.Any(), pod.Name, pod.Namespace, false, "", "", false, gomock.Any(), util.DefaultVpc).
				DoAndReturn(func(_, _, ip, _, _, _ string, _ bool, _, _ string, _ bool, _ *ovs.DHCPOptionsUUIDs, _ string) error {
					created = ip
					return nil
				})

			_, err = c.reconcileAllocateSubnets(pod, []*fabricNet{{Type: providerTypeOriginal, ProviderName: util.OvnProvider, Subnet: subnet, IsDefault: true}})
			require.NoError(t, err)

			assertPodEvent(t, c, "Warning AddressHeldByOtherPort", taken, otherPort)
			require.NotEmpty(t, created)
			require.NotEqual(t, taken, created, "the pod got the address that another port holds")

			ipCR, err := c.config.FabricClient.FabricV1().IPs().Get(context.Background(), portName, metav1.GetOptions{})
			require.NoError(t, err)
			require.Equal(t, created, ipCR.Spec.IPAddress)

			holder, held := c.ipam.IsIPAssignedToOtherPod(taken, subnet.Name, "default/test-pod")
			require.True(t, held, "the IPAM records the address for its owner")
			require.Equal(t, "default/other-pod", holder)
		})
	}
}

// TestAcquireUnownedAddressRefusesHeldStaticAddress checks that a pod that
// asks for an address held by another pod is refused instead of getting the
// address twice.
func TestAcquireUnownedAddressRefusesHeldStaticAddress(t *testing.T) {
	pod, subnet := podEventFixture()
	pod.Annotations[util.IPAddressAnnotation] = "10.0.0.20"
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Pods:    []*corev1.Pod{pod},
		Subnets: []*fabricv1.Subnet{subnet},
		IPs:     []*fabricv1.IP{ipObject("other-pod", subnet.Name, "10.0.0.20", "00:00:00:00:00:20")},
	})
	require.NoError(t, err)
	c := fc.fakeController
	require.NoError(t, c.ipam.AddOrUpdateSubnet(subnet.Name, subnet.Spec.CIDRBlock, subnet.Spec.Gateway, nil))
	expectNoPortHoldsAddress(fc)

	_, _, _, _, err = c.acquireUnownedAddress(pod, &fabricNet{Type: providerTypeOriginal, ProviderName: util.OvnProvider, Subnet: subnet, IsDefault: true})
	require.Error(t, err)

	holder, held := c.ipam.IsIPAssignedToOtherPod("10.0.0.20", subnet.Name, "default/test-pod")
	require.True(t, held)
	require.Equal(t, "default/other-pod", holder)
	for _, address := range c.ipam.GetPodAddress("default/test-pod") {
		require.NotEqual(t, "10.0.0.20", address.IP, "the refused address stays with its owner")
	}
}
