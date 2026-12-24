package controller

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

func dualSubnet() *fabricv1.Subnet {
	return &fabricv1.Subnet{
		ObjectMeta: metav1.ObjectMeta{Name: "public"},
		Spec:       fabricv1.SubnetSpec{CIDRBlock: "192.0.2.0/24,fd00::/120", Gateway: "192.0.2.1,fd00::1", Protocol: fabricv1.ProtocolDual},
	}
}

func TestInitIPAM_RestoresBothFamiliesOfOvnEip(t *testing.T) {
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Subnets: []*fabricv1.Subnet{dualSubnet()},
		OvnEips: []*fabricv1.OvnEip{{
			ObjectMeta: metav1.ObjectMeta{Name: "eip"},
			Spec:       fabricv1.OvnEipSpec{ExternalSubnet: "public"},
			Status:     fabricv1.OvnEipStatus{V4Ip: "192.0.2.10", V6Ip: "fd00::10", MacAddress: "00:00:00:00:00:10"},
		}},
	})
	require.NoError(t, err)
	c := fc.fakeController

	fc.mockOvnClient.EXPECT().ListLogicalRouterPorts(gomock.Nil(), gomock.Any()).Return(nil, nil)
	require.NoError(t, c.InitIPAM())

	addresses := c.ipam.GetPodAddress("eip")
	ips := make([]string, 0, len(addresses))
	for _, address := range addresses {
		ips = append(ips, address.IP)
	}
	require.ElementsMatch(t, []string{"192.0.2.10", "fd00::10"}, ips)
}

func TestReleaseVip_ReservesBothFamilies(t *testing.T) {
	fc, err := newFakeControllerWithOptions(t, nil)
	require.NoError(t, err)
	c := fc.fakeController
	require.NoError(t, c.ipam.AddOrUpdateSubnet("public", "192.0.2.0/24,fd00::/120", "192.0.2.1,fd00::1", nil))
	vip := &fabricv1.Vip{
		ObjectMeta: metav1.ObjectMeta{Name: "vip", Labels: map[string]string{util.IPReservedLabel: "pod.default"}},
		Spec:       fabricv1.VipSpec{Subnet: "public"},
		Status:     fabricv1.VipStatus{V4ip: "192.0.2.20", V6ip: "fd00::20", Mac: "00:00:00:00:00:20"},
	}
	_, err = c.config.FabricClient.FabricV1().Vips().Create(t.Context(), vip, metav1.CreateOptions{})
	require.NoError(t, err)
	require.Eventually(t, func() bool { _, err := c.virtualIpsLister.Get("vip"); return err == nil }, time.Second, 10*time.Millisecond)

	require.NoError(t, c.releaseVip("vip"))

	addresses := c.ipam.GetPodAddress("vip")
	ips := make([]string, 0, len(addresses))
	for _, address := range addresses {
		ips = append(ips, address.IP)
	}
	require.ElementsMatch(t, []string{"192.0.2.20", "fd00::20"}, ips)
}
