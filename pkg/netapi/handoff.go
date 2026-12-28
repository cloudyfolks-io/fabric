package netapi

import (
	"context"
	"fmt"
	"net/netip"
	"os"
	"slices"
	"strings"

	"k8s.io/utils/keymutex"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/handoff/route"
	"github.com/cloudyfolks-io/fabric/pkg/ovs"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
)

// HandoffTransit validates the operator's carrier. Its ProviderNetwork
// reference can be an alias, so the ExternalNetwork controller verifies the
// resolved provider and tag before writing the underlying VLAN.
func HandoffTransit(name string, carrier *netv1.ExternalNetwork) bool {
	s := &carrier.Spec
	return route.IsTransit(name) && s.Purpose == netv1.PurposeTransit && s.ProviderNetworkRef != nil &&
		route.TransitTag(int(s.VlanID)) &&
		len(s.Gateways) == 1 && s.Gateways[0] == os.Getenv("FABRIC_HANDOFF_NEXT_HOP") &&
		carrier.DeletionTimestamp.IsZero()
}

// HandoffPool requires an explicit BGP attachment to the existing transit.
// The pool itself never acquires a router port.
func HandoffPool(pool, carrier *netv1.ExternalNetwork) bool {
	return pool.Spec.Announce == netv1.AnnounceBGP && pool.Spec.BGPTransitRef != nil &&
		pool.Spec.BGPTransitRef.Name == carrier.Name && pool.DeletionTimestamp.IsZero() &&
		HandoffTransit(carrier.Status.OVNName, carrier)
}

// PublicHandoff verifies the existing router and its CGNAT port directly in
// OVN before binding public NAT or VIP rows to that router.
func PublicHandoff(nb ovs.NbClient, router string, pool, carrier *netv1.ExternalNetwork) (string, error) {
	transit := carrier.Status.OVNName
	if !route.Reserved(transit) {
		return "", nil
	}
	if !HandoffPool(pool, carrier) {
		return "", fmt.Errorf("pool %s does not use the authorized BGP transit", pool.Name)
	}
	lr, err := nb.GetLogicalRouter(router, true)
	if err != nil {
		return "", err
	}
	name := router + "-" + transit
	port, err := nb.GetLogicalRouterPort(name, true)
	if err != nil {
		return "", err
	}
	if lr == nil || port == nil || port.UUID == "" || !slices.Contains(lr.Ports, port.UUID) ||
		len(port.Networks) != 1 || (port.Enabled != nil && !*port.Enabled) || port.Peer != nil ||
		lr.Options["dynamic-routing"] != "true" || lr.Options["dynamic-routing-redistribute-local-only"] != "true" ||
		lr.Options["dynamic-routing-vrf-id"] == "" || port.Options["dynamic-routing-maintain-vrf"] == "true" {
		return "", fmt.Errorf("waiting for dynamic router port %s", name)
	}
	prefix, err := netip.ParsePrefix(port.Networks[0])
	hop, hopErr := netip.ParseAddr(carrier.Spec.Gateways[0])
	if err != nil || hopErr != nil || !hop.Is4() || !prefix.Contains(hop) || prefix.Addr() == hop ||
		!slices.Contains(carrier.Spec.CIDRs, prefix.Masked().String()) {
		return "", fmt.Errorf("router port %s cannot use handoff next hop %s", name, carrier.Spec.Gateways[0])
	}
	return transit, nil
}

var handoffClaims = keymutex.NewHashed(128)

// LockHandoffClaim serializes the ownership check and the write across
// controllers reconciling the same ElasticIP on the active controller.
func LockHandoffClaim(namespace, name string) func() {
	if !route.Enabled() {
		return func() {}
	}
	key := namespace + "/" + name
	handoffClaims.LockKey(key)
	return func() { _ = handoffClaims.UnlockKey(key) }
}

// Legacy OvnDnatRule and OvnSnatRule rows have no public API owner.
// Once adopted, only the matching writer may share an address.
func compatibleHandoffWriter(ids map[string]string, writer, kind string) bool {
	if !Owned(ids) {
		return true
	}
	w, o, err := ParseOwner(ids[OwnerKey])
	return err == nil && w == writer && o.Kind == kind
}

// The listener writers replace their own rows and remove obsolete ones
// in the same OVN transaction. No other owner may move a published VIP.
func movingListener(lb *ovnnb.LoadBalancer, caller Owner) bool {
	if caller.UID == "" {
		return false
	}
	switch caller.Kind {
	case "ElasticIP":
		return lb.ExternalIDs[OwnerKey] == caller.Value(WriterPortForward) &&
			(lb.Protocol == nil || *lb.Protocol == ovnnb.LoadBalancerProtocolTCP || *lb.Protocol == ovnnb.LoadBalancerProtocolUDP || *lb.Protocol == ovnnb.LoadBalancerProtocolSCTP)
	case "LoadBalancer":
		return lb.ExternalIDs[OwnerKey] == caller.Value(WriterProgram)
	}
	return false
}

// CheckHandoffSNAT admits only router-local port forwards beside SNAT.
// An ordinary LoadBalancer would make the edge withdraw the entire /32.
func CheckHandoffSNAT(ctx context.Context, nb ovs.NbClient, router, address string) error {
	return checkHandoffVIPs(ctx, nb, router, address, Owner{}, true)
}

