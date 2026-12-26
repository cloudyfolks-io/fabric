package subnet

import (
	"net/netip"

	"sigs.k8s.io/controller-runtime/pkg/manager"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/feature/rangepolicy"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/ovs"
)

// Libraries are the libraries of other packages, for the tests to stand in for.
type Libraries struct {
	CheckRange      func(netip.Prefix, rangepolicy.Policy, []rangepolicy.Named) *netapi.Refusal
	SyncIsolation   func(ovs.NbClient, netapi.Owner, string, []netip.Addr, netv1.IsolationExceptions) error
	DeleteIsolation func(ovs.NbClient, netapi.Owner, string) error
	ConfigureIPv6   func(*fabricv1.SubnetSpec) error
}

// SetupWith is Setup with these libraries.
func SetupWith(l Libraries) func(manager.Manager, *netapi.Deps) error {
	return func(mgr manager.Manager, d *netapi.Deps) error {
		return setup(mgr, d, libraries{
			checkRange:      l.CheckRange,
			syncIsolation:   l.SyncIsolation,
			deleteIsolation: l.DeleteIsolation,
			configureIPv6:   l.ConfigureIPv6,
		})
	}
}
