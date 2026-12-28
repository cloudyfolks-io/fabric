package internetgateway

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
)

// The router ports and the configuration are not watched.
const (
	pendingRequeue = 5 * time.Second
	dryRunRequeue  = time.Minute
)

type reconciler struct {
	client client.Client
	deps   *netapi.Deps
}

// plan is what the rows of a gateway are to be.
type plan struct {
	nats    []netapi.NAT
	address string
	// refused takes the rows away. pending leaves those of an unchanged spec as they are.
	refused *netapi.Refusal
	pending string
	// left is why a part of spec.subnetRefs has no rows while the rest has.
	left *netapi.Refusal
}

func refused(reason, format string, args ...any) plan {
	return plan{refused: &netapi.Refusal{Reason: reason, Message: fmt.Sprintf(format, args...)}}
}

func pending(format string, args ...any) plan {
	return plan{pending: fmt.Sprintf(format, args...)}
}

func (r *reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	gateway := &netv1.InternetGateway{}
	if err := r.client.Get(ctx, req.NamespacedName, gateway); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	dry := r.deps.Config().DryRun
	owner := netapi.Owner{Kind: kind, Namespace: gateway.Namespace, Name: gateway.Name, UID: gateway.UID}
	if !gateway.DeletionTimestamp.IsZero() {
		if dry {
			// Keep the finalizer and the evidence of any old rows until we can remove them.
			return ctrl.Result{RequeueAfter: dryRunRequeue}, nil
		}
		return ctrl.Result{}, r.finalize(ctx, gateway, owner)
	}
	if !dry && controllerutil.AddFinalizer(gateway, netv1.Finalizer) {
		if err := r.client.Update(ctx, gateway); err != nil {
			return ctrl.Result{}, err
		}
	}

	defer netapi.LockHandoffClaim(gateway.Namespace, gateway.Spec.ElasticIPRef.Name)()
	p, err := r.plan(ctx, gateway)
	if err != nil {
		return ctrl.Result{}, err
	}
	before := gateway.DeepCopy()
	applied := gateway.Status.ObservedGeneration // 0 after a restore or a conversion
	result, err := r.program(ctx, gateway, owner, p, dry)
	if err != nil {
		return ctrl.Result{}, err
	}
	// A dry run changes no row, so the rows stay those of the generation before it.
	if applied != 0 && dry {
		gateway.Status.ObservedGeneration = applied
	}
	return result, netapi.Publish(ctx, r.client, gateway, before)
}

// program writes the rows of the plan and sets the status of the gateway.
func (r *reconciler) program(ctx context.Context, gateway *netv1.InternetGateway, owner netapi.Owner, p plan, dry bool) (ctrl.Result, error) {
	status, generation := &gateway.Status.Status, gateway.Generation
	// Rows of another spec must not stay while this one cannot be written: their ElasticIP
	// counts as unused and may be released and given to someone else.
	// A conversion records rows for the initial spec before any controller
	// sets observedGeneration. A dry run of an edit can also report its
	// generation while the original rows are still present.
	edited := status.ObservedGeneration != 0 && status.ObservedGeneration != generation
	stale := !dry && (edited || (gateway.Status.LegacySNAT != nil && generation > 1))
	if p.refused != nil {
		if err := r.withdraw(ctx, gateway, owner, dry); err != nil {
			return ctrl.Result{}, err
		}
		netapi.Refuse(status, generation, p.refused.Reason, p.refused.Message)
		if dry {
			return ctrl.Result{RequeueAfter: dryRunRequeue}, nil
		}
		return ctrl.Result{}, nil
	}
	if p.left != nil {
		netapi.Refuse(status, generation, p.left.Reason, p.left.Message)
	} else {
		netapi.Accept(status, generation)
	}
	if p.pending != "" {
		if stale {
			if err := r.withdraw(ctx, gateway, owner, dry); err != nil {
				return ctrl.Result{}, err
			}
		}
		netapi.NotReady(status, generation, netv1.ReasonPending, p.pending)
		return ctrl.Result{RequeueAfter: pendingRequeue}, nil
	}

	err := r.write(ctx, gateway, owner, p.nats, dry)
	var refusal *netapi.Refusal
	switch {
	case errors.As(err, &refusal):
		if stale {
			if err := r.withdraw(ctx, gateway, owner, dry); err != nil {
				return ctrl.Result{}, err
			}
		}
		netapi.NotReady(status, generation, refusal.Reason, refusal.Message)
		return ctrl.Result{RequeueAfter: pendingRequeue}, nil
	case err != nil:
		return ctrl.Result{}, err
	case dry:
		netapi.NotReady(status, generation, netv1.ReasonNotProgrammed, "dry run: nothing is written")
		return ctrl.Result{RequeueAfter: dryRunRequeue}, nil
	}
	gateway.Status.Address = p.address
	gateway.Status.LegacySNAT = nil
	netapi.Ready(status, generation)
	return ctrl.Result{}, nil
}

