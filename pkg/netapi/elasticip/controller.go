package elasticip

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"time"

	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/feature/portforward"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/ovs"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
)

// What an ElasticIP waits for mostly has no watch: the OVN rows of the router.
const pendingRequeue = 5 * time.Second

const (
	kindGateway  = "InternetGateway"
	kindBalancer = "LoadBalancer"
)

type reconciler struct {
	client client.Client
	deps   *netapi.Deps

	// The library of the port forwards.
	syncForwards   func(ovs.NbClient, netapi.Owner, string, netip.Addr, []portforward.Rule, []string) error
	removeForwards func(ovs.NbClient, netapi.Owner) error
}

func newReconciler(c client.Client, d *netapi.Deps) *reconciler {
	return &reconciler{client: c, deps: d, syncForwards: portforward.Sync, removeForwards: portforward.Delete}
}

// waiting is why an accepted object is not programmed yet.
type waiting string

func (w waiting) Error() string { return string(w) }

func pending(format string, args ...any) error {
	return waiting(fmt.Sprintf(format, args...))
}

func refusal(reason, format string, args ...any) error {
	return &netapi.Refusal{Reason: reason, Message: fmt.Sprintf(format, args...)}
}

func notFound(err error, message string) error {
	if k8serrors.IsNotFound(err) {
		return refusal(netv1.ReasonRefNotFound, "%s", message)
	}
	return err
}

// isProblem says whether err is about the object, and not a failure to try again.
func isProblem(err error) bool {
	var refused *netapi.Refusal
	var wait waiting
	return errors.As(err, &refused) || errors.As(err, &wait)
}

func ownerOf(eip *netv1.ElasticIP) netapi.Owner {
	return netapi.Owner{Kind: kind, Namespace: eip.Namespace, Name: eip.Name, UID: eip.UID}
}

// user is a gateway or a balancer that names the ElasticIP.
type user struct {
	netv1.KindName
	ready bool
	// network is set for a gateway.
	network string
	// listeners are those that a balancer serves.
	listeners []netv1.ListenerStatus
}

func (r *reconciler) users(ctx context.Context, eip *netv1.ElasticIP) ([]user, error) {
	var gateways netv1.InternetGatewayList
	var balancers netv1.LoadBalancerList
	if err := errors.Join(
		r.client.List(ctx, &gateways, client.InNamespace(eip.Namespace)),
		r.client.List(ctx, &balancers, client.InNamespace(eip.Namespace)),
	); err != nil {
		return nil, err
	}
	var out []user
	for _, g := range gateways.Items {
		// The rows of a gateway stay on its old address until it has written new ones.
		if g.Spec.ElasticIPRef.Name == eip.Name || slices.Contains(eip.Status.Addresses, g.Status.Address) {
			out = append(out, user{
				KindName: netv1.KindName{Kind: kindGateway, Name: g.Name},
				ready:    meta.IsStatusConditionTrue(g.Status.Conditions, netv1.ConditionReady),
				network:  g.Spec.NetworkRef.Name,
			})
		}
	}
	for _, b := range balancers.Items {
		if ref := b.Spec.Frontend.ElasticIPRef; ref != nil && ref.Name == eip.Name {
			out = append(out, user{
				KindName: netv1.KindName{Kind: kindBalancer, Name: b.Name},
				// One with a refused listener is not Ready and still serves the others.
				ready:     meta.IsStatusConditionTrue(b.Status.Conditions, netv1.ConditionReady) || len(b.Status.Listeners) != 0,
				listeners: b.Status.Listeners,
			})
		}
	}
	slices.SortFunc(out, func(a, b user) int {
		return cmp.Or(strings.Compare(a.Kind, b.Kind), strings.Compare(a.Name, b.Name))
	})
	return out, nil
}

func names(users []user) []netv1.KindName {
	var out []netv1.KindName
	for _, u := range users {
		out = append(out, u.KindName)
	}
	return out
}

