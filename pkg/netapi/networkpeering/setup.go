// Package networkpeering connects the Networks of each NetworkPeering.
package networkpeering

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
)

// From init, so that the Network controller sees it however the controllers are ordered.
// Setup replaces it with one that reads the configuration.
func init() {
	register(Parts)
}

func register(parts netapi.Contributor) {
	netapi.RegisterContributor("networkpeering", parts, &netv1.NetworkPeering{}, &netv1.Network{}, &netv1.InternetGateway{}, &netv1.ElasticIP{})
}

// Setup adds the controller to the manager.
func Setup(mgr manager.Manager, d *netapi.Deps) error {
	r := &reconciler{client: mgr.GetClient(), live: mgr.GetAPIReader(), deps: d}
	register(func(ctx context.Context, c client.Reader, n *netv1.Network) (netapi.RouterParts, error) {
		return partsWith(ctx, c, n, d.Config())
	})
	// One object can change the verdict of any other: a second side, an older holder of a
	// range, a route that is in the way. Only changes that can do that count.
	enqueue := func(keep func(*netv1.NetworkPeering) bool) handler.EventHandler {
		return handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, _ client.Object) []reconcile.Request {
			var list netv1.NetworkPeeringList
			if err := r.client.List(ctx, &list); err != nil {
				log.FromContext(ctx).Error(err, "list NetworkPeerings")
				return nil
			}
			var requests []reconcile.Request
			for i := range list.Items {
				if p := &list.Items[i]; keep == nil || keep(p) {
					requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(p)})
				}
			}
			return requests
		})
	}
	all, defaults := enqueue(nil), enqueue(takesDefault)
	return builder.ControllerManagedBy(mgr).Named("networkpeering").
		For(&netv1.NetworkPeering{}).
		Watches(&netv1.NetworkPeering{}, all, changed(peeringMatters)).
		Watches(&netv1.Network{}, all, changed(networkMatters)).
		Watches(&netv1.InternetGateway{}, all, changed(specChanged)).
		// A target's permission or switch ownership can change without an ElasticIP edit.
		Watches(&netv1.ElasticIP{}, defaults, changed(specChanged)).
		Watches(&netv1.PrivateIP{}, defaults, changed(specChanged)).
		Watches(&fabricv1.IP{}, defaults, changed(specChanged)).
		Watches(&corev1.Namespace{}, defaults, builder.WithPredicates(predicate.LabelChangedPredicate{})).
		Watches(&netv1.Subnet{}, defaults, changed(subnetMatters)).
		Watches(&fabricv1.Subnet{}, defaults, builder.WithPredicates(predicate.Or[client.Object](predicate.GenerationChangedPredicate{}, predicate.LabelChangedPredicate{}))).
		Watches(&fabricv1.Vpc{}, all, changed(vpcMatters)).
		Complete(r)
}

func changed(matters func(before, after client.Object) bool) builder.WatchesOption {
	return builder.WithPredicates(predicate.Funcs{UpdateFunc: func(e event.UpdateEvent) bool {
		return !e.ObjectOld.GetDeletionTimestamp().Equal(e.ObjectNew.GetDeletionTimestamp()) || matters(e.ObjectOld, e.ObjectNew)
	}})
}

func peeringMatters(before, after client.Object) bool {
	a, aok := before.(*netv1.NetworkPeering)
	b, bok := after.(*netv1.NetworkPeering)
	return !aok || !bok || a.Generation != b.Generation || a.Status.ConnectCIDR != b.Status.ConnectCIDR || !slices.Equal(a.Status.Routes, b.Status.Routes)
}

func networkMatters(before, after client.Object) bool {
	a, aok := before.(*netv1.Network)
	b, bok := after.(*netv1.Network)
	if !aok || !bok || a.Generation != b.Generation || a.Status.OVNName != b.Status.OVNName ||
		!slices.Equal(a.Status.AcceptedCIDRs, b.Status.AcceptedCIDRs) || !maps.Equal(a.Annotations, b.Annotations) {
		return true
	}
	return meta.IsStatusConditionFalse(a.Status.Conditions, netv1.ConditionAccepted) != meta.IsStatusConditionFalse(b.Status.Conditions, netv1.ConditionAccepted)
}

// Ignore address counters, which change with every pod.
func subnetMatters(before, after client.Object) bool {
	a, aok := before.(*netv1.Subnet)
	b, bok := after.(*netv1.Subnet)
	if !aok || !bok || a.Generation != b.Generation || a.Status.OVNName != b.Status.OVNName ||
		a.Annotations[netv1.AnnotationRecordName] != b.Annotations[netv1.AnnotationRecordName] {
		return true
	}
	return meta.IsStatusConditionFalse(a.Status.Conditions, netv1.ConditionAccepted) != meta.IsStatusConditionFalse(b.Status.Conditions, netv1.ConditionAccepted)
}

func specChanged(before, after client.Object) bool {
	return before.GetGeneration() != after.GetGeneration()
}

// vpcMatters leaves out the spec: the Network controller writes it from what is decided here.
func vpcMatters(before, after client.Object) bool {
	a, aok := before.(*fabricv1.Vpc)
	b, bok := after.(*fabricv1.Vpc)
	return !aok || !bok || !slices.Equal(a.Status.VpcPeerings, b.Status.VpcPeerings)
}

