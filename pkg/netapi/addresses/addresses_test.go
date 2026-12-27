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
	a := New(i, Replaces(func(holder string) bool { return holder == "eip-web" }, nil,
		inStatus("ElasticIP/a/web", "203.0.113.3"), inStatus("ElasticIP/a/pod", "203.0.113.4")))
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

func TestClaimSharedKeepsBothFamiliesUntilTheLastRelease(t *testing.T) {
	i := ipam.NewIPAM()
	require.NoError(t, i.AddOrUpdateSubnet(pool, "203.0.113.0/29,2001:db8::/125", "203.0.113.1,2001:db8::1", nil))
	a := New(i)
	first := netapi.Claim{Pool: pool, Key: "Service/default/a/first", Addresses: []string{"203.0.113.3", "2001:db8::3"}}
	next := netapi.Claim{Pool: pool, Key: "Service/default/b/next", Addresses: first.Addresses}
	other := netapi.Claim{Pool: pool, Key: "ElasticIP/default/other", Addresses: first.Addresses}
	_, err := a.Claim(t.Context(), first)
	require.NoError(t, err)
	holders := []string{"Service/default/c/other", first.Key}
	require.Equal(t, netv1.ReasonAddressInUse, refusal(t, a.ClaimShared([]string{"Service/default/a/other-uid"}, next)))
	require.Error(t, a.ClaimShared(holders, netapi.Claim{Pool: pool, Key: next.Key}))
	for _, invalid := range [][]string{nil, {first.Key, ""}, {first.Key, next.Key}, {other.Key}, {first.Key + "/next"}} {
		require.Error(t, a.ClaimShared(invalid, next))
	}
	require.Error(t, a.ClaimShared(holders, other))
	require.NoError(t, a.ClaimShared(holders, next))
	for _, ip := range first.Addresses {
		holders, exists := i.IsIPAssignedToOtherPod(ip, pool, other.Key)
		require.True(t, exists)
		require.Equal(t, first.Key+","+next.Key, holders)
	}
	// A failed status write may retry before or after the donor disappeared.
	require.NoError(t, a.ClaimShared(holders, next))
	a.Release(pool, first.Key)
	require.NoError(t, a.ClaimShared(holders, next))
	for _, ip := range first.Addresses {
		holder, exists := i.IsIPAssignedToOtherPod(ip, pool, other.Key)
		require.True(t, exists)
		require.Equal(t, next.Key, holder)
	}
	_, err = a.Claim(t.Context(), other)
	require.Equal(t, netv1.ReasonAddressInUse, refusal(t, err))
	a.Release(pool, next.Key)
	_, err = a.Claim(t.Context(), other)
	require.NoError(t, err)
}

func TestReservationsByExactServiceKeyAndPool(t *testing.T) {
	const key, replacement = "Service/default/web/old", "Service/default/web/new"
	i := newIPAM(t)
	require.NoError(t, i.AddOrUpdateSubnet("dual", "198.51.100.0/29,2001:db8::/125", "198.51.100.1,2001:db8::1", nil))
	a := New(i)
	for _, claim := range []netapi.Claim{
		{Pool: pool, Key: key, Addresses: []string{"203.0.113.2"}},
		{Pool: "dual", Key: key, Addresses: []string{"198.51.100.3", "2001:db8::3"}},
		{Pool: pool, Key: key + "/next", Addresses: []string{"203.0.113.4"}},
		{Pool: pool, Key: replacement, Addresses: []string{"203.0.113.5"}},
	} {
		_, err := a.Claim(t.Context(), claim)
		require.NoError(t, err)
	}
	held := a.Reservations(key)
	require.Equal(t, map[string][]string{
		pool:   {"203.0.113.2"},
		"dual": {"198.51.100.3", "2001:db8::3"},
	}, held)
	held[pool][0] = "203.0.113.6"
	require.Equal(t, []string{"203.0.113.2"}, a.Reservations(key)[pool])
	a.Release(pool, key)
	a.Release("dual", key)
	require.Empty(t, a.Reservations(key))
	require.Equal(t, []string{"203.0.113.4"}, a.Reservations(key + "/next")[pool])
	require.Equal(t, []string{"203.0.113.5"}, a.Reservations(replacement)[pool])
}

// inStatus is a restorer for one object that holds one address in its status.
func inStatus(key, address string) netapi.Restorer {
	return func(context.Context, client.Reader) ([]netapi.Claim, error) {
		return []netapi.Claim{{Pool: pool, Key: key, Addresses: []string{address}}}, nil
	}
}

// replacedEip holds 203.0.113.3 as an OvnEip of the code before the public objects.
func replacedEip(t *testing.T) *ipam.IPAM {
	t.Helper()
	i := newIPAM(t)
	mac := "00:00:5e:00:53:01"
	_, _, _, err := i.GetStaticAddress("eip-web", "eip-web", "203.0.113.3", &mac, pool, true)
	require.NoError(t, err)
	return i
}

func isEip(holder string) bool { return holder == "eip-web" }

func TestClaimSharesOnlyWithTheObjectWhoseStatusHoldsTheAddress(t *testing.T) {
	a := New(replacedEip(t), Replaces(isEip, nil, inStatus("ElasticIP/a/web", "203.0.113.3")))
	ctx := context.Background()

	// The spec of a tenant names the address of somebody else.
	_, err := a.Claim(ctx, netapi.Claim{Pool: pool, Key: "ElasticIP/b/web", Addresses: []string{"203.0.113.3"}})
	require.Equal(t, netv1.ReasonAddressInUse, refusal(t, err))

	_, err = a.Claim(ctx, netapi.Claim{Pool: pool, Key: "ElasticIP/a/web", Addresses: []string{"203.0.113.3"}})
	require.NoError(t, err)
}

func TestClaimDoesNotShareWhenTheStatusCannotBeRead(t *testing.T) {
	failing := func(context.Context, client.Reader) ([]netapi.Claim, error) { return nil, errors.New("no API") }
	a := New(replacedEip(t), Replaces(isEip, nil, failing))

	_, err := a.Claim(context.Background(), netapi.Claim{Pool: pool, Key: "ElasticIP/a/web", Addresses: []string{"203.0.113.3"}})
	require.ErrorContains(t, err, "no API")
}

func TestRestoreSharesWithAReplacedObject(t *testing.T) {
	i := replacedEip(t)
	a := New(i, Replaces(isEip, nil))
	require.NoError(t, Restore(context.Background(), nil, a, []netapi.Restorer{inStatus("ElasticIP/a/web", "203.0.113.3")}))

	i.ReleaseAddressByPod("eip-web", pool)
	require.True(t, i.ContainAddress("203.0.113.3"))
}

func TestReleaseOfASharedClaimForgetsItsKey(t *testing.T) {
	i := replacedEip(t)
	a := New(i, Replaces(isEip, nil, inStatus("ElasticIP/a/web", "203.0.113.3")))
	ctx := context.Background()
	_, err := a.Claim(ctx, netapi.Claim{Pool: pool, Key: "ElasticIP/a/web", Addresses: []string{"203.0.113.3"}})
	require.NoError(t, err)
	a.Release(pool, "ElasticIP/a/web")

	// The object comes again under the same name, without an address.
	got, err := a.Claim(ctx, netapi.Claim{Pool: pool, Key: "ElasticIP/a/web"})
	require.NoError(t, err)
	require.NotEqual(t, []string{"203.0.113.3"}, got.Addresses)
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