func (r *reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	eip := &netv1.ElasticIP{}
	if err := r.client.Get(ctx, req.NamespacedName, eip); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	dry := r.deps.Config().DryRun
	if !eip.DeletionTimestamp.IsZero() {
		return r.finalize(ctx, eip, dry)
	}
	if !dry && !controllerutil.ContainsFinalizer(eip, netv1.Finalizer) {
		before := eip.DeepCopy()
		controllerutil.AddFinalizer(eip, netv1.Finalizer)
		if err := r.client.Patch(ctx, eip, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
			return ctrl.Result{}, err
		}
	}
	before := eip.DeepCopy()
	status, generation := &eip.Status.Status, eip.Generation
	users, err := r.users(ctx, eip)
	if err != nil {
		return ctrl.Result{}, err
	}
	eip.Status.UsedBy = names(users)

	err = r.program(ctx, eip, users, before, dry)
	var refused *netapi.Refusal
	var wait waiting
	switch {
	case errors.As(err, &refused):
		netapi.Refuse(status, generation, refused.Reason, refused.Message)
	case errors.As(err, &wait):
		netapi.Accept(status, generation)
		netapi.NotReady(status, generation, netv1.ReasonPending, wait.Error())
	case err != nil:
		return ctrl.Result{}, err
	case dry:
		netapi.Accept(status, generation)
		netapi.NotReady(status, generation, netv1.ReasonNotProgrammed, "dry run: nothing is written")
	default:
		netapi.Accept(status, generation)
		netapi.Ready(status, generation)
	}
	result := ctrl.Result{}
	if err != nil || dry {
		result.RequeueAfter = pendingRequeue
	}
	return result, netapi.Publish(ctx, r.client, eip, before)
}

// program claims the address and writes its rows. A problem of the ExternalNetwork or of
// the address leaves the rows as they are; a target that is gone takes its rows with it.
func (r *reconciler) program(ctx context.Context, eip *netv1.ElasticIP, users []user, before *netv1.ElasticIP, dry bool) error {
	network, err := r.externalNetwork(ctx, eip)
	if err != nil {
		return err
	}
	claimed := len(eip.Status.Addresses) != 0
	if err := r.claim(ctx, eip, network); err != nil {
		return err
	}
	if !claimed {
		// The status is the claim, so it is written before anything uses the address.
		if err := netapi.Publish(ctx, r.client, eip, before); err != nil {
			return err
		}
		eip.DeepCopyInto(before)
	}

	var external []netip.Addr
	for _, value := range eip.Status.Addresses {
		address, err := netip.ParseAddr(value)
		if err != nil {
			return refusal(netv1.ReasonInvalid, "the status holds %q, which is no address", value)
		}
		external = append(external, address)
	}

	// A converted target names its Subnet, including Pod and VM targets.
	// Before that Subnet adopts the engine record, permission checks would
	// reject the target and retire its live translation on the first pass.
	if old, target := eip.Status.LegacyFIP, eip.Spec.Target; old != nil && eip.Generation == 1 && target != nil && target.SubnetRef != nil {
		if err := r.waitForAdoption(ctx, eip.Namespace, target.SubnetRef.Name, old.Router); err != nil {
			return err
		}
	}
	nats, forwards, problem, err := r.plan(ctx, eip, network, users, external)
	if err != nil {
		if !isProblem(err) {
			return err
		}
		problem, nats, forwards = err, nil, forwarding{}
	}
	if router := cmp.Or(forwards.router, routerOf(nats)); router != "" {
		handoff, err := r.routerReady(ctx, router, network)
		if err != nil {
			return err
		}
		if handoff != "" {
			defer netapi.LockHandoffClaim(eip.Namespace, eip.Name)()
			forwards.transit = handoff
			// The BGP next hop is the gateway chassis. Centralize both
			// directions of the translation on its transit port.
			for i := range nats {
				nats[i].ExternalNetwork = handoff
				nats[i].LogicalPort, nats[i].LogicalMAC = "", ""
			}
		}
	}

	owner := ownerOf(eip)
	// The port forwards of a target that has them now go before the NAT rows come.
	if !dry && len(forwards.rules) == 0 {
		if err := r.removeForwards(r.deps.NB, owner); err != nil {
			return err
		}
	}
	if err := r.writeNATs(ctx, eip, nats, dry); err != nil {
		return err
	}
	if !dry {
		eip.Status.LegacyFIP = nil
	}
	if forwards.transit != "" {
		// Check after retiring our own former floating IP translation.
		// No listeners may be installed over a foreign NAT.
		for address, rules := range forwards.rules {
			if len(rules) == 0 {
				continue
			}
			if err := netapi.CheckHandoffListener(ctx, r.deps.NB, forwards.router, forwards.transit, address.String(), owner); err != nil {
				return err
			}
		}
	}
	if !dry && len(forwards.rules) != 0 {
		if err := r.applyForwards(owner, forwards, external); err != nil {
			return err
		}
	}
	return problem
}

