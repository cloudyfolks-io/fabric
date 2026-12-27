// Package loadbalancer programs each LoadBalancer.
package loadbalancer

import (
	"sigs.k8s.io/controller-runtime/pkg/manager"

	"github.com/cloudyfolks-io/fabric/pkg/netapi"
)

// Setup adds the controller to the manager.
func Setup(mgr manager.Manager, d *netapi.Deps) error {
	return add(mgr, d, parts{targets: resolveTargets, internal: internalFrontend, release: releaseInternal, watch: watchTargets(mgr.GetClient())})
}
