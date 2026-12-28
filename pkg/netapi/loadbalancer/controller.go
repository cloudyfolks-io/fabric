package loadbalancer

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/handoff/route"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
)

// The southbound database has the state of the health checks and nothing watches it.
const healthPeriod = 10 * time.Second

// The programmer reads the whole database for each balancer, so one must not queue behind
// all the others.
const workers = 4

// targets are the backends of one listener.
type targets struct {
	Backends []netapi.Backend
	SourceIP map[string]string
}

// frontend is where the clients of a balancer connect.
type frontend struct {
	Addresses []string
	// Router serves the addresses. Empty means the router of the targets.
	Router string
	// ExternalNetwork is the ExternalNetwork of a public address.
	ExternalNetwork string
	// Listeners are those that may have a public address, Conflict is why others may not.
	Listeners []netv1.Listener
	Conflict  error
}

// parts are what the controller takes from the targets and the internal frontend.
type parts struct {
	// targets returns the router that the targets of a listener are on, the backends and
	// where the health check of each comes from, by backend address.
	targets func(context.Context, client.Client, *netapi.Deps, *netv1.LoadBalancer, netv1.Listener) (string, []netapi.Backend, map[string]string, error)
	// internal returns the addresses of an internal frontend and their router, or nothing
	// while it has to wait. It keeps the address in the status, which is the claim.
	internal func(context.Context, client.Client, *netapi.Deps, *netv1.LoadBalancer) ([]string, string, error)
	// release gives back what internal took. It may be nil.
	release func(context.Context, client.Reader, *netapi.Deps, *netv1.LoadBalancer) error
	// watch adds the watches of both. It may be nil.
	watch func(*builder.Builder)
}

// pending says why a balancer that is accepted is not programmed yet. Its rows stay.
type pending struct {
	reason, message string
}

func (p *pending) Error() string {
	return p.reason + ": " + p.message
}

type reconciler struct {
	client client.Client
	deps   *netapi.Deps
	parts  parts
}

func add(mgr manager.Manager, d *netapi.Deps, p parts) error {
	r := &reconciler{client: mgr.GetClient(), deps: d, parts: p}
	b := ctrl.NewControllerManagedBy(mgr).Named("loadbalancer").
		For(&netv1.LoadBalancer{}).
		// Balancers of one address take ports from each other.
		Watches(&netv1.LoadBalancer{}, r.enqueue(func(changed client.Object, lb *netv1.LoadBalancer) bool {
			return lb.Namespace == changed.GetNamespace() && lb.Spec.Frontend.ElasticIPRef != nil
		})).
		Watches(&netv1.ElasticIP{}, r.enqueue(func(changed client.Object, lb *netv1.LoadBalancer) bool {
			ref := lb.Spec.Frontend.ElasticIPRef
			return lb.Namespace == changed.GetNamespace() && ref != nil && ref.Name == changed.GetName()
		})).
		Watches(&netv1.Network{}, r.enqueue(allBalancers), changedIn(func(n *netv1.Network) []any {
			return []any{n.Status.OVNName, n.Status.Subnets, n.Status.ExternalAddresses, n.Status.Conditions}
		})).
		// The address counts of a Subnet change with every pod.
		Watches(&netv1.Subnet{}, r.enqueue(allBalancers), changedIn(func(s *netv1.Subnet) []any {
			return []any{s.Spec.NetworkRef, s.Status.OVNName, s.Status.Conditions}
		})).
		WithOptions(controller.Options{MaxConcurrentReconciles: workers})
	if p.watch != nil {
		p.watch(b)
	}
	return b.Complete(r)
}

func allBalancers(client.Object, *netv1.LoadBalancer) bool { return true }

// changedIn passes the updates that change what a balancer reads of an object.
func changedIn[T client.Object](read func(T) []any) builder.WatchesOption {
	return builder.WithPredicates(predicate.Funcs{UpdateFunc: func(e event.UpdateEvent) bool {
		before, ok := e.ObjectOld.(T)
		after, also := e.ObjectNew.(T)
		return !ok || !also || !equality.Semantic.DeepEqual(read(before), read(after))
	}})
}

