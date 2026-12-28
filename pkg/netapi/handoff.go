package netapi

import (
	"fmt"
	"net/netip"
	"slices"
	"strings"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/handoff/route"
	"github.com/cloudyfolks-io/fabric/pkg/ovs"
)

// PublicHandoff resolves a public claim to the isolated gateway leg of an
// opted-in VPC. The pool and its BGPTransitRef remain intact for IPAM and
// reversal. Only an unselected router may use normal carrier resolution.
func PublicHandoff(nb ovs.NbClient, router string, pool, carrier *netv1.ExternalNetwork) (string, error) {
	target, selected := route.For(router)
	if !selected {
		return "", nil
	}
	if !HandoffPool(target, pool, carrier) {
		return "", fmt.Errorf("pool %s does not match the public handoff of %s", pool.Name, router)
	}
	if err := HandoffReady(nb, router, target); err != nil {
		return "", err
	}
	return target.Transit, nil
}

// HandoffPool checks the same explicit IPAM-to-carrier binding in the
// router planner and every public address writer.
func HandoffPool(target route.Target, pool, carrier *netv1.ExternalNetwork) bool {
	return target.Previous != "" && target.Transit != "" && target.Previous != target.Transit &&
		pool.Spec.Announce == netv1.AnnounceBGP && pool.Spec.BGPTransitRef != nil &&
		pool.Spec.BGPTransitRef.Name == carrier.Name && carrier.Status.OVNName == target.Previous &&
		carrier.Spec.Purpose == netv1.PurposeTransit && pool.DeletionTimestamp.IsZero() && carrier.DeletionTimestamp.IsZero()
}

// HandoffReady checks OVN itself. An old port can still be forwarding after
// the controller writes the new Vpc spec, or the new one can still be absent.
func HandoffReady(nb ovs.NbClient, router string, target route.Target) error {
	old, err := nb.GetLogicalRouterPort(router+"-"+target.Previous, true)
	if err != nil {
		return err
	}
	if old != nil {
		return fmt.Errorf("waiting for removal of port %s", old.Name)
	}
	lr, err := nb.GetLogicalRouter(router, true)
	if err != nil {
		return err
	}
	name := router + "-" + target.Transit
	port, err := nb.GetLogicalRouterPort(name, true)
	if err != nil {
		return err
	}
	if lr == nil || port == nil || port.UUID == "" || !slices.Contains(lr.Ports, port.UUID) ||
		len(port.Networks) != 1 || (port.Enabled != nil && !*port.Enabled) || port.Peer != nil ||
		strings.EqualFold(lr.Options["dynamic-routing"], "true") || strings.EqualFold(port.Options["dynamic-routing"], "true") {
		return fmt.Errorf("waiting for isolated router port %s", name)
	}
	prefix, err := netip.ParsePrefix(port.Networks[0])
	hop, hopErr := netip.ParseAddr(target.NextHop)
	if err != nil || hopErr != nil || !hop.Is4() || !prefix.Contains(hop) || prefix.Addr() == hop {
		return fmt.Errorf("router port %s cannot use handoff next hop %s", name, target.NextHop)
	}
	return nil
}