// waitForAdoption only holds a translation while its original switch is
// unclaimed. A missing target or a conflicting owner goes through the normal
// resolution path, which withdraws the obsolete translation.
func (r *reconciler) waitForAdoption(ctx context.Context, namespace, name, router string) error {
	subnet := &netv1.Subnet{}
	if err := r.client.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, subnet); err != nil {
		return client.IgnoreNotFound(err)
	}
	record := &fabricv1.Subnet{}
	key := types.NamespacedName{Name: netapi.OVNName(subnet, subnet.Status.OVNName, netv1.RecordName)}
	if err := r.client.Get(ctx, key, record); err != nil {
		return client.IgnoreNotFound(err)
	}
	if record.Spec.Vpc == router && record.Labels[netv1.LabelOwnerKind] == "" {
		return pending("the Subnet record %s has not been adopted yet", record.Name)
	}
	return nil
}

func (r *reconciler) writeNATs(ctx context.Context, eip *netv1.ElasticIP, wanted []netapi.NAT, dry bool) error {
	plan := netapi.NATPlan{Wanted: wanted, DryRun: dry}
	if old := eip.Status.LegacyFIP; old != nil {
		plan.Legacy = []netapi.NAT{{
			Router: old.Router, Type: ovnnb.NATTypeDNATAndSNAT, ExternalIP: old.ExternalIP, LogicalIP: old.LogicalIP,
		}}
	}
	return r.deps.Program.ApplyNATs(ctx, ownerOf(eip), plan)
}

func routerOf(nats []netapi.NAT) string {
	if len(nats) == 0 {
		return ""
	}
	return nats[0].Router
}

// plan returns the rows of the targets. The problem is about a part that is left out; the
// error is about the whole.
func (r *reconciler) plan(ctx context.Context, eip *netv1.ElasticIP, network *netv1.ExternalNetwork, users []user, external []netip.Addr) ([]netapi.NAT, forwarding, error, error) {
	if eip.Spec.Target != nil {
		nats, err := r.targetNATs(ctx, eip, network, users, external)
		return nats, forwarding{}, nil, err
	}
	if len(eip.Spec.PortForwards) == 0 {
		return nil, forwarding{}, nil, nil
	}
	forwards, problem, err := r.forwards(ctx, eip, external)
	if err != nil || forwards.router == "" {
		return nil, forwards, problem, err
	}
	if _, err := r.targetRouter(ctx, forwards.router); err != nil {
		return nil, forwarding{}, nil, err
	}
	// A port that a balancer serves stays with it.
	for _, u := range users {
		for _, l := range u.listeners {
			for address, rules := range forwards.rules {
				kept := slices.DeleteFunc(rules, func(rule portforward.Rule) bool {
					return rule.Port == l.Port && cmp.Or(rule.Protocol, netv1.ProtocolTCP) == l.Protocol
				})
				if len(kept) != len(rules) {
					problem = refusal(netv1.ReasonConflict, "the LoadBalancer %s serves %s %d", u.Name, l.Protocol, l.Port)
				}
				forwards.rules[address] = kept
			}
		}
	}
	for _, u := range users {
		// As for a target, what works stays.
		if u.Kind != kindGateway || !u.ready {
			continue
		}
		gatewayNetwork := &netv1.Network{}
		if err := r.client.Get(ctx, types.NamespacedName{Namespace: eip.Namespace, Name: u.network}, gatewayNetwork); err != nil {
			if client.IgnoreNotFound(err) != nil {
				return nil, forwarding{}, nil, err
			}
			continue
		}
		if netapi.OVNName(gatewayNetwork, gatewayNetwork.Status.OVNName, netv1.NetworkRecordName) == forwards.router {
			continue
		}
		serving, err := r.serving(ownerOf(eip), forwards)
		if err != nil {
			return nil, forwarding{}, nil, err
		}
		if !serving {
			return nil, forwarding{}, nil, refusal(netv1.ReasonConflict, "the InternetGateway %s of another Network uses the address", u.Name)
		}
	}
	return nil, forwards, problem, nil
}