func (r *reconciler) enqueue(affects func(client.Object, *netv1.LoadBalancer) bool) handler.EventHandler {
	return handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, changed client.Object) []reconcile.Request {
		var list netv1.LoadBalancerList
		if err := r.client.List(ctx, &list); err != nil {
			ctrl.LoggerFrom(ctx).Error(err, "list the load balancers")
			return nil
		}
		var requests []reconcile.Request
		for i := range list.Items {
			if affects(changed, &list.Items[i]) {
				requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&list.Items[i])})
			}
		}
		return requests
	})
}

func ownerOf(lb *netv1.LoadBalancer) netapi.Owner {
	return netapi.Owner{Kind: "LoadBalancer", Namespace: lb.Namespace, Name: lb.Name, UID: lb.UID}
}

// Reconcile makes the load balancer rows of one LoadBalancer.
func (r *reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	lb := &netv1.LoadBalancer{}
	if err := r.client.Get(ctx, req.NamespacedName, lb); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	dry := r.deps.Config().DryRun
	if !lb.DeletionTimestamp.IsZero() {
		return r.finalize(ctx, lb, dry)
	}
	if !dry && controllerutil.AddFinalizer(lb, netv1.Finalizer) {
		if err := r.client.Update(ctx, lb); err != nil {
			return ctrl.Result{}, err
		}
	}

	before := lb.DeepCopy()
	result, err := r.program(ctx, lb, dry)
	// The internal frontend writes its claim to the status while it runs.
	before.ResourceVersion = lb.ResourceVersion
	var refusal *netapi.Refusal
	var wait *pending
	switch {
	case errors.As(err, &refusal):
		netapi.Refuse(&lb.Status.Status, lb.Generation, refusal.Reason, refusal.Message)
		// An address becomes free without a change that is watched.
		if refusal.Reason == netv1.ReasonAddressExhausted || refusal.Reason == netv1.ReasonAddressInUse {
			result.RequeueAfter = healthPeriod
		}
	case errors.As(err, &wait):
		netapi.Accept(&lb.Status.Status, lb.Generation)
		netapi.NotReady(&lb.Status.Status, lb.Generation, wait.reason, wait.message)
		// Not everything that is waited for is watched.
		result.RequeueAfter = healthPeriod
	case errors.Is(err, netapi.ErrNotBuilt):
		netapi.Accept(&lb.Status.Status, lb.Generation)
		netapi.NotReady(&lb.Status.Status, lb.Generation, netv1.ReasonNotProgrammed, err.Error())
	case err != nil:
		return ctrl.Result{}, err
	case dry:
		netapi.Accept(&lb.Status.Status, lb.Generation)
		netapi.NotReady(&lb.Status.Status, lb.Generation, netv1.ReasonNotProgrammed, "dry run: nothing is written")
	default:
		netapi.Accept(&lb.Status.Status, lb.Generation)
		netapi.Ready(&lb.Status.Status, lb.Generation)
	}
	// Nothing watches the end of the dry run.
	if dry {
		result.RequeueAfter = healthPeriod
	}
	return result, netapi.Publish(ctx, r.client, lb, before)
}

func (r *reconciler) finalize(ctx context.Context, lb *netv1.LoadBalancer, dry bool) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(lb, netv1.Finalizer) {
		return ctrl.Result{}, nil
	}
	if dry {
		before := lb.DeepCopy()
		netapi.NotReady(&lb.Status.Status, lb.Generation, netv1.ReasonNotProgrammed, "dry run: the rows stay")
		return ctrl.Result{RequeueAfter: healthPeriod}, netapi.Publish(ctx, r.client, lb, before)
	}
	if err := r.deps.Program.Remove(ctx, ownerOf(lb)); err != nil {
		return ctrl.Result{}, err
	}
	if lb.Spec.Frontend.Internal != nil && r.parts.release != nil {
		if err := r.parts.release(ctx, r.client, r.deps, lb); err != nil {
			return ctrl.Result{}, err
		}
	}
	controllerutil.RemoveFinalizer(lb, netv1.Finalizer)
	return ctrl.Result{}, client.IgnoreNotFound(r.client.Update(ctx, lb))
}

