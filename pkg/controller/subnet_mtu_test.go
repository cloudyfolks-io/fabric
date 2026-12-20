package controller

import (
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

func mtuNode(name, podMTU string, labels map[string]string) *corev1.Node {
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels, Annotations: map[string]string{}}}
	if podMTU != "" {
		node.Annotations[util.PodMTUAnnotation] = podMTU
	}
	return node
}

// TestSubnetMTUFollowsTheNodes: the DHCP MTU of a subnet without mtu must be
// the MTU that fabric-daemon gives the guest interface (simnet S1-02: guests
// had a virtio MTU of 8900, DHCP offered 1400).
func TestSubnetMTUFollowsTheNodes(t *testing.T) {
	providerLabel := "public.provider-network.cloudyfolks.io/mtu"
	nodes := []*corev1.Node{
		mtuNode("n1", "8900", map[string]string{providerLabel: "9000"}),
		mtuNode("n2", "8950", map[string]string{providerLabel: "9100"}),
		mtuNode("n3", "", nil),
		mtuNode("n4", "garbage", nil),
	}
	vlans := []*fabricv1.Vlan{{ObjectMeta: metav1.ObjectMeta{Name: "vlan100"}, Spec: fabricv1.VlanSpec{ID: 100, Provider: "public"}}}
	fake, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Nodes: nodes, Vlans: vlans})
	require.NoError(t, err)
	c := fake.fakeController
	c.config.NetworkType = util.NetworkTypeGeneve

	overlay := &fabricv1.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "overlay"}, Spec: fabricv1.SubnetSpec{CIDRBlock: "10.0.0.0/24"}}
	mtu, err := c.getSubnetMTU(overlay)
	require.NoError(t, err)
	require.Equal(t, 8900, mtu, "overlay subnet without mtu: lowest pod MTU of the nodes")

	underlay := &fabricv1.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "underlay"}, Spec: fabricv1.SubnetSpec{CIDRBlock: "192.0.2.0/24", Vlan: "vlan100"}}
	mtu, err = c.getSubnetMTU(underlay)
	require.NoError(t, err)
	require.Equal(t, 9000, mtu, "underlay subnet without mtu: lowest provider network MTU of the nodes")

	underlay.Spec.LogicalGateway = true
	mtu, err = c.getSubnetMTU(underlay)
	require.NoError(t, err)
	require.Equal(t, 8900, mtu, "underlay subnet with a logical gateway: pod MTU, as the daemon uses")

	overlay.Spec.Mtu = 1300
	mtu, err = c.getSubnetMTU(overlay)
	require.NoError(t, err)
	require.Equal(t, 1300, mtu, "subnet mtu wins")
}

func TestSubnetMTUWithoutNodeData(t *testing.T) {
	fake, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Nodes: []*corev1.Node{mtuNode("n1", "", nil)}})
	require.NoError(t, err)
	c := fake.fakeController
	c.config.NetworkType = util.NetworkTypeGeneve

	mtu, err := c.getSubnetMTU(&fabricv1.Subnet{Spec: fabricv1.SubnetSpec{CIDRBlock: "10.0.0.0/24"}})
	require.NoError(t, err)
	require.Equal(t, util.DefaultMTU-util.GeneveHeaderLength, mtu)

	mtu, err = c.getSubnetMTU(&fabricv1.Subnet{Spec: fabricv1.SubnetSpec{CIDRBlock: "192.0.2.0/24", Vlan: "missing"}})
	require.NoError(t, err)
	require.Equal(t, util.DefaultMTU, mtu)
}

func TestIPv6RAConfigsWithMTU(t *testing.T) {
	require.Equal(t, "address_mode=dhcpv6_stateful,max_interval=30,mtu=8900", ipv6RAConfigsWithMTU("address_mode=dhcpv6_stateful,max_interval=30", 8900))
	require.Equal(t, "address_mode=slaac,mtu=1400", ipv6RAConfigsWithMTU("address_mode=slaac,mtu=1400", 8900))
	require.Equal(t, "mtu=8900", ipv6RAConfigsWithMTU("", 8900))
	require.Equal(t, "address_mode=slaac", ipv6RAConfigsWithMTU("address_mode=slaac", 0))
}

func TestNodeMTUChanged(t *testing.T) {
	label := "public.provider-network.cloudyfolks.io/mtu"
	a := mtuNode("n1", "8900", map[string]string{label: "9000", "other": "x"})
	require.False(t, nodeMTUChanged(a, a.DeepCopy()))

	b := a.DeepCopy()
	b.Labels["other"] = "y"
	b.Annotations["fabric.cloudyfolks.io/chassis"] = "c"
	require.False(t, nodeMTUChanged(a, b))

	b.Annotations[util.PodMTUAnnotation] = "1400"
	require.True(t, nodeMTUChanged(a, b))

	c := a.DeepCopy()
	c.Labels[label] = "1500"
	require.True(t, nodeMTUChanged(a, c))

	require.True(t, nodeMTUChanged(nil, a))
	require.False(t, nodeMTUChanged(nil, mtuNode("n2", "", nil)))
}
