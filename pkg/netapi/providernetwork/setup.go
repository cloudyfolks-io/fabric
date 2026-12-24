// Package providernetwork keeps the record of each ProviderNetwork.
package providernetwork

import (
	"sigs.k8s.io/controller-runtime/pkg/manager"

	"github.com/cloudyfolks-io/fabric/pkg/netapi"
)

// Setup adds the controller to the manager.
func Setup(_ manager.Manager, _ *netapi.Deps) error {
	return netapi.NotBuilt("netapi/providernetwork")
}