// write replaces the rules in a single transaction, even if the gateway was
// changed or deleted before its first reconcile after conversion. The old
// router, address and sources come from status, never from a tenant's spec.
func (r *reconciler) write(ctx context.Context, gateway *netv1.InternetGateway, owner netapi.Owner, wanted []netapi.NAT, dry bool) error {
	plan := netapi.NATPlan{Wanted: wanted, DryRun: dry}
	if old := gateway.Status.LegacySNAT; old != nil {
		plan.Legacy = make([]netapi.NAT, 0, len(old.Sources))
		for _, source := range old.Sources {
			plan.Legacy = append(plan.Legacy, netapi.NAT{
				Router: old.Router, Type: ovnnb.NATTypeSNAT, ExternalIP: gateway.Status.Address, LogicalIP: source,
			})
		}
	}
	return r.deps.Program.ApplyNATs(ctx, owner, plan)
}

// withdraw takes the rows and the address of the gateway away.
func (r *reconciler) withdraw(ctx context.Context, gateway *netv1.InternetGateway, owner netapi.Owner, dry bool) error {
	if err := r.write(ctx, gateway, owner, nil, dry); err != nil {
		return err
	}
	if !dry {
		gateway.Status.Address = ""
		gateway.Status.LegacySNAT = nil
	}
	return nil
}

func (r *reconciler) finalize(ctx context.Context, gateway *netv1.InternetGateway, owner netapi.Owner) error {
	if !controllerutil.ContainsFinalizer(gateway, netv1.Finalizer) {
		return nil
	}
	if err := r.write(ctx, gateway, owner, nil, false); err != nil {
		return err
	}
	controllerutil.RemoveFinalizer(gateway, netv1.Finalizer)
	return client.IgnoreNotFound(r.client.Update(ctx, gateway))
}

// get reads the object of the namespace and says whether it exists.
func (r *reconciler) get(ctx context.Context, namespace, name string, obj client.Object) (bool, error) {
	err := r.client.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, obj)
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	return err == nil, err
}