// Both a floating address and a port forward need replies to pass through the
// router that translated the incoming packet.
func (r *reconciler) targetRouter(ctx context.Context, name string) (*fabricv1.Vpc, error) {
	router := &fabricv1.Vpc{}
	if err := r.client.Get(ctx, types.NamespacedName{Name: name}, router); err != nil {
		if k8serrors.IsNotFound(err) {
			return nil, pending("the router %s is not there yet", name)
		}
		return nil, err
	}
	if netapi.DefaultRouteThroughPeering(router) {
		return nil, refusal(netv1.ReasonConflict, "the Network of the target leaves through a NetworkPeering")
	}
	return router, nil
}

func (r *reconciler) targetNATs(ctx context.Context, eip *netv1.ElasticIP, network *netv1.ExternalNetwork, users []user, external []netip.Addr) ([]netapi.NAT, error) {
	// A target that works stays: whoever came later is the one to give way.
	if i := slices.IndexFunc(users, func(u user) bool { return u.ready }); i >= 0 && !live(eip) {
		return nil, refusal(netv1.ReasonConflict, "the %s %s uses the address, so it cannot have a target", users[i].Kind, users[i].Name)
	}
	endpoints, err := r.resolve(ctx, eip.Namespace, *eip.Spec.Target)
	if err != nil {
		return nil, err
	}
	if err := r.taken(ctx, eip, endpoints); err != nil {
		return nil, err
	}
	router, err := r.targetRouter(ctx, endpoints[0].router)
	if err != nil {
		return nil, err
	}
	// With dynamic routing one place announces the address, so the NAT is not distributed.
	centralized := router.Spec.DynamicRouting.IsEnabled()
	var out []netapi.NAT
	for _, address := range external {
		target, ok := sameFamily(endpoints, address)
		if !ok {
			continue
		}
		nat := netapi.NAT{
			Router: target.router, Type: ovnnb.NATTypeDNATAndSNAT, ExternalIP: address.String(),
			LogicalIP: target.ip.String(), ExternalNetwork: network.Status.OVNName,
		}
		if !centralized && target.mac != "" && target.port != "" {
			nat.LogicalMAC, nat.LogicalPort = target.mac, target.port
		}
		out = append(out, nat)
	}
	if len(out) == 0 {
		return nil, pending("the target has no address of the family of %s", strings.Join(eip.Status.Addresses, ", "))
	}
	return out, nil
}

// live says whether the current spec of the ElasticIP is programmed.
func live(eip *netv1.ElasticIP) bool {
	ready := meta.FindStatusCondition(eip.Status.Conditions, netv1.ConditionReady)
	return ready != nil && ready.Status == metav1.ConditionTrue && ready.ObservedGeneration == eip.Generation
}

// precedes says which of two ElasticIPs keeps a target: the one that serves it, else the
// older one.
func precedes(a, b *netv1.ElasticIP) bool {
	if live(a) != live(b) {
		return live(a)
	}
	return netapi.Older(a, b)
}

