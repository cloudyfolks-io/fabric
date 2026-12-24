package addresses

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/ipam"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
)

const pool = "public"

func newIPAM(t *testing.T) *ipam.IPAM {
	t.Helper()
	i := ipam.NewIPAM()
	require.NoError(t, i.AddOrUpdateSubnet(pool, "203.0.113.0/29", "203.0.113.1", nil))
	return i
}

func refusal(t *testing.T, err error) string {
	t.Helper()
	var r *netapi.Refusal
	require.True(t, errors.As(err, &r), "want a refusal, got %v", err)
	return r.Reason
}

func TestClaimKeepsWhatItAllocated(t *testing.T) {
	a := New(newIPAM(t))
	ctx := context.Background()

	first, err := a.Claim(ctx, netapi.Claim{Pool: pool, Key: "ElasticIP/a/one"})
	require.NoError(t, err)
	require.Len(t, first.Addresses, 1)
	require.NotEmpty(t, first.MAC)

	again, err := a.Claim(ctx, netapi.Claim{Pool: pool, Key: "ElasticIP/a/one"})
	require.NoError(t, err)
	require.Equal(t, first, again)

	other, err := a.Claim(ctx, netapi.Claim{Pool: pool, Key: "ElasticIP/a/two"})
	require.NoError(t, err)
	require.NotEqual(t, first.Addresses, other.Addresses)
}

func TestClaimRefusals(t *testing.T) {
	i := newIPAM(t)
	a := New(i)
	ctx := context.Background()
	_, err := a.Claim(ctx, netapi.Claim{Pool: pool, Key: "ElasticIP/a/one", Addresses: []string{"203.0.113.3"}})
	require.NoError(t, err)

	_, err = a.Claim(ctx, netapi.Claim{Pool: pool, Key: "ElasticIP/a/two", Addresses: []string{"203.0.113.3"}})
	require.Equal(t, netv1.ReasonAddressInUse, refusal(t, err))
	_, err = a.Claim(ctx, netapi.Claim{Pool: pool, Key: "ElasticIP/a/two", Addresses: []string{"198.51.100.3"}})
	require.Equal(t, netv1.ReasonInvalid, refusal(t, err))
	_, err = a.Claim(ctx, netapi.Claim{Pool: "gone", Key: "ElasticIP/a/two"})
	require.ErrorIs(t, err, ipam.ErrNoSubnet)

	a.Release(pool, "ElasticIP/a/one")
	_, err = a.Claim(ctx, netapi.Claim{Pool: pool, Key: "ElasticIP/a/two", Addresses: []string{"203.0.113.3"}})
	require.NoError(t, err)
}

func TestClaimSharesTheAddressOfAReplacedObject(t *testing.T) {
	i := newIPAM(t)
	mac := "00:00:5e:00:53:01"
	_, _, _, err := i.GetStaticAddress("eip-web", "eip-web", "203.0.113.3", &mac, pool, true)
	require.NoError(t, err)
	_, _, _, err = i.GetStaticAddress("tenant/pod", "pod.tenant", "203.0.113.4", nil, pool, true)
	require.NoError(t, err)
	a := New(i, Replaces(func(holder string) bool { return holder == "eip-web" }))
	ctx := context.Background()

	got, err := a.Claim(ctx, netapi.Claim{Pool: pool, Key: "ElasticIP/a/web", Addresses: []string{"203.0.113.3"}, MAC: mac})
	require.NoError(t, err)
	require.Equal(t, []string{"203.0.113.3"}, got.Addresses)
	require.Equal(t, mac, got.MAC)

	_, err = a.Claim(ctx, netapi.Claim{Pool: pool, Key: "ElasticIP/a/pod", Addresses: []string{"203.0.113.4"}})
	require.Equal(t, netv1.ReasonAddressInUse, refusal(t, err))

	// The old object goes: the address stays with the public one.
	i.ReleaseAddressByPod("eip-web", pool)
	_, err = a.Claim(ctx, netapi.Claim{Pool: pool, Key: "ElasticIP/a/two", Addresses: []string{"203.0.113.3"}})
	require.Equal(t, netv1.ReasonAddressInUse, refusal(t, err))
}

func TestRestoreGoesOnAfterARefusedClaim(t *testing.T) {
	a := New(newIPAM(t))
	ctx := context.Background()
	restorer := func(context.Context, client.Reader) ([]netapi.Claim, error) {
		return []netapi.Claim{
			{Pool: pool, Key: "ElasticIP/a/one", Addresses: []string{"203.0.113.3"}},
			{Pool: pool, Key: "ElasticIP/a/two", Addresses: []string{"203.0.113.3"}},
			{Pool: "gone", Key: "ElasticIP/a/three", Addresses: []string{"203.0.113.4"}},
			{Pool: pool, Key: "ElasticIP/a/four", Addresses: []string{"203.0.113.5"}},
		}, nil
	}
	require.NoError(t, Restore(ctx, nil, a, []netapi.Restorer{restorer}))

	_, err := a.Claim(ctx, netapi.Claim{Pool: pool, Key: "ElasticIP/a/five", Addresses: []string{"203.0.113.5"}})
	require.Equal(t, netv1.ReasonAddressInUse, refusal(t, err))

	failing := func(context.Context, client.Reader) ([]netapi.Claim, error) { return nil, errors.New("no API") }
	require.ErrorContains(t, Restore(ctx, nil, a, []netapi.Restorer{failing}), "no API")
}
