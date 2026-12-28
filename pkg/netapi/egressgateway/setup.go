// Package egressgateway keeps the router of each EgressGateway.
package egressgateway

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/feature/egress"
	"github.com/cloudyfolks-io/fabric/pkg/handoff/route"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
)

const (
	routerPrefix = "egw."
	// How often a dry run looks whether it may write now.
	dryRunRetry = time.Minute
)

// How often a gateway whose addresses are refused tries again: the holder of an address
// can be of any kind, so no watch says when it is free.
var claimRetry = time.Minute

type reconciler struct {
	client client.Client
	deps   *netapi.Deps
}

// Setup adds the controller to the manager.
func Setup(mgr manager.Manager, d *netapi.Deps) error {
	r := &reconciler{client: mgr.GetClient(), deps: d}
	all := handler.EnqueueRequestsFromMapFunc(r.all)
	return ctrl.NewControllerManagedBy(mgr).
		For(&netv1.EgressGateway{}).
		Named(controllerName).
		Watches(&netv1.EgressGateway{}, all).
		Watches(&netv1.ExternalNetwork{}, all).
		Watches(&netv1.Network{}, all).
		Watches(&corev1.Namespace{}, all).
		Complete(r)
}

func (r *reconciler) all(ctx context.Context, _ client.Object) []reconcile.Request {
	gateways := &netv1.EgressGatewayList{}
	if err := r.client.List(ctx, gateways); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "list EgressGateways")
		return nil
	}
	requests := make([]reconcile.Request, 0, len(gateways.Items))
	for _, g := range gateways.Items {
		requests = append(requests, reconcile.Request{NamespacedName: types.NamespacedName{Name: g.Name}})
	}
	return requests
}

// plan is a spec with its references resolved.
type plan struct {
	// The record of the ExternalNetwork, which is the pool. Empty until it is made.
	pool string
	// port and via are the records that the router has its two ports on.
	port, via  string
	nextHop    netip.Addr
	identities netip.Prefix
	blocks     []egress.Block
}

func (r *reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	gateway := &netv1.EgressGateway{}
	if err := r.client.Get(ctx, req.NamespacedName, gateway); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	owner := netapi.Owner{Kind: "EgressGateway", Name: gateway.Name, UID: gateway.UID}
	if !gateway.DeletionTimestamp.IsZero() {
		return r.remove(ctx, gateway, owner)
	}
	if controllerutil.AddFinalizer(gateway, netv1.Finalizer) {
		return ctrl.Result{}, r.client.Update(ctx, gateway)
	}

	before := gateway.DeepCopy()
	status := &gateway.Status.Status
	publish := func() error { return netapi.Publish(ctx, r.client, gateway, before) }
	refuse := func(err error) (ctrl.Result, error) {
		var refusal *netapi.Refusal
		if !errors.As(err, &refusal) {
			return ctrl.Result{}, err
		}
		netapi.Refuse(status, gateway.Generation, refusal.Reason, refusal.Message)
		return ctrl.Result{}, publish()
	}

	p, err := r.plan(ctx, gateway)
	if err != nil {
		return refuse(err)
	}
	if p.pool == "" || p.port == "" || p.via == "" {
		netapi.Accept(status, gateway.Generation)
		netapi.NotReady(status, gateway.Generation, netv1.ReasonPending, "ExternalNetwork "+gateway.Spec.ExternalNetworkRef.Name+" or what it needs is not programmed yet")
		return ctrl.Result{}, publish()
	}
	if r.deps.Config().DryRun {
		netapi.Accept(status, gateway.Generation)
		netapi.NotReady(status, gateway.Generation, netv1.ReasonNotProgrammed,
			fmt.Sprintf("%s is on: router %s%s with %d source blocks is not written", netapi.ConfigDryRun, routerPrefix, gateway.Name, len(p.blocks)))
		return ctrl.Result{RequeueAfter: dryRunRetry}, publish()
	}
	recorded := gateway.Status.Addresses
	added, err := r.claim(ctx, gateway, p.pool)
	if err != nil {
		result, err := refuse(err)
		if err == nil {
			result.RequeueAfter = claimRetry
		}
		return result, err
	}
	wanted := slices.Sorted(slices.Values(gateway.Spec.Addresses))
	if len(recorded) != 0 && !slices.Equal(slices.Sorted(slices.Values(recorded)), wanted) {
		r.deps.Recorder.Event(gateway, corev1.EventTypeWarning, "BlocksMoved", "the addresses changed, so Networks can leave with another address")
	}
	netapi.Accept(status, gateway.Generation)
	// The record comes before the first write to OVN: the restorer and a dry run read it.
	// A dropped address stays in it while the NAT still uses it.
	held := slices.Concat(recorded, wanted)
	slices.Sort(held)
	gateway.Status.Addresses = slices.Compact(held)
	if err := publish(); err != nil {
		r.release(added...)
		return ctrl.Result{}, err
	}
	before = gateway.DeepCopy()

	if err := r.program(ctx, gateway, owner, p); err != nil {
		netapi.NotReady(status, gateway.Generation, netv1.ReasonNotProgrammed, err.Error())
		return ctrl.Result{}, errors.Join(err, publish())
	}
	served, others, err := r.count(ctx, gateway)
	if err != nil {
		return ctrl.Result{}, err
	}
	gateway.Status.Networks = served
	gateway.Status.Addresses = wanted
	netapi.Ready(status, gateway.Generation)
	if others > 0 {
		meta.FindStatusCondition(status.Conditions, netv1.ConditionReady).Message = fmt.Sprintf("%d selected Networks are served by an older EgressGateway", others)
	}
	if err := publish(); err != nil {
		return ctrl.Result{}, err
	}
	// Nothing uses the dropped addresses now and the status no longer names them.
	for _, address := range recorded {
		if !slices.Contains(wanted, address) {
			r.release(claimOf(p.pool, gateway.Name, address))
		}
	}
	return ctrl.Result{}, nil
}

