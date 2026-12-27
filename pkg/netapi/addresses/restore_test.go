package addresses_test

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/addresses"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/netapitest"
)

func TestRestore(t *testing.T) {
	claims := func(claims ...netapi.Claim) netapi.Restorer {
		return func(context.Context, client.Reader) ([]netapi.Claim, error) { return claims, nil }
	}
	fake := &netapitest.Addresses{}
	restorers := []netapi.Restorer{
		claims(
			netapi.Claim{Pool: "p", Key: "ElasticIP/a/first", Addresses: []string{"192.0.2.1"}},
			netapi.Claim{Pool: "p", Key: "ElasticIP/a/clash", Addresses: []string{"192.0.2.1"}},
			netapi.Claim{Pool: "p", Key: "ElasticIP/a/next", Addresses: []string{"192.0.2.2"}},
		),
		claims(netapi.Claim{Pool: "p", Key: "PrivateIP/a/other", Addresses: []string{"192.0.2.3"}}),
	}

	require.NoError(t, addresses.Restore(context.Background(), nil, fake, restorers))
	for _, key := range []string{"ElasticIP/a/first", "ElasticIP/a/next", "PrivateIP/a/other"} {
		_, held := fake.Held("p", key)
		require.True(t, held, key)
	}
	_, held := fake.Held("p", "ElasticIP/a/clash")
	require.False(t, held)

	unreadable := errors.New("unreadable")
	err := addresses.Restore(context.Background(), nil, fake, []netapi.Restorer{
		func(context.Context, client.Reader) ([]netapi.Claim, error) { return nil, unreadable },
	})
	require.ErrorIs(t, err, unreadable)
}
