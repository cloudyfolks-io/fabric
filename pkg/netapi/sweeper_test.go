package netapi_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/ovs"
)

func TestRegisterSweeper(t *testing.T) {
	ran := ""
	sweeper := func(name string) netapi.Sweeper {
		return func(context.Context, ovs.NbClient, func(netapi.Owner) bool) error {
			ran = name
			return nil
		}
	}
	netapi.RegisterSweeper("test-writer", sweeper("first"))
	netapi.RegisterSweeper("test-writer", sweeper("second"))

	require.NoError(t, netapi.Sweepers()["test-writer"](context.Background(), nil, nil))
	require.Equal(t, "second", ran)
}