// plan resolves the references. A Refusal says why the spec is not accepted.
func (r *reconciler) plan(ctx context.Context, g *netv1.EgressGateway) (plan, error) {
	refusal := func(reason, format string, args ...any) (plan, error) {
		return plan{}, &netapi.Refusal{Reason: reason, Message: fmt.Sprintf(format, args...)}
	}
	get := func(name string) (*netv1.ExternalNetwork, error) {
		n := &netv1.ExternalNetwork{}
		err := r.client.Get(ctx, types.NamespacedName{Name: name}, n)
		if client.IgnoreNotFound(err) != nil {
			return nil, err
		}
		if err != nil {
			return nil, &netapi.Refusal{Reason: netv1.ReasonRefNotFound, Message: "ExternalNetwork " + name + " does not exist"}
		}
		return n, nil
	}

	via, err := get(g.Spec.ViaRef.Name)
	if err != nil {
		return plan{}, err
	}
	if via.Spec.Purpose != netv1.PurposeSharedServices || via.Spec.SharedServices == nil {
		return refusal(netv1.ReasonNoSharedServices, "ExternalNetwork %s has no shared services", via.Name)
	}
	external, err := get(g.Spec.ExternalNetworkRef.Name)
	if err != nil {
		return plan{}, err
	}
	if external.Spec.Purpose != netv1.PurposeAddresses {
		return refusal(netv1.ReasonInvalid, "ExternalNetwork %s is not one of purpose %s", external.Name, netv1.PurposeAddresses)
	}
	// With BGP the router leaves through the transit network.
	carrier := external
	if external.Spec.Announce == netv1.AnnounceBGP && external.Spec.BGPTransitRef != nil {
		if carrier, err = get(external.Spec.BGPTransitRef.Name); err != nil {
			return plan{}, err
		}
	}
	p := plan{pool: external.Status.OVNName, port: carrier.Status.OVNName, via: via.Status.OVNName}
	// A standalone router lacks a Vpc VRF and cannot originate a trusted
	// path. Refuse before IPAM claims or either router leg can be created.
	if route.Reserved(p.port) || route.Reserved(p.via) {
		return refusal(netv1.ReasonNotPermitted, "handoff requires a dynamic egress VPC with a CGNAT port and BGP exports")
	}
	i := slices.IndexFunc(carrier.Spec.Gateways, func(v string) bool {
		a, err := netip.ParseAddr(v)
		return err == nil && a.Is4()
	})
	if i < 0 {
		return refusal(netv1.ReasonInvalid, "ExternalNetwork %s has no IPv4 gateway", carrier.Name)
	}
	p.nextHop = netip.MustParseAddr(carrier.Spec.Gateways[i])

	addresses := make([]netip.Addr, 0, len(g.Spec.Addresses))
	for _, v := range g.Spec.Addresses {
		address, err := netip.ParseAddr(v)
		if err != nil || !address.Is4() {
			return refusal(netv1.ReasonInvalid, "address %s is not IPv4", v)
		}
		if !slices.ContainsFunc(external.Spec.CIDRs, func(c string) bool {
			prefix, err := netip.ParsePrefix(c)
			return err == nil && prefix.Contains(address)
		}) {
			return refusal(netv1.ReasonAddressInUse, "address %s is not in ExternalNetwork %s", v, external.Name)
		}
		if slices.Contains(external.Spec.Gateways, v) {
			return refusal(netv1.ReasonAddressReserved, "address %s is the gateway of ExternalNetwork %s", v, external.Name)
		}
		addresses = append(addresses, address)
	}
	// The set has no order of its own: the same addresses give the same blocks.
	slices.SortFunc(addresses, netip.Addr.Compare)

	if p.identities, err = netip.ParsePrefix(via.Spec.SharedServices.IdentityRange); err != nil {
		return refusal(netv1.ReasonInvalid, "identityRange of ExternalNetwork %s: %v", via.Name, err)
	}
	if p.blocks, err = egress.Blocks(p.identities, int(g.Spec.PortBlockPrefix), addresses); err != nil {
		return refusal(netv1.ReasonInvalid, "%v", err)
	}
	return p, nil
}

