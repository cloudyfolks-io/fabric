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
)

// Only the address of a Vip goes over to a public object: the holder of a router port
// keeps it.
func TestNetworkAddressesTakeOverAVipOnly(t *testing.T) {
	fake, err := newFakeControllerWithOptions(t, nil)
	require.NoError(t, err)
	c := fake.fakeController
	c.config.DynamicClient = vipObjects(t, &fabricv1.Vip{ObjectMeta: metav1.ObjectMeta{Name: "vip"}})
	require.NoError(t, c.ipam.AddOrUpdateSubnet("public", "203.0.113.0/29", "203.0.113.1", nil))

	for name, address := range map[string]string{"vip": "203.0.113.2", "vpc1-public": "203.0.113.3"} {
		_, _, _, err := c.ipam.GetStaticAddress(name, name, address, nil, "public", true)
		require.NoError(t, err)
		claim := netapi.Claim{Pool: "public", Key: "ElasticIP/a/" + name, Addresses: []string{address}}
		restorer := func(context.Context, client.Reader) ([]netapi.Claim, error) { return []netapi.Claim{claim}, nil }
		require.NoError(t, addresses.Restore(context.Background(), nil, c.networkAddresses(nil), []netapi.Restorer{restorer}))

		_, taken := c.ipam.IsIPAssignedToOtherPod(address, "public", name)
		require.False(t, taken)
		holders, _ := c.ipam.IsIPAssignedToOtherPod(address, "public", "nobody")
		if name == "vip" {
			require.Equal(t, "vip,ElasticIP/a/vip", holders)
		} else {
			require.Equal(t, name, holders)
		}
	}
}
