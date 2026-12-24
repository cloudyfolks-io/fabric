// Package routerports attaches routers to external networks without objects of their own.
package routerports

import (
	"fmt"
	"net/netip"
	"strings"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/ovs"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

// Engine is what the engine has to do for a port of a router on an external Subnet record.
type Engine interface {
	// Lock keeps the Vpc controller away from the router until unlock is called.
	Lock(router string) (unlock func())
	// Allocate claims an address of the subnet for the port. A port that has a claim
	// gets the same again. networks are the addresses with their prefix lengths,
	// separated by a comma.
	Allocate(port, subnet string) (networks, mac string, err error)
	Release(port, subnet string)
	// SetGateways elects the gateway chassis of the port.
	SetGateways(router, port, subnet string) error
	// Recorded says whether the Vpc record of the router has this port itself.
	Recorded(router, subnet string) (bool, error)
}

type routerPorts struct {
	nb     ovs.NbClient
	engine Engine
}

// New returns the RouterPorts over the northbound database.
func New(nb ovs.NbClient, engine Engine) netapi.RouterPorts {
	return routerPorts{nb: nb, engine: engine}
}

func (r routerPorts) EnsureRouter(router string, owner netapi.Owner) error {
	defer r.engine.Lock(router)()
	lr, err := r.nb.GetLogicalRouter(router, true)
	if err != nil {
		return err
	}
	if lr != nil {
		if value, ok := lr.ExternalIDs[netapi.OwnerKey]; ok && value != owner.Value(netapi.WriterRouterPorts) {
			return &netapi.Refusal{Reason: netv1.ReasonConflict, Message: fmt.Sprintf("router %s belongs to %s", router, value)}
		}
		return nil
	}
	if err := r.nb.CreateLogicalRouter(router); err != nil {
		return err
	}
	if lr, err = r.nb.GetLogicalRouter(router, false); err != nil {
		return err
	}
	lr.ExternalIDs[netapi.OwnerKey] = owner.Value(netapi.WriterRouterPorts)
	return r.nb.UpdateLogicalRouter(lr, &lr.ExternalIDs)
}

// DeleteRouter deletes a router that EnsureRouter created for this owner, and leaves
// every other.
func (r routerPorts) DeleteRouter(router string, owner netapi.Owner) error {
	defer r.engine.Lock(router)()
	lr, err := r.nb.GetLogicalRouter(router, true)
	if err != nil || lr == nil || lr.ExternalIDs[netapi.OwnerKey] != owner.Value(netapi.WriterRouterPorts) {
		return err
	}
	ports, err := r.nb.ListLogicalRouterPorts(nil, func(lrp *ovnnb.LogicalRouterPort) bool {
		subnet := lrp.ExternalIDs[util.RouterPortKey]
		return subnet != "" && lrp.Name == router+"-"+subnet
	})
	if err != nil {
		return err
	}
	for _, lrp := range ports {
		if err := r.remove(router, lrp.ExternalIDs[util.RouterPortKey]); err != nil {
			return err
		}
	}
	return r.nb.DeleteLogicalRouter(router)
}

func (r routerPorts) AttachExternal(router, externalNetwork string) (string, []netip.Addr, error) {
	defer r.engine.Lock(router)()
	port := router + "-" + externalNetwork
	lrp, err := r.nb.GetLogicalRouterPort(port, true)
	if err != nil {
		return "", nil, err
	}
	if lrp == nil {
		if lrp, err = r.create(router, externalNetwork); err != nil {
			return "", nil, err
		}
	}
	if err := r.mark(lrp, router, externalNetwork); err != nil {
		return "", nil, err
	}
	if err := r.engine.SetGateways(router, port, externalNetwork); err != nil {
		return "", nil, err
	}
	addresses := make([]netip.Addr, 0, len(lrp.Networks))
	for _, network := range lrp.Networks {
		prefix, err := netip.ParsePrefix(network)
		if err != nil {
			return "", nil, fmt.Errorf("address %q of router port %s: %w", network, port, err)
		}
		addresses = append(addresses, prefix.Addr())
	}
	return port, addresses, nil
}

func (r routerPorts) create(router, subnet string) (*ovnnb.LogicalRouterPort, error) {
	port := router + "-" + subnet
	networks, mac, err := r.engine.Allocate(port, subnet)
	if err != nil {
		return nil, err
	}
	if err := r.nb.CreateLogicalPatchPort(subnet, router, subnet+"-"+router, port, networks, mac); err != nil {
		return nil, err
	}
	return r.nb.GetLogicalRouterPort(port, false)
}

// mark notes on the port that it is of RouterPorts, unless the Vpc record has it.
func (r routerPorts) mark(lrp *ovnnb.LogicalRouterPort, router, subnet string) error {
	if lrp.ExternalIDs[util.RouterPortKey] != "" {
		return nil
	}
	recorded, err := r.engine.Recorded(router, subnet)
	if err != nil || recorded {
		return err
	}
	if lrp.ExternalIDs == nil {
		lrp.ExternalIDs = map[string]string{}
	}
	lrp.ExternalIDs[util.RouterPortKey] = subnet
	return r.nb.UpdateLogicalRouterPort(lrp, &lrp.ExternalIDs)
}

// DetachExternal removes a port that AttachExternal made. A port of the Vpc record stays.
func (r routerPorts) DetachExternal(router, externalNetwork string) error {
	defer r.engine.Lock(router)()
	lrp, err := r.nb.GetLogicalRouterPort(router+"-"+externalNetwork, true)
	if err != nil || lrp == nil || lrp.ExternalIDs[util.RouterPortKey] == "" {
		return err
	}
	recorded, err := r.engine.Recorded(router, externalNetwork)
	if err != nil {
		return err
	}
	if recorded {
		delete(lrp.ExternalIDs, util.RouterPortKey)
		return r.nb.UpdateLogicalRouterPort(lrp, &lrp.ExternalIDs)
	}
	return r.remove(router, externalNetwork)
}

func (r routerPorts) remove(router, subnet string) error {
	port := router + "-" + subnet
	if err := r.nb.RemoveLogicalPatchPort(subnet+"-"+router, port); err != nil {
		return err
	}
	r.engine.Release(port, subnet)
	return nil
}

// Announce has nothing to do for a router with dynamic routing: it redistributes its NAT
// addresses. Without it the switch port announces them with gratuitous ARP.
func (r routerPorts) Announce(router, externalNetwork string, address netip.Addr) error {
	lr, err := r.nb.GetLogicalRouter(router, false)
	if err != nil {
		return err
	}
	port := router + "-" + externalNetwork
	exists, err := r.nb.LogicalRouterPortExists(port)
	if err != nil {
		return err
	}
	if !exists {
		return fmt.Errorf("announce %s: router %s has no port on %s", address, router, externalNetwork)
	}
	if strings.EqualFold(lr.Options["dynamic-routing"], "true") {
		return nil
	}
	return r.nb.SetGatewayLogicalSwitchPortGarp(externalNetwork+"-"+router, true)
}