// withdraw takes the rows of a balancer that may not have its frontend.
func (r *reconciler) withdraw(ctx context.Context, lb *netv1.LoadBalancer, refusal error) error {
	if err := r.deps.Program.Remove(ctx, ownerOf(lb)); err != nil {
		return err
	}
	// The address of an internal frontend in the status is its claim.
	if lb.Spec.Frontend.Internal == nil {
		lb.Status.Address = ""
	}
	lb.Status.Listeners = nil
	return refusal
}

// program writes the rows and the status. A refusal can come with rows: those of the
// listeners that it is not about.
func (r *reconciler) program(ctx context.Context, lb *netv1.LoadBalancer, dry bool) (ctrl.Result, error) {
	var front frontend
	var err error
	served := lb.DeepCopy()
	switch {
	case lb.Spec.Frontend.ElasticIPRef != nil:
		front, err = r.public(ctx, lb)
		served.Spec.Listeners = front.Listeners
	case dry && lb.Status.Address == "":
		// The internal frontend keeps a new address in the status.
		return ctrl.Result{}, nil
	default:
		front.Addresses, front.Router, err = r.parts.internal(ctx, r.client, r.deps, lb)
	}
	if err != nil {
		if _, ok := errors.AsType[*netapi.Refusal](err); ok {
			return ctrl.Result{}, r.withdraw(ctx, lb, err)
		}
		return ctrl.Result{}, err
	}
	if len(front.Addresses) == 0 {
		return ctrl.Result{}, &pending{netv1.ReasonPending, "the frontend has no address yet"}
	}
	lb.Status.Address = front.Addresses[0]

	resolved, router, problem, err := r.resolve(ctx, served, front.Router)
	if err != nil {
		return ctrl.Result{}, err
	}
	problem = cmp.Or(front.Conflict, problem)
	var pool, carrier *netv1.ExternalNetwork
	var carrierErr error
	if front.ExternalNetwork != "" && router != "" {
		pool, carrier, carrierErr = r.carrier(ctx, front.ExternalNetwork)
	}
	routedVIP := carrier != nil && route.Reserved(carrier.Status.OVNName)
	network, switches, err := r.place(ctx, router, routedVIP)
	if err != nil {
		return ctrl.Result{}, err
	}
	rows, err := rowsOf(served, front.Addresses, resolved, router, switches)
	if err != nil {
		return ctrl.Result{}, err
	}
	// Empty plans must withdraw old listeners even if the carrier is gone.
	if len(rows) != 0 && route.Enabled() {
		if carrierErr != nil {
			return ctrl.Result{}, carrierErr
		}
		if carrier != nil && carrier.Status.OVNName == "" {
			return ctrl.Result{}, &pending{netv1.ReasonPending, "waiting for the carrier " + carrier.Name}
		}
		if routedVIP {
			defer netapi.LockHandoffClaim(lb.Namespace, lb.Spec.Frontend.ElasticIPRef.Name)()
			leg, err := netapi.PublicHandoff(r.deps.NB, router, pool, carrier)
			if err != nil {
				return ctrl.Result{}, &pending{netv1.ReasonPending, err.Error()}
			}
			for _, address := range front.Addresses {
				if err := netapi.CheckHandoffListener(ctx, r.deps.NB, router, leg, address, ownerOf(lb)); err != nil {
					return ctrl.Result{}, &pending{netv1.ReasonPending, err.Error()}
				}
			}
		}
	}
	if err := r.deps.Program.Apply(ctx, ownerOf(lb), nil, rows); err != nil {
		if refusal, ok := errors.AsType[*netapi.Refusal](err); ok {
			// Another object has the address until it lets go of it.
			return ctrl.Result{}, &pending{refusal.Reason, refusal.Message}
		}
		return ctrl.Result{}, err
	}

	result := ctrl.Result{}
	if slices.ContainsFunc(rows, func(row netapi.LB) bool { return row.Check != nil }) {
		result.RequeueAfter = healthPeriod
	}
	health, err := r.deps.Program.Health(ctx, ownerOf(lb))
	if err != nil {
		return ctrl.Result{}, err
	}
	lb.Status.Listeners = listenerStatus(served, front.Addresses, resolved, health)

	if carrierErr != nil {
		return result, carrierErr
	}
	if !routedVIP && carrier != nil && network != nil {
		if err := r.announce(network, carrier, front, dry); err != nil {
			return result, err
		}
	}
	return result, problem
}

