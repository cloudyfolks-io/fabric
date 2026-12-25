package controller

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/netapitest"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

// claimProbe runs while InitIPAM restores the claims of public objects.
var claimProbe func()

func init() {
	netapi.RegisterRestorer(func(context.Context, ctrlclient.Reader) ([]netapi.Claim, error) {
		if claimProbe != nil {
			claimProbe()
		}
		return nil, nil
	})
}

func TestInitIPAMHoldsServiceEipsAfterTheClaims(t *testing.T) {
	api := netapitest.Start(t)
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Subnets: []*fabricv1.Subnet{{
			ObjectMeta: metav1.ObjectMeta{Name: "pool"},
			Spec:       fabricv1.SubnetSpec{CIDRBlock: "192.0.2.0/24", Gateway: "192.0.2.1", Protocol: fabricv1.ProtocolIPv4},
		}},
		OvnEips: []*fabricv1.OvnEip{{
			ObjectMeta: metav1.ObjectMeta{Name: "lb-uid", Labels: map[string]string{util.LoadBalancerServiceLabel: "default.web"}},
			Spec:       fabricv1.OvnEipSpec{ExternalSubnet: "pool"},
			Status:     fabricv1.OvnEipStatus{V4Ip: "192.0.2.10", MacAddress: "00:00:00:00:00:10"},
		}},
	})
	require.NoError(t, err)
	c := fc.fakeController
	fc.mockOvnClient.EXPECT().ListLogicalRouterPorts(gomock.Nil(), gomock.Any()).Return(nil, nil)
	c.config.KubeRestConfig = api.Config
	probed := false
	claimProbe = func() {
		probed = true
		require.Empty(t, c.ipam.GetPodAddress("lb-uid"), "the eip must not be in the way of the claim of its Service")
	}
	t.Cleanup(func() { claimProbe = nil })

	require.NoError(t, c.InitIPAM())

	require.True(t, probed)
	require.NotEmpty(t, c.ipam.GetPodAddress("lb-uid"))
}
