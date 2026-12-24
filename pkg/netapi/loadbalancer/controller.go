package loadbalancer

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
)

// The southbound database has the state of the health checks and nothing watches it.
const healthPeriod = 10 * time.Second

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

func unbuiltTargets(context.Context, client.Client, *netapi.Deps, *netv1.LoadBalancer, netv1.Listener) (string, []netapi.Backend, map[string]string, error) {
	return "", nil, nil, netapi.NotBuilt("netapi/loadbalancer targets")
}

func unbuiltInternal(context.Context, client.Client, *netapi.Deps, *netv1.LoadBalancer) ([]string, string, error) {
	return nil, "", netapi.NotBuilt("netapi/loadbalancer internal frontend")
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
		Watches(&netv1.Network{}, r.enqueue(allBalancers)).
		Watches(&netv1.Subnet{}, r.enqueue(allBalancers))
	if p.watch != nil {
		p.watch(b)
	}
	return b.Complete(r)
}

func allBalancers(client.Object, *netv1.LoadBalancer) bool { return true }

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
	if !lb.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, r.finalize(ctx, lb)
	}
	if controllerutil.AddFinalizer(lb, netv1.Finalizer) {
		if err := r.client.Update(ctx, lb); err != nil {
			return ctrl.Result{}, err
		}
	}

	before := lb.DeepCopy()
	result, err := r.program(ctx, lb)
	// The internal frontend writes its claim to the status while it runs.
	before.ResourceVersion = lb.ResourceVersion
	var refusal *netapi.Refusal
	var wait *pending
	switch {
	case errors.As(err, &refusal):
		netapi.Refuse(&lb.Status.Status, lb.Generation, refusal.Reason, refusal.Message)
	case errors.As(err, &wait):
		netapi.Accept(&lb.Status.Status, lb.Generation)
		netapi.NotReady(&lb.Status.Status, lb.Generation, wait.reason, wait.message)
	case errors.Is(err, netapi.ErrNotBuilt):
		netapi.Accept(&lb.Status.Status, lb.Generation)
		netapi.NotReady(&lb.Status.Status, lb.Generation, netv1.ReasonNotProgrammed, err.Error())
	case err != nil:
		return ctrl.Result{}, err
	}
	return result, netapi.Publish(ctx, r.client, lb, before)
}

func (r *reconciler) finalize(ctx context.Context, lb *netv1.LoadBalancer) error {
	if !controllerutil.ContainsFinalizer(lb, netv1.Finalizer) {
		return nil
	}
	if err := r.deps.Program.Remove(ctx, ownerOf(lb)); err != nil {
		return err
	}
	if lb.Spec.Frontend.Internal != nil && r.parts.release != nil {
		if err := r.parts.release(ctx, r.client, r.deps, lb); err != nil {
			return err
		}
	}
	controllerutil.RemoveFinalizer(lb, netv1.Finalizer)
	return client.IgnoreNotFound(r.client.Update(ctx, lb))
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

func (r *reconciler) program(ctx context.Context, lb *netv1.LoadBalancer) (ctrl.Result, error) {
	var front frontend
	var err error
	if lb.Spec.Frontend.ElasticIPRef != nil {
		front, err = r.public(ctx, lb)
	} else {
		front.Addresses, front.Router, err = r.parts.internal(ctx, r.client, r.deps, lb)
	}
	if err != nil {
		var refusal *netapi.Refusal
		if errors.As(err, &refusal) {
			return ctrl.Result{}, r.withdraw(ctx, lb, err)
		}
		return ctrl.Result{}, err
	}
	if len(front.Addresses) == 0 {
		return ctrl.Result{}, &pending{netv1.ReasonPending, "the frontend has no address yet"}
	}
	lb.Status.Address = front.Addresses[0]

	resolved, router, err := r.resolve(ctx, lb, front.Router)
	if err != nil {
		return ctrl.Result{}, err
	}
	network, switches, err := r.place(ctx, router)
	if err != nil {
		return ctrl.Result{}, err
	}
	rows, err := rowsOf(lb, front.Addresses, resolved, router, switches)
	if err != nil {
		return ctrl.Result{}, err
	}
	if err := r.deps.Program.Apply(ctx, ownerOf(lb), nil, rows); err != nil {
		var refusal *netapi.Refusal
		if errors.As(err, &refusal) {
			// Another object has the address until it lets go of it.
			return ctrl.Result{RequeueAfter: healthPeriod}, &pending{refusal.Reason, refusal.Message}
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
	lb.Status.Listeners = listenerStatus(lb, front.Addresses, resolved, health)

	if front.ExternalNetwork != "" && network != nil {
		if err := r.announce(ctx, network, front); err != nil {
			return result, err
		}
	}
	netapi.Accept(&lb.Status.Status, lb.Generation)
	netapi.Ready(&lb.Status.Status, lb.Generation)
	return result, nil
}

// resolve returns the targets of each listener and the one router that serves them.
func (r *reconciler) resolve(ctx context.Context, lb *netv1.LoadBalancer, router string) ([]targets, string, error) {
	out := make([]targets, len(lb.Spec.Listeners))
	for i, listener := range lb.Spec.Listeners {
		on, backends, sources, err := r.parts.targets(ctx, r.client, r.deps, lb, listener)
		if err != nil {
			// The rows stay: a refusal of a target must not cut the connections.
			return nil, "", err
		}
		if len(backends) != 0 {
			if router != "" && on != router {
				return nil, "", &netapi.Refusal{Reason: netv1.ReasonInvalid, Message: "the targets are on another Network than the rest of the balancer"}
			}
			router = on
		}
		out[i] = targets{Backends: backends, SourceIP: sources}
	}
	return out, router, nil
}

// place returns the Network of the router and the switches of its Subnets. A balancer is
// on the switches too, so that pods of the Network reach the address.
func (r *reconciler) place(ctx context.Context, router string) (*netv1.Network, []string, error) {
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

// announce makes the address reachable once the router is on its ExternalNetwork, which the
// Network controller sees to.
func (r *reconciler) announce(ctx context.Context, network *netv1.Network, front frontend) error {
	if !slices.ContainsFunc(network.Status.ExternalAddresses, func(a netv1.ExternalAddress) bool {
		return a.ExternalNetwork == front.ExternalNetwork
	}) {
		return &pending{netv1.ReasonPending, "waiting for the router of Network " + network.Name + " on " + front.ExternalNetwork}
	}
	external := &netv1.ExternalNetwork{}
	if err := r.client.Get(ctx, client.ObjectKey{Name: front.ExternalNetwork}, external); err != nil {
		return err
	}
	if !meta.IsStatusConditionTrue(external.Status.Conditions, netv1.ConditionAccepted) || external.Status.OVNName == "" {
		return &pending{netv1.ReasonPending, "ExternalNetwork " + external.Name + " is not ready"}
	}
	for _, value := range front.Addresses {
		address, err := netip.ParseAddr(value)
		if err != nil {
			return err
		}
		if err := r.deps.Router.Announce(network.Status.OVNName, external.Status.OVNName, address); err != nil {
			return err
		}
	}
	return nil
}