// claim takes the addresses of the spec and returns those that the status does not name.
// It releases none that the status names: the NAT still uses them.
func (r *reconciler) claim(ctx context.Context, g *netv1.EgressGateway, pool string) ([]netapi.Claim, error) {
	var added []netapi.Claim
	for _, address := range g.Spec.Addresses {
		c := claimOf(pool, g.Name, address)
		if _, err := r.deps.Addresses.Claim(ctx, c); err != nil {
			r.release(added...)
			return nil, err
		}
		if !slices.Contains(g.Status.Addresses, address) {
			added = append(added, c)
		}
	}
	return added, nil
}

func (r *reconciler) release(claims ...netapi.Claim) {
	for _, c := range claims {
		r.deps.Addresses.Release(c.Pool, c.Key)
	}
}

// program makes the router, its two legs and its rows.
func (r *reconciler) program(ctx context.Context, g *netv1.EgressGateway, owner netapi.Owner, p plan) error {
	router, external := routerPrefix+g.Name, p.port
	if err := r.deps.Router.EnsureRouter(router, owner); err != nil {
		return fmt.Errorf("create router %s: %w", router, err)
	}
	_, shared, err := r.deps.Router.AttachExternal(router, p.via)
	if err != nil {
		return fmt.Errorf("attach router %s to %s: %w", router, p.via, err)
	}
	i := slices.IndexFunc(shared, netip.Addr.Is4)
	if i < 0 {
		return fmt.Errorf("router %s has no IPv4 address on %s", router, g.Spec.ViaRef.Name)
	}
	if held := g.Status.RouterAddress; held != "" && held != shared[i].String() {
		return fmt.Errorf("router %s has the address %s on %s, the status says %s", router, shared[i], g.Spec.ViaRef.Name, held)
	}
	if _, _, err := r.deps.Router.AttachExternal(router, external); err != nil {
		return fmt.Errorf("attach router %s to %s: %w", router, external, err)
	}
	rows := egress.Router{Name: router, NextHop: p.nextHop, Identities: p.identities, BlockedPorts: g.Spec.BlockedPorts}
	if err := egress.SyncRouter(r.deps.NB, owner.ExternalIDs(netapi.WriterEgress), rows); err != nil {
		return err
	}
	nats := make([]netapi.NAT, len(p.blocks))
	for i, block := range p.blocks {
		nats[i] = netapi.NAT{Router: router, Type: "snat", ExternalIP: block.Address.String(), LogicalIP: block.CIDR.String(), ExternalNetwork: external}
	}
	if err := r.deps.Program.Apply(ctx, owner, nats, nil); err != nil {
		return fmt.Errorf("write the NAT of router %s: %w", router, err)
	}
	for _, v := range g.Spec.Addresses {
		if err := r.deps.Router.Announce(router, external, netip.MustParseAddr(v)); err != nil {
			return fmt.Errorf("announce %s: %w", v, err)
		}
	}
	g.Status.RouterAddress = shared[i].String()
	return nil
}