// taken refuses a private address that another ElasticIP translates already.
func (r *reconciler) taken(ctx context.Context, eip *netv1.ElasticIP, endpoints []endpoint) error {
	var others netv1.ElasticIPList
	if err := r.client.List(ctx, &others, client.InNamespace(eip.Namespace)); err != nil {
		return err
	}
	for i := range others.Items {
		other := &others.Items[i]
		if other.UID == eip.UID || other.Spec.Target == nil || !precedes(other, eip) {
			continue
		}
		theirs, err := r.resolve(ctx, other.Namespace, *other.Spec.Target)
		if err != nil {
			if !isProblem(err) {
				return err
			}
			continue
		}
		if slices.ContainsFunc(theirs, func(t endpoint) bool {
			return slices.ContainsFunc(endpoints, func(e endpoint) bool { return e.router == t.router && e.ip == t.ip })
		}) {
			return refusal(netv1.ReasonConflict, "the ElasticIP %s has this target already", other.Name)
		}
	}
	return nil
}

// routerReady waits for the port of the router on the network that carries the address.
// The Network controller attaches it.
func (r *reconciler) routerReady(ctx context.Context, router string, network *netv1.ExternalNetwork) (string, error) {
	carrier := network
	if network.Spec.Announce == netv1.AnnounceBGP && network.Spec.BGPTransitRef != nil {
		carrier = &netv1.ExternalNetwork{}
		if err := r.client.Get(ctx, types.NamespacedName{Name: network.Spec.BGPTransitRef.Name}, carrier); err != nil {
			return "", notFound(err, "there is no transit ExternalNetwork "+network.Spec.BGPTransitRef.Name)
		}
	}
	handoff, err := netapi.PublicHandoff(r.deps.NB, router, network, carrier)
	if err != nil {
		return "", pending("%s", err)
	}
	if handoff != "" {
		return handoff, nil
	}
	port, err := r.deps.NB.GetLogicalRouterPort(router+"-"+carrier.Status.OVNName, true)
	if err != nil {
		return "", err
	}
	if port == nil {
		return "", pending("waiting for the router port on %s", carrier.Name)
	}
	return "", nil
}

// finalize removes the rows and gives the address back once nothing uses it.
func (r *reconciler) finalize(ctx context.Context, eip *netv1.ElasticIP, dry bool) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(eip, netv1.Finalizer) {
		return ctrl.Result{}, nil
	}
	before := eip.DeepCopy()
	wait := func(reason, message string) (ctrl.Result, error) {
		netapi.NotReady(&eip.Status.Status, eip.Generation, reason, message)
		return ctrl.Result{RequeueAfter: pendingRequeue}, netapi.Publish(ctx, r.client, eip, before)
	}
	users, err := r.users(ctx, eip)
	if err != nil {
		return ctrl.Result{}, err
	}
	eip.Status.UsedBy = names(users)
	if len(users) != 0 {
		var used []string
		for _, u := range users {
			used = append(used, u.Kind+" "+u.Name)
		}
		return wait(netv1.ReasonInUse, "used by "+strings.Join(used, ", "))
	}
	if dry {
		return wait(netv1.ReasonNotProgrammed, "dry run: the rows stay")
	}
	owner := ownerOf(eip)
	if err := errors.Join(r.removeForwards(r.deps.NB, owner), r.writeNATs(ctx, eip, nil, false)); err != nil {
		return ctrl.Result{}, err
	}
	if name := eip.Status.ExternalNetwork; name != "" {
		network := &netv1.ExternalNetwork{}
		if err := r.client.Get(ctx, types.NamespacedName{Name: name}, network); client.IgnoreNotFound(err) != nil {
			return ctrl.Result{}, err
		}
		if network.Status.OVNName != "" {
			r.deps.Addresses.Release(network.Status.OVNName, claimKey(eip))
		}
	}
	controllerutil.RemoveFinalizer(eip, netv1.Finalizer)
	err = r.client.Patch(ctx, eip, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
	return ctrl.Result{}, client.IgnoreNotFound(err)
}
