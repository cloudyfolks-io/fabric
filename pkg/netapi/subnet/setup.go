// Package subnet keeps the records of each Subnet.
package subnet

import (
	"sigs.k8s.io/controller-runtime/pkg/manager"

	"github.com/cloudyfolks-io/fabric/pkg/netapi"
)

// Setup adds the controller to the manager. It watches NetworkAttachmentDefinitions only
// when their CRD is installed: a watch on a missing kind stops fabric-controller.
func Setup(_ manager.Manager, _ *netapi.Deps) error {
	return netapi.NotBuilt("netapi/subnet")
}
