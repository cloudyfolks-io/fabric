// Package ipallocation shows the addresses of workloads as IPAllocations.
package ipallocation

import (
	"sigs.k8s.io/controller-runtime/pkg/manager"

	"github.com/cloudyfolks-io/fabric/pkg/netapi"
)

// Setup adds the controller to the manager.
func Setup(_ manager.Manager, _ *netapi.Deps) error {
	return netapi.NotBuilt("netapi/ipallocation")
}