func (r *reconciler) plan(ctx context.Context, gateway *netv1.InternetGateway) (plan, error) {
	var all netv1.InternetGatewayList
	if err := r.client.List(ctx, &all, client.InNamespace(gateway.Namespace)); err != nil {
		return plan{}, err
	}
	winners, lost := arbitrate(all.Items, gateway)
	if lost != nil {
		return plan{refused: lost}, nil
	}

	network := &netv1.Network{}
	networkName := gateway.Spec.NetworkRef.Name
	if ok, err := r.get(ctx, gateway.Namespace, networkName, network); err != nil || !ok {
		return refused(netv1.ReasonRefNotFound, "there is no Network %s", networkName), err
	}
	eip := &netv1.ElasticIP{}
	eipName := gateway.Spec.ElasticIPRef.Name
	if ok, err := r.get(ctx, gateway.Namespace, eipName, eip); err != nil || !ok {
		return refused(netv1.ReasonRefNotFound, "there is no ElasticIP %s", eipName), err
	}
	if eip.Spec.Target != nil {
		return refused(netv1.ReasonConflict, "the ElasticIP %s has a target, which takes all of its traffic", eipName), nil
	}

	through, err := r.leavesThroughPeering(ctx, network)
	if err != nil {
		return plan{}, err
	}
	if through {
		return refused(netv1.ReasonConflict, "the Network %s leaves through a NetworkPeering", networkName), nil
	}
	cidrs, left, err := r.ranges(ctx, gateway, network, winners)
	switch {
	case err != nil:
		return plan{}, err
	case left != nil && left.Reason == netv1.ReasonInvalid:
		return plan{refused: left}, nil
	case left != nil && len(cidrs) == 0 && left.Reason == netv1.ReasonPending:
		return pending("%s", left.Message), nil
	case left != nil && len(cidrs) == 0:
		return plan{refused: left}, nil
	}

	router := network.Status.OVNName
	if router == "" {
		return pending("the Network %s has no router yet", networkName), nil
	}
	i := slices.IndexFunc(eip.Status.Addresses, isIPv4)
	if i < 0 || eip.Status.ExternalNetwork == "" {
		return pending("the ElasticIP %s has no address yet", eipName), nil
	}
	address := eip.Status.Addresses[i]
	external := &netv1.ExternalNetwork{}
	if ok, err := r.get(ctx, "", eip.Status.ExternalNetwork, external); err != nil || !ok || external.Status.OVNName == "" {
		return pending("the ExternalNetwork %s is not ready yet", eip.Status.ExternalNetwork), err
	}
	// With BGP the router is on the transit network, not on the pool.
	carrier := external
	if ref := external.Spec.BGPTransitRef; external.Spec.Announce == netv1.AnnounceBGP && ref != nil {
		carrier = &netv1.ExternalNetwork{}
		if ok, err := r.get(ctx, "", ref.Name, carrier); err != nil || !ok || carrier.Status.OVNName == "" {
			return pending("the ExternalNetwork %s is not ready yet", ref.Name), err
		}
	}
	// Without the port a NAT would be bound to another way out of the router.
	leg, err := netapi.PublicHandoff(r.deps.NB, router, external, carrier)
	if err != nil {
		return pending("%s", err), nil
	}
	if leg == "" {
		port, err := r.deps.NB.GetLogicalRouterPort(router+"-"+carrier.Status.OVNName, true)
		if err != nil {
			return plan{}, err
		}
		if port == nil {
			return pending("the router %s is not on the ExternalNetwork %s yet", router, carrier.Name), nil
		}
		leg = external.Status.OVNName
	} else if err := netapi.CheckHandoffSNAT(ctx, r.deps.NB, router, address); err != nil {
		return pending("%s", err), nil
	}

	served, err := r.forwardsElsewhere(eip, router)
	if err != nil {
		return plan{}, err
	}
	if served {
		return refused(netv1.ReasonConflict, "port forwards of the ElasticIP %s serve another Network", eipName), nil
	}

	p := plan{address: address, left: left}
	for _, cidr := range cidrs {
		p.nats = append(p.nats, netapi.NAT{
			Router: router, Type: ovnnb.NATTypeSNAT, ExternalIP: address, LogicalIP: cidr, ExternalNetwork: leg,
		})
	}
	// Other gateways have every range of the Network, so nothing leaves by this address.
	if len(p.nats) == 0 {
		p.address = ""
	}
	return p, nil
}

func (r *reconciler) leavesThroughPeering(ctx context.Context, network *netv1.Network) (bool, error) {
	if network.Status.OVNName == "" {
		return false, nil
	}
	record := &fabricv1.Vpc{}
	ok, err := r.get(ctx, "", network.Status.OVNName, record)
	return ok && netapi.DefaultRouteThroughPeering(record), err
}