// resolve returns the targets of each listener and the one router that serves them. It
// takes out of lb the listeners whose targets are not permitted and returns why.
func (r *reconciler) resolve(ctx context.Context, lb *netv1.LoadBalancer, router string) ([]targets, string, error, error) {
	var out []targets
	var served []netv1.Listener
	var problem error
	for _, listener := range lb.Spec.Listeners {
		on, backends, sources, err := r.parts.targets(ctx, r.client, r.deps, lb, listener)
		if err != nil {
			var refusal *netapi.Refusal
			// Every other failure passes, so the rows stay until then.
			if !errors.As(err, &refusal) || refusal.Reason != netv1.ReasonInvalid {
				return nil, "", nil, err
			}
			problem = err
		}
		if len(backends) != 0 {
			if router != "" && on != router {
				problem = &netapi.Refusal{Reason: netv1.ReasonInvalid, Message: fmt.Sprintf("the targets of %d/%s are on another Network than the rest of the balancer", listener.Port, protocolOf(listener))}
				continue
			}
			router = on
		} else if err != nil {
			continue
		}
		served = append(served, listener)
		out = append(out, targets{Backends: backends, SourceIP: sources})
	}
	lb.Spec.Listeners = served
	return out, router, problem, nil
}

// place returns the Network of the router and the switches of its Subnets. A balancer is
// on the switches too, so that pods of the Network reach the address.
func (r *reconciler) place(ctx context.Context, router string, routedVIP bool) (*netv1.Network, []string, error) {
	if router == "" {
		return nil, nil, nil
	}
	var networks netv1.NetworkList
	if err := r.client.List(ctx, &networks); err != nil {
		return nil, nil, err
	}
	i := slices.IndexFunc(networks.Items, func(n netv1.Network) bool { return n.Status.OVNName == router })
	if i < 0 {
		return nil, nil, &pending{netv1.ReasonPending, "no Network has the router " + router}
	}
	network := &networks.Items[i]
	if routedVIP {
		// The edge only accepts a public VIP on the approved router.
		// Program.Apply also removes existing switch attachments.
		return network, nil, nil
	}
	var switches []string
	for _, ref := range network.Status.Subnets {
		subnet := &netv1.Subnet{}
		if err := r.client.Get(ctx, client.ObjectKey{Namespace: ref.Namespace, Name: ref.Name}, subnet); err != nil {
			if client.IgnoreNotFound(err) != nil {
				return nil, nil, err
			}
			continue
		}
		if subnet.Status.OVNName == "" {
			continue
		}
		exists, err := r.deps.NB.LogicalSwitchExists(subnet.Status.OVNName)
		if err != nil {
			return nil, nil, err
		}
		if exists {
			switches = append(switches, subnet.Status.OVNName)
		}
	}
	slices.Sort(switches)
	return network, switches, nil
}

// rowsOf is one row for each address and listener that has a target of its family.
func rowsOf(lb *netv1.LoadBalancer, addresses []string, resolved []targets, router string, switches []string) ([]netapi.LB, error) {
	var rows []netapi.LB
	for _, value := range addresses {
		address, err := netip.ParseAddr(value)
		if err != nil {
			return nil, fmt.Errorf("frontend address: %w", err)
		}
		for i, listener := range lb.Spec.Listeners {
			backends := sameFamily(resolved[i].Backends, address)
			if len(backends) == 0 {
				continue
			}
			rows = append(rows, netapi.LB{
				Router:           router,
				Switches:         switches,
				VIP:              vip(value, listener.Port),
				Protocol:         string(protocolOf(listener)),
				Backends:         backends,
				ClientIPAffinity: listener.SessionAffinity == netv1.SessionAffinityClientIP,
				Check:            checkOf(listener, resolved[i].SourceIP),
			})
		}
	}
	return rows, nil
}