// reconciler writes only the status. It runs one at a time and reads the NetworkPeerings
// from the API server before it gives out a connect range, so two pairs cannot take the same.
type reconciler struct {
	client client.Client
	live   client.Reader
	deps   *netapi.Deps
}

func (r *reconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	err := r.reconcile(ctx, req, r.client)
	if errors.Is(err, errStale) {
		err = r.reconcile(ctx, req, r.live)
	}
	return reconcile.Result{}, err
}

// errStale says that the cache is not enough to decide.
var errStale = errors.New("a new connect range needs the NetworkPeerings of the API server")

func (r *reconciler) reconcile(ctx context.Context, req reconcile.Request, peerings client.Reader) error {
	s, err := load(ctx, peerings, r.client, r.deps.Config(), nil)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(s.peerings, func(p *netv1.NetworkPeering) bool { return client.ObjectKeyFromObject(p) == req.NamespacedName })
	if i < 0 {
		return nil
	}
	p := s.peerings[i].DeepCopy()
	if err := r.resolve(s, p, peerings == r.live); err != nil {
		return err
	}
	return netapi.Publish(ctx, r.client, p, s.peerings[i])
}

// resolve sets the status of p. live says that s has the NetworkPeerings of the API server.
func (r *reconciler) resolve(s *snapshot, p *netv1.NetworkPeering, live bool) error {
	status, generation := &p.Status, p.Generation
	clearLink := func() { status.Phase, status.ConnectCIDR, status.Routes = "", "", nil }
	refuse := func(reason, message string) {
		clearLink()
		netapi.Refuse(&status.Status, generation, reason, message)
	}

	local, remote, k := localOf(p), remoteOf(p), pairOf(p)
	if local == remote {
		refuse(netv1.ReasonInvalid, "a Network cannot peer with itself")
		return nil
	}
	if first := s.side(local, remote); first.Name != p.Name {
		refuse(netv1.ReasonConflict, "the NetworkPeering "+first.Name+" already peers these Networks")
		return nil
	}
	if s.networks[local] == nil {
		refuse(netv1.ReasonRefNotFound, "the Network "+local.Name+" does not exist")
		return nil
	}
	if local.Namespace == remote.Namespace && s.networks[remote] == nil {
		refuse(netv1.ReasonRefNotFound, "the Network "+remote.Name+" does not exist")
		return nil
	}
	// Until the other side agrees, nothing here depends on its Network, not even whether it exists.
	if !s.agreed(k) {
		clearLink()
		status.Phase = netv1.PeeringPendingAcceptance
		netapi.Accept(&status.Status, generation)
		netapi.NotReady(&status.Status, generation, netv1.ReasonPending,
			fmt.Sprintf("waiting for a NetworkPeering of the Network %s that names %s", remote, local))
		return nil
	}
	vpcs, _, ok := s.vpcsOf(k)
	if !ok {
		// Nothing is routed. The connect range stays for the return of the Network.
		status.Phase, status.Routes = "", nil
		netapi.Accept(&status.Status, generation)
		netapi.NotReady(&status.Status, generation, netv1.ReasonRefNotFound, "a Network of the peering does not exist or is not accepted")
		return nil
	}

	var next *fresh
	cidr, connected := s.held(k, vpcs)
	if !connected {
		if !live {
			return errStale
		}
		if overlap := s.overlap(k, local); overlap != "" {
			refuse(netv1.ReasonCIDROverlap, overlap)
			return nil
		}
		if cidr, ok = s.allocate(r.deps.Config().PeeringRange); !ok {
			refuse(netv1.ReasonAddressExhausted, "no connect range is free in "+r.deps.Config().PeeringRange)
			return nil
		}
		next = &fresh{pair: k, cidr: cidr}
	}

	links := s.links(next)
	i := slices.IndexFunc(links, func(l link) bool { return l.pair == k })
	side := slices.Index(k[:], local)
	own := links[i].ends[side]
	skipped, skipReason := own.skipped, own.reason
	// Without an object of the other side, this one speaks for both routers.
	if other := links[i].ends[1-side]; s.side(remote, local) == nil {
		skipped, skipReason = append(skipped, other.skipped...), cmp.Or(skipReason, other.reason)
	}

	status.Phase = netv1.PeeringActive
	status.ConnectCIDR = cidr.String()
	status.Routes = own.imports
	netapi.Accept(&status.Status, generation)
	switch {
	case links[i].frozen:
		netapi.NotReady(&status.Status, generation, netv1.ReasonRefNotFound, "a Network of the peering is not accepted: the peering keeps only existing routes still permitted by both sides")
	case len(skipped) > 0:
		// Tearing down what carries traffic is worse than the lost route.
		message := strings.Join(skipped, "; ")
		r.deps.Recorder.Event(p, corev1.EventTypeWarning, skipReason, message)
		netapi.NotReady(&status.Status, generation, skipReason, message)
	case s.programmed(vpcs):
		netapi.Ready(&status.Status, generation)
	default:
		netapi.NotReady(&status.Status, generation, netv1.ReasonPending, "waiting for both routers to have the peering")
	}
	return nil
}

// programmed says whether the engine reports the peering on both routers.
func (s *snapshot) programmed(vpcs [2]string) bool {
	for i := range vpcs {
		vpc := s.vpcs[vpcs[i]]
		if vpc == nil || !slices.Contains(vpc.Status.VpcPeerings, vpcs[1-i]) {
			return false
		}
	}
	return true
}