// takers are the ranges of the peers that leave through the Network: they took its
// default route, so what the Network routes back to them leaves by its gateway.
func (r *reconciler) takers(ctx context.Context, network *netv1.Network) ([]string, error) {
	var peerings netv1.NetworkPeeringList
	if err := r.client.List(ctx, &peerings); err != nil {
		return nil, err
	}
	key := client.ObjectKeyFromObject(network)
	ends := func(p *netv1.NetworkPeering) (local, remote types.NamespacedName) {
		return types.NamespacedName{Namespace: p.Namespace, Name: p.Spec.NetworkRef.Name},
			types.NamespacedName{Namespace: cmp.Or(p.Spec.PeerRef.Namespace, p.Namespace), Name: p.Spec.PeerRef.Name}
	}
	leaving := map[types.NamespacedName]bool{}
	for i := range peerings.Items {
		if local, remote := ends(&peerings.Items[i]); remote == key && slices.Contains(peerings.Items[i].Status.Routes, "0.0.0.0/0") {
			leaving[local] = true
		}
	}
	var out []string
	for i := range peerings.Items {
		local, remote := ends(&peerings.Items[i])
		if local != key || !leaving[remote] {
			continue
		}
		for _, route := range peerings.Items[i].Status.Routes {
			if route != "0.0.0.0/0" && isIPv4(route) {
				out = append(out, route)
			}
		}
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

// forwardsElsewhere says whether port forwards of the ElasticIP are served on another
// router: two routers would answer for one address.
func (r *reconciler) forwardsElsewhere(eip *netv1.ElasticIP, router string) (bool, error) {
	lbs, err := r.deps.NB.ListLoadBalancers(func(lb *ovnnb.LoadBalancer) bool {
		writer, owner, err := netapi.ParseOwner(lb.ExternalIDs[netapi.OwnerKey])
		return err == nil && writer == netapi.WriterPortForward && owner.Kind == "ElasticIP" &&
			owner.Namespace == eip.Namespace && owner.Name == eip.Name
	})
	if err != nil || len(lbs) == 0 {
		return false, err
	}
	lr, err := r.deps.NB.GetLogicalRouter(router, true)
	if err != nil || lr == nil {
		return false, err
	}
	return slices.ContainsFunc(lbs, func(lb ovnnb.LoadBalancer) bool { return !slices.Contains(lr.LoadBalancer, lb.UUID) }), nil
}

// ranges are the IPv4 ranges that leave by the gateway, for one of the whole Network also
// those of the peers that leave through it. The refusal is about the Subnets of
// spec.subnetRefs that give none.
func (r *reconciler) ranges(ctx context.Context, gateway *netv1.InternetGateway, network *netv1.Network, winners []netv1.InternetGateway) ([]string, *netapi.Refusal, error) {
	if len(gateway.Spec.SubnetRefs) == 0 {
		// The router may still exist after the Network controller refuses a
		// new range. Never use an unobserved addition, even between reconciles.
		cidrs := network.Status.AcceptedCIDRs
		if len(cidrs) == 0 {
			return nil, &netapi.Refusal{Reason: netv1.ReasonPending, Message: "the Network " + network.Name + " has no accepted ranges yet"}, nil
		}
		// OVN picks the longest range, so only a Subnet as large as a range of the Network
		// needs that range taken out, and only once that gateway has its rows: status.address
		// says so.
		var overridden []string
		for _, w := range winners {
			if w.Spec.NetworkRef != gateway.Spec.NetworkRef || w.Status.Address == "" {
				continue
			}
			for _, ref := range w.Spec.SubnetRefs {
				subnet := &netv1.Subnet{}
				ok, err := r.get(ctx, gateway.Namespace, ref.Name, subnet)
				if err != nil {
					return nil, nil, err
				}
				if ok && subnet.Status.OVNName != "" && inNetwork(subnet, network) {
					overridden = append(overridden, subnet.Spec.CIDRs...)
				}
			}
		}
		var out []string
		for _, cidr := range cidrs {
			if isIPv4(cidr) && !slices.Contains(overridden, cidr) {
				out = append(out, cidr)
			}
		}
		if !slices.ContainsFunc(cidrs, isIPv4) {
			return nil, &netapi.Refusal{Reason: netv1.ReasonInvalid, Message: "the Network " + network.Name + " has no IPv4 range"}, nil
		}
		takers, err := r.takers(ctx, network)
		if err != nil {
			return nil, nil, err
		}
		return append(out, takers...), nil, nil
	}

	var out []string
	var left *netapi.Refusal
	for _, ref := range gateway.Spec.SubnetRefs {
		subnet := &netv1.Subnet{}
		ok, err := r.get(ctx, gateway.Namespace, ref.Name, subnet)
		switch {
		case err != nil:
			return nil, nil, err
		case !ok:
			left = &netapi.Refusal{Reason: netv1.ReasonRefNotFound, Message: "there is no Subnet " + ref.Name}
		case !inNetwork(subnet, network):
			return nil, &netapi.Refusal{Reason: netv1.ReasonInvalid, Message: fmt.Sprintf("the Subnet %s is not of the Network %s", ref.Name, network.Name)}, nil
		case subnet.Status.OVNName == "":
			// A Subnet that was never programmed may hold the range of another one.
			left = &netapi.Refusal{Reason: netv1.ReasonPending, Message: "the Subnet " + ref.Name + " is not ready yet"}
		default:
			for _, cidr := range subnet.Spec.CIDRs {
				if isIPv4(cidr) {
					out = append(out, cidr)
				}
			}
		}
	}
	if len(out) == 0 && left == nil {
		left = &netapi.Refusal{Reason: netv1.ReasonInvalid, Message: "the Subnets have no IPv4 range"}
	}
	return out, left, nil
}

func inNetwork(subnet *netv1.Subnet, network *netv1.Network) bool {
	ref := subnet.Spec.NetworkRef
	namespace := ref.Namespace
	if namespace == "" {
		namespace = subnet.Namespace
	}
	return namespace == network.Namespace && ref.Name == network.Name
}

// isIPv4 takes an address or a range.
func isIPv4(value string) bool {
	if prefix, err := netip.ParsePrefix(value); err == nil {
		return prefix.Addr().Is4()
	}
	address, err := netip.ParseAddr(value)
	return err == nil && address.Is4()
}
