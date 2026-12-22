package controller

import (
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

func TestGcAddressSetDeletesU2OSetsOfADeletedVpc(t *testing.T) {
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Vpcs: []*fabricv1.Vpc{{ObjectMeta: metav1.ObjectMeta{Name: "alive"}}},
	})
	require.NoError(t, err)

	var sets []ovnnb.AddressSet
	for _, vpc := range []string{"alive", "gone"} {
		v4, _ := u2oOverlayCIDRsAddressSetNames(vpc)
		sets = append(sets, ovnnb.AddressSet{Name: v4, ExternalIDs: u2oOverlayCIDRsAddressSetExternalIDs(vpc)})
	}
	v4, v6 := u2oOverlayCIDRsAddressSetNames("gone")
	fc.mockOvnClient.EXPECT().ListAddressSets(map[string]string{"vendor": util.VendorTag}).Return(sets, nil)
	fc.mockOvnClient.EXPECT().DeleteAddressSet(v4, v6).Return(nil)

	require.NoError(t, fc.fakeController.gcAddressSet())
}
