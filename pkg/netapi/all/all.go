// Package all lists the controllers of the public network API. They share one manager, so
// each names its controllers after its package: two of one name stop fabric-controller.
// A watch on a kind that is not installed or not permitted stops it too. The gateway is
// not here: cmd/gateway runs it as a process of its own.
package all

import (
	"errors"
	"fmt"

	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/bgpconfiguration"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/dnszone"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/egressgateway"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/elasticip"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/externalnetwork"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/internetgateway"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/ipallocation"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/ippool"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/loadbalancer"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/network"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/networkpeering"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/privateip"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/providernetwork"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/publicipv6"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/securitygroup"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/sharedservices"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/subnet"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/sweep"
)

type controller struct {
	name  string
	setup func(manager.Manager, *netapi.Deps) error
}

var controllers = []controller{
	{"bgpconfiguration", bgpconfiguration.Setup},
	{"dnszone", dnszone.Setup},
	{"egressgateway", egressgateway.Setup},
	{"elasticip", elasticip.Setup},
	{"externalnetwork", externalnetwork.Setup},
	{"internetgateway", internetgateway.Setup},
	{"ipallocation", ipallocation.Setup},
	{"ippool", ippool.Setup},
	{"loadbalancer", loadbalancer.Setup},
	{"network", network.Setup},
	{"networkpeering", networkpeering.Setup},
	{"privateip", privateip.Setup},
	{"providernetwork", providernetwork.Setup},
	{"publicipv6", publicipv6.Setup},
	{"securitygroup", securitygroup.Setup},
	{"sharedservices", sharedservices.Setup},
	{"subnet", subnet.Setup},
	{"sweep", sweep.Setup},
}

// Setup adds every controller that is built to the manager and returns how many it added.
func Setup(mgr manager.Manager, d *netapi.Deps) (int, error) {
	return setup(controllers, mgr, d)
}

func setup(controllers []controller, mgr manager.Manager, d *netapi.Deps) (int, error) {
	added := 0
	for _, c := range controllers {
		err := c.setup(mgr, d)
		switch {
		case errors.Is(err, netapi.ErrNotBuilt):
			klog.V(3).Info(err)
		case err != nil:
			return added, fmt.Errorf("set up controller %s: %w", c.name, err)
		default:
			added++
		}
	}
	return added, nil
}