func vip(address string, port int32) string {
	return net.JoinHostPort(address, strconv.Itoa(int(port)))
}

func protocolOf(l netv1.Listener) netv1.ForwardProtocol {
	if l.Protocol == "" {
		return netv1.ProtocolTCP
	}
	return l.Protocol
}

func sameFamily(backends []netapi.Backend, address netip.Addr) []netapi.Backend {
	var out []netapi.Backend
	for _, b := range backends {
		if a, err := netip.ParseAddr(b.Address); err == nil && a.Is4() == address.Is4() {
			out = append(out, b)
		}
	}
	return out
}

// checkOf is the health check of a listener. OVN checks TCP and UDP only.
func checkOf(l netv1.Listener, sources map[string]string) *netapi.Check {
	h := l.HealthCheck
	if (h.Enabled != nil && !*h.Enabled) || protocolOf(l) == netv1.ProtocolSCTP {
		return nil
	}
	return &netapi.Check{
		Interval: h.IntervalSeconds,
		Timeout:  h.TimeoutSeconds,
		Success:  h.SuccessThreshold,
		Failure:  h.FailureThreshold,
		SourceIP: sources,
	}
}

// listenerStatus counts the targets of each listener on the first address of their family.
func listenerStatus(lb *netv1.LoadBalancer, addresses []string, resolved []targets, health map[string]netapi.HealthCount) []netv1.ListenerStatus {
	out := make([]netv1.ListenerStatus, len(lb.Spec.Listeners))
	for i, listener := range lb.Spec.Listeners {
		out[i] = netv1.ListenerStatus{Port: listener.Port, Protocol: protocolOf(listener), Total: int32(len(resolved[i].Backends))} // #nosec G115 -- at most the pods of a cluster
		for _, address := range addresses {
			if count, ok := health[vip(address, listener.Port)+"/"+string(protocolOf(listener))]; ok {
				out[i].Healthy, out[i].Total = count.Healthy, count.Total
				break
			}
		}
	}
	return out
}

func (r *reconciler) carrier(ctx context.Context, external string) (*netv1.ExternalNetwork, *netv1.ExternalNetwork, error) {
	pool := &netv1.ExternalNetwork{}
	if err := r.client.Get(ctx, client.ObjectKey{Name: external}, pool); err != nil {
		return nil, nil, err
	}
	carrier := pool
	if ref := pool.Spec.BGPTransitRef; pool.Spec.Announce == netv1.AnnounceBGP && ref != nil {
		carrier = &netv1.ExternalNetwork{}
		if err := r.client.Get(ctx, client.ObjectKey{Name: ref.Name}, carrier); err != nil {
			if client.IgnoreNotFound(err) != nil {
				return nil, nil, err
			}
			return nil, nil, &pending{netv1.ReasonPending, "there is no transit ExternalNetwork " + ref.Name}
		}
	}
	return pool, carrier, nil
}

// The handoff edge answers for routed VIPs on the DC link. All other
// frontends use the normal announcement on their carrier.
func (r *reconciler) announce(network *netv1.Network, carrier *netv1.ExternalNetwork, front frontend, dry bool) error {
	if !slices.ContainsFunc(network.Status.ExternalAddresses, func(a netv1.ExternalAddress) bool {
		return a.ExternalNetwork == carrier.Name
	}) {
		return &pending{netv1.ReasonPending, "waiting for the router of Network " + network.Name + " on " + carrier.Name}
	}
	if !meta.IsStatusConditionTrue(carrier.Status.Conditions, netv1.ConditionAccepted) || carrier.Status.OVNName == "" {
		return &pending{netv1.ReasonPending, "ExternalNetwork " + carrier.Name + " is not ready"}
	}
	if dry {
		return nil
	}
	for _, value := range front.Addresses {
		address, err := netip.ParseAddr(value)
		if err != nil {
			return err
		}
		if err := r.deps.Router.Announce(network.Status.OVNName, carrier.Status.OVNName, address); err != nil {
			return err
		}
	}
	return nil
}
