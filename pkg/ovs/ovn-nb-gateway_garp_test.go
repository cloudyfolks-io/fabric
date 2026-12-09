package ovs

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/cloudyfolks-io/fabric/pkg/util"
)

func TestGatewayGarpOptions(t *testing.T) {
	ours := map[string]string{"router-port": "lrp", NatAddressesOption: NatAddressesRouter, ExcludeLBVipsFromGarpOption: "true"}
	pool := map[string]string{"router-port": "lrp", NatAddressesOption: NatAddressesRouter}
	explicit := map[string]string{"router-port": "lrp", NatAddressesOption: "00:00:00:00:00:01 192.0.2.10"}

	tests := []struct {
		name     string
		options  map[string]string
		announce bool
		want     map[string]string
		changed  bool
	}{
		{"announce on a port without the setting", map[string]string{"router-port": "lrp"}, true, ours, true},
		{"announce on a port without options", nil, true, map[string]string{NatAddressesOption: NatAddressesRouter, ExcludeLBVipsFromGarpOption: "true"}, true},
		{"announce keeps our setting", ours, true, ours, false},
		{"announce keeps a LoadBalancerPool setting with load balancer addresses", pool, true, pool, false},
		{"announce keeps an explicit address list", explicit, true, explicit, false},
		{"stop removes our setting only", ours, false, map[string]string{"router-port": "lrp"}, true},
		{"stop keeps a LoadBalancerPool setting", pool, false, pool, false},
		{"stop keeps an explicit address list", explicit, false, explicit, false},
		{"stop on a port without the setting", map[string]string{"router-port": "lrp"}, false, map[string]string{"router-port": "lrp"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before := make(map[string]string, len(tt.options))
			for k, v := range tt.options {
				before[k] = v
			}
			got, changed := gatewayGarpOptions(tt.options, tt.announce)
			require.Equal(t, tt.changed, changed)
			require.Equal(t, tt.want, got)
			if tt.options != nil {
				require.Equal(t, before, tt.options, "the input map must not be modified")
			}
		})
	}
}

func (suite *OvnClientTestSuite) testSetGatewayLogicalSwitchPortGarp() {
	t := suite.T()
	t.Parallel()

	nbClient := suite.ovnNBClient

	lsName := "test-gw-garp-ls"
	lrName := "test-gw-garp-lr"
	lspName := fmt.Sprintf("%s-%s", lsName, lrName)
	lrpName := fmt.Sprintf("%s-%s", lrName, lsName)

	require.NoError(t, nbClient.CreateLogicalRouter(lrName))
	require.NoError(t, nbClient.CreateBareLogicalSwitch(lsName))
	require.NoError(t, nbClient.CreateLogicalPatchPort(lsName, lrName, lspName, lrpName, "192.0.2.3/24", util.GenerateMac()))

	options := func() map[string]string {
		lsp, err := nbClient.GetLogicalSwitchPort(lspName, false)
		require.NoError(t, err)
		return lsp.Options
	}

	t.Run("a port created by v1.2.7 has no announcement", func(t *testing.T) {
		require.Equal(t, map[string]string{"router-port": lrpName}, options())
	})

	t.Run("announce sets nat-addresses without load balancer addresses", func(t *testing.T) {
		require.NoError(t, nbClient.SetGatewayLogicalSwitchPortGarp(lspName, true))
		require.Equal(t, map[string]string{
			"router-port":               lrpName,
			NatAddressesOption:          NatAddressesRouter,
			ExcludeLBVipsFromGarpOption: "true",
		}, options())
		require.NoError(t, nbClient.SetGatewayLogicalSwitchPortGarp(lspName, true), "a second sync is a no-op")
	})

	t.Run("a LoadBalancerPool in l2 mode takes over and announces its addresses", func(t *testing.T) {
		require.NoError(t, nbClient.SetLogicalSwitchPortNatAddresses(lspName, NatAddressesRouter))
		require.Equal(t, map[string]string{"router-port": lrpName, NatAddressesOption: NatAddressesRouter}, options())
	})

	t.Run("the pool setting survives both announce and stop", func(t *testing.T) {
		require.NoError(t, nbClient.SetGatewayLogicalSwitchPortGarp(lspName, true))
		require.NoError(t, nbClient.SetGatewayLogicalSwitchPortGarp(lspName, false))
		require.Equal(t, map[string]string{"router-port": lrpName, NatAddressesOption: NatAddressesRouter}, options())
	})

	t.Run("stop removes only our own setting", func(t *testing.T) {
		require.NoError(t, nbClient.SetLogicalSwitchPortNatAddresses(lspName, ""))
		require.NoError(t, nbClient.SetGatewayLogicalSwitchPortGarp(lspName, true))
		require.NoError(t, nbClient.SetGatewayLogicalSwitchPortGarp(lspName, false))
		require.Equal(t, map[string]string{"router-port": lrpName}, options())
	})

	t.Run("a port that does not exist yet is not an error", func(t *testing.T) {
		require.NoError(t, nbClient.SetGatewayLogicalSwitchPortGarp("test-gw-garp-missing", true))
	})
}