func listHandoffRows(ctx context.Context, nb ovs.NbClient, rows any) error {
	db, ok := nb.(interface {
		List(context.Context, any) error
	})
	if !ok {
		return fmt.Errorf("cannot verify handoff ownership of %T", rows)
	}
	return db.List(ctx, rows)
}

func checkHandoffVIPs(ctx context.Context, nb ovs.NbClient, router, address string, caller Owner, sharingSNAT bool) error {
	lbs, err := nb.ListLoadBalancers(func(lb *ovnnb.LoadBalancer) bool {
		for vip := range lb.Vips {
			if vip == address || strings.HasPrefix(vip, address+":") {
				return true
			}
		}
		return false
	})
	if err != nil || len(lbs) == 0 {
		return err
	}
	routers, err := nb.ListLogicalRouter(false, nil)
	if err != nil {
		return err
	}
	switches, err := nb.ListLogicalSwitch(false, nil)
	if err != nil {
		return err
	}
	var groups []ovnnb.LoadBalancerGroup
	if err := listHandoffRows(ctx, nb, &groups); err != nil {
		return err
	}
	for _, lb := range lbs {
		for key := range lb.ExternalIDs {
			if strings.HasPrefix(key, ovs.LoadBalancerVipOwnerKeyPrefix) {
				return &Refusal{Reason: netv1.ReasonConflict, Message: fmt.Sprintf("VIP %s belongs to a Service", address)}
			}
		}
		if slices.ContainsFunc(groups, func(g ovnnb.LoadBalancerGroup) bool { return slices.Contains(g.LoadBalancer, lb.UUID) }) {
			return &Refusal{Reason: netv1.ReasonConflict, Message: fmt.Sprintf("VIP %s belongs to a load balancer group", address)}
		}
		// The listener writers can move direct router and switch references.
		// Neither writer can remove a group attachment or a Service claim.
		if movingListener(&lb, caller) {
			continue
		}
		if slices.ContainsFunc(switches, func(sw ovnnb.LogicalSwitch) bool { return slices.Contains(sw.LoadBalancer, lb.UUID) }) {
			return &Refusal{Reason: netv1.ReasonConflict, Message: fmt.Sprintf("VIP %s is also attached to a switch", address)}
		}
		for _, lr := range routers {
			if slices.Contains(lr.LoadBalancer, lb.UUID) != (lr.Name == router) {
				return &Refusal{Reason: netv1.ReasonConflict, Message: fmt.Sprintf("VIP %s is not exclusively on router %s", address, router)}
			}
		}
		if !sharingSNAT {
			continue
		}
		for vip := range lb.Vips {
			if vip != address && !strings.HasPrefix(vip, address+":") {
				continue
			}
			ap, err := netip.ParseAddrPort(vip)
			if err != nil || ap.Port() == 0 || ap.String() != vip || !compatibleHandoffWriter(lb.ExternalIDs, WriterPortForward, "ElasticIP") {
				return &Refusal{Reason: netv1.ReasonConflict, Message: fmt.Sprintf("only port forwards can share SNAT address %s", address)}
			}
		}
	}
	return nil
}

// CheckHandoffListener permits only ElasticIP port forwards to share a
// centralized InternetGateway SNAT on the same transit port. Check the
// northbound rows even before Kubernetes publishes the Ready status.
func CheckHandoffListener(ctx context.Context, nb ovs.NbClient, router, transit, address string, caller Owner) error {
	var nats []ovnnb.NAT
	if err := listHandoffRows(ctx, nb, &nats); err != nil {
		return err
	}
	nats = slices.DeleteFunc(nats, func(n ovnnb.NAT) bool { return n.ExternalIP != address })
	if err := checkHandoffVIPs(ctx, nb, router, address, caller, len(nats) > 0); err != nil {
		return err
	}
	if len(nats) == 0 {
		return nil
	}
	if caller.Kind != "ElasticIP" {
		return &Refusal{Reason: netv1.ReasonConflict, Message: fmt.Sprintf("LoadBalancer cannot share NAT address %s", address)}
	}
	port, err := nb.GetLogicalRouterPort(router+"-"+transit, false)
	if err != nil {
		return err
	}
	routers, err := nb.ListLogicalRouter(false, nil)
	if err != nil {
		return err
	}
	for _, n := range nats {
		if n.Type != ovnnb.NATTypeSNAT || n.GatewayPort == nil || *n.GatewayPort != port.UUID ||
			!compatibleHandoffWriter(n.ExternalIDs, WriterProgram, "InternetGateway") ||
			n.LogicalPort != nil || n.ExternalMAC != nil || n.Options["stateless"] == "true" ||
			slices.ContainsFunc(routers, func(lr ovnnb.LogicalRouter) bool { return slices.Contains(lr.Nat, n.UUID) != (lr.Name == router) }) {
			return &Refusal{Reason: netv1.ReasonConflict, Message: fmt.Sprintf("NAT for %s is not a centralized SNAT on %s", address, port.Name)}
		}
	}
	return nil
}
