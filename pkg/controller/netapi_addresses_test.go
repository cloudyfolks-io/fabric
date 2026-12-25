package controller

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/addresses"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

func TestNetworkAddressesNeverTakeOverAPortEip(t *testing.T) {
	eip := func(name, usage string) *fabricv1.OvnEip {
		return &fabricv1.OvnEip{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: fabricv1.OvnEipSpec{Type: usage}}
	}
	fake, err := newFakeControllerWithOptions(t, &FakeControllerOptions{OvnEips: []*fabricv1.OvnEip{
		eip("nat", util.OvnEipTypeNAT), eip("lrp", util.OvnEipTypeLRP), eip("lsp", util.OvnEipTypeLSP),
	}})
	require.NoError(t, err)
	c := fake.fakeController
	require.NoError(t, c.ipam.AddOrUpdateSubnet("public", "203.0.113.0/29", "203.0.113.1", nil))

	for name, address := range map[string]string{"nat": "203.0.113.2", "lrp": "203.0.113.3", "lsp": "203.0.113.4"} {
		_, _, _, err := c.ipam.GetStaticAddress(name, name, address, nil, "public", true)
		require.NoError(t, err)
		claim := netapi.Claim{Pool: "public", Key: "ElasticIP/a/" + name, Addresses: []string{address}}
		restorer := func(context.Context, client.Reader) ([]netapi.Claim, error) { return []netapi.Claim{claim}, nil }
		require.NoError(t, addresses.Restore(context.Background(), nil, c.networkAddresses(nil), []netapi.Restorer{restorer}))

		_, taken := c.ipam.IsIPAssignedToOtherPod(address, "public", name)
		require.False(t, taken)
		holders, _ := c.ipam.IsIPAssignedToOtherPod(address, "public", "nobody")
		if name == "nat" {
			require.Equal(t, "nat,ElasticIP/a/nat", holders)
		} else {
			require.Equal(t, name, holders)
		}
	}
}
