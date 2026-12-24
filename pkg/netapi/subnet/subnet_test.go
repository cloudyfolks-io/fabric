package subnet_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/netapitest"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/subnet"
)

func TestMain(m *testing.M) { netapitest.Main(m) }

// An example of a controller test. The piece that builds the controller replaces the
// last line with:
//
//	api.Run(t, f.Deps, subnet.Setup)
//	api.Eventually(t, s, func() bool { return s.Status.OVNName != "" })
//	ls, err := f.OVN.GetLogicalSwitch(s.Status.OVNName, false)
func TestSubnet(t *testing.T) {
	api := netapitest.Start(t)
	ns := api.Namespace(t)
	f := netapitest.NewDeps(t)
	n, s := netapitest.Network(ns, "n", "10.0.0.0/16"), netapitest.Subnet(ns, "s", "n", "10.0.1.0/24")
	api.Create(t, n, s)

	require.ErrorIs(t, subnet.Setup(nil, f.Deps), netapi.ErrNotBuilt)
}
