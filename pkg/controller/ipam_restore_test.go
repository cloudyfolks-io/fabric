package controller

import (
	"testing"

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

func TestInitIPAM_RestoresBothFamiliesOfAVip(t *testing.T) {
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Subnets: []*fabricv1.Subnet{dualSubnet()}})
	require.NoError(t, err)
	c := fc.fakeController
	c.config.DynamicClient = vipObjects(t, &fabricv1.Vip{
		ObjectMeta: metav1.ObjectMeta{Name: "vip", Labels: map[string]string{util.IPReservedLabel: "pod.default"}},
		Spec:       fabricv1.VipSpec{Subnet: "public"},
		Status:     fabricv1.VipStatus{V4ip: "192.0.2.20", V6ip: "fd00::20", Mac: "00:00:00:00:00:20"},
	})

	fc.mockOvnClient.EXPECT().ListLogicalRouterPorts(gomock.Nil(), gomock.Any()).Return(nil, nil)
	require.NoError(t, c.InitIPAM())

	require.ElementsMatch(t, []string{"192.0.2.20", "fd00::20"}, heldAddresses(c, "vip"))
}