// count counts the Networks that this gateway serves and those that it selects but an
// older one serves.
func (r *reconciler) count(ctx context.Context, g *netv1.EgressGateway) (served, others int32, err error) {
	gateways, networks, namespaces := &netv1.EgressGatewayList{}, &netv1.NetworkList{}, &corev1.NamespaceList{}
	for _, list := range []client.ObjectList{gateways, networks, namespaces} {
		if err := r.client.List(ctx, list); err != nil {
			return 0, 0, err
		}
	}
	// This gateway counts with the status that is not published yet.
	for i := range gateways.Items {
		if gateways.Items[i].Name == g.Name {
			gateways.Items[i] = *g
		}
	}
	labelsOf := map[string]map[string]string{}
	for _, ns := range namespaces.Items {
		labelsOf[ns.Name] = ns.Labels
	}
	for i := range networks.Items {
		n := &networks.Items[i]
		ok, err := selects(g, labelsOf[n.Namespace], n)
		if err != nil {
			return 0, 0, err
		}
		if !ok {
			continue
		}
		if serving(gateways.Items, labelsOf[n.Namespace], n).Name == g.Name {
			served++
		} else {
			others++
		}
	}
	return served, others, nil
}

// remove takes away the router and everything on it.
func (r *reconciler) remove(ctx context.Context, g *netv1.EgressGateway, owner netapi.Owner) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(g, netv1.Finalizer) {
		return ctrl.Result{}, nil
	}
	if r.deps.Config().DryRun {
		// Nothing is written before the status names the addresses.
		if len(g.Status.Addresses) != 0 {
			return ctrl.Result{RequeueAfter: dryRunRetry}, nil
		}
	} else {
		router := routerPrefix + g.Name
		if err := r.deps.Program.Remove(ctx, owner); err != nil {
			return ctrl.Result{}, fmt.Errorf("remove the NAT of router %s: %w", router, err)
		}
		for _, name := range []string{g.Spec.ExternalNetworkRef.Name, g.Spec.ViaRef.Name} {
			network, err := r.portRecord(ctx, name)
			if err != nil {
				return ctrl.Result{}, err
			}
			if err := r.deps.Router.DetachExternal(router, network); err != nil {
				return ctrl.Result{}, fmt.Errorf("detach router %s from %s: %w", router, network, err)
			}
		}
		if err := r.deps.Router.DeleteRouter(router, owner); err != nil {
			return ctrl.Result{}, fmt.Errorf("delete router %s: %w", router, err)
		}
		if err := r.releaseAll(ctx, g); err != nil {
			return ctrl.Result{}, err
		}
	}
	controllerutil.RemoveFinalizer(g, netv1.Finalizer)
	return ctrl.Result{}, r.client.Update(ctx, g)
}

// portRecord is the record that the router has its port on for an ExternalNetwork. A port
// that is left goes with the router.
func (r *reconciler) portRecord(ctx context.Context, name string) (string, error) {
	n := &netv1.ExternalNetwork{}
	if err := r.client.Get(ctx, types.NamespacedName{Name: name}, n); err != nil {
		return name, client.IgnoreNotFound(err)
	}
	if ref := n.Spec.BGPTransitRef; n.Spec.Announce == netv1.AnnounceBGP && ref != nil {
		return r.portRecord(ctx, ref.Name)
	}
	return cmp.Or(n.Status.OVNName, name), nil
}

// releaseAll gives back every address of a gateway whose rows are gone.
func (r *reconciler) releaseAll(ctx context.Context, g *netv1.EgressGateway) error {
	external := &netv1.ExternalNetwork{}
	if err := r.client.Get(ctx, types.NamespacedName{Name: g.Spec.ExternalNetworkRef.Name}, external); err != nil {
		// The pool went with its ExternalNetwork.
		return client.IgnoreNotFound(err)
	}
	for _, address := range slices.Concat(g.Status.Addresses, g.Spec.Addresses) {
		r.release(claimOf(external.Status.OVNName, g.Name, address))
	}
	return nil
}
