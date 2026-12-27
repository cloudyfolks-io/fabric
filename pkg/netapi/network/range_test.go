package network

import (
	"testing"

	"github.com/stretchr/testify/require"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/feature/rangepolicy"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/netapitest"
)

func TestRangeBreachHoldsTenantsToTheAllowedRanges(t *testing.T) {
	r := &reconciler{checkRange: rangepolicy.Check}
	cfg := netapi.DefaultConfig()
	cfg.SubnetAllowedRanges = []string{"10.0.0.0/8"}

	require.Nil(t, r.rangeBreach(netapitest.Network("tenant", "n", "10.1.0.0/16"), cfg, nil))
	breach := r.rangeBreach(netapitest.Network("tenant", "n", "10.1.0.0/16", "128.0.0.0/1"), cfg, nil)
	require.NotNil(t, breach)
	require.Equal(t, netv1.ReasonCIDROutsideAllowed, breach.Reason)
	require.Nil(t, r.rangeBreach(netapitest.Network("kube-system", "n", "128.0.0.0/1"), cfg, nil))
}
