// Package networkpeering connects the Networks of each NetworkPeering.
package networkpeering

import (
	"context"
	"fmt"
	"slices"

	corev1 "k8s.io/api/core/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
)

// From init, so that the Network controller sees it however the controllers are ordered.
func init() {
	netapi.RegisterContributor("networkpeering", Parts, &netv1.NetworkPeering{}, &netv1.Network{})
}

// Setup adds the controller to the manager.
func Setup(mgr manager.Manager, d *netapi.Deps) error {
	r := &reconciler{client: mgr.GetClient(), live: mgr.GetAPIReader(), deps: d}
	// One object can change the verdict of any other: a second side, an older holder of a
	// range, a route that is in the way.
	all := handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, _ client.Object) []reconcile.Request {
		var list netv1.NetworkPeeringList
		if err := r.client.List(ctx, &list); err != nil {
			ctrl.LoggerFrom(ctx).Error(err, "list NetworkPeerings")
			return nil
		}
		requests := make([]reconcile.Request, len(list.Items))
		for i := range list.Items {
			requests[i] = reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&list.Items[i])}
		}
		return requests
	})
	return ctrl.NewControllerManagedBy(mgr).Named("networkpeering").
		For(&netv1.NetworkPeering{}).
		Watches(&netv1.NetworkPeering{}, all).
		Watches(&netv1.Network{}, all).
		Watches(&fabricv1.Vpc{}, all).
		Complete(r)
}

// reconciler writes only the status. It runs one at a time and reads the NetworkPeerings
// from the API server, so two pairs cannot take the same connect range.
type reconciler struct {
	client client.Client
	live   client.Reader
	deps   *netapi.Deps
}

func (r *reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	s, err := load(ctx, r.live, r.client)
	if err != nil {
		return ctrl.Result{}, err
	}
	i := slices.IndexFunc(s.peerings, func(p *netv1.NetworkPeering) bool { return client.ObjectKeyFromObject(p) == req.NamespacedName })
	if i < 0 {
		return ctrl.Result{}, nil
	}
	p := s.peerings[i].DeepCopy()
	r.resolve(s, p)
	return ctrl.Result{}, netapi.Publish(ctx, r.client, p, s.peerings[i])
}

func (r *reconciler) resolve(s *snapshot, p *netv1.NetworkPeering) {
	status, generation := &p.Status, p.Generation
	clearLink := func() { status.Phase, status.ConnectCIDR, status.Routes = "", "", nil }
	refuse := func(reason, message string) {
		clearLink()
		netapi.Refuse(&status.Status, generation, reason, message)
	}

	local, remote, k := localOf(p), remoteOf(p), pairOf(p)
	if local == remote {
		refuse(netv1.ReasonInvalid, "a Network cannot peer with itself")
		return
	}
	if first := s.side(local, remote); first.Name != p.Name {
		refuse(netv1.ReasonConflict, "the NetworkPeering "+first.Name+" already peers these Networks")
		return
	}
	if s.networks[local] == nil {
		refuse(netv1.ReasonRefNotFound, "the Network "+local.Name+" does not exist")
		return
	}
	if local.Namespace == remote.Namespace && s.networks[remote] == nil {
		refuse(netv1.ReasonRefNotFound, "the Network "+remote.Name+" does not exist")
		return
	}
	// Until the other side agrees, nothing here depends on its Network, not even whether it exists.
	if !s.agreed(k) {
		clearLink()
		status.Phase = netv1.PeeringPendingAcceptance
		netapi.Accept(&status.Status, generation)
		netapi.NotReady(&status.Status, generation, netv1.ReasonPending,
			fmt.Sprintf("waiting for a NetworkPeering of the Network %s that names %s", remote, local))
		return
	}
	vpcs, ok := s.vpcsOf(k)
	if !ok {
		netapi.Accept(&status.Status, generation)
		netapi.NotReady(&status.Status, generation, netv1.ReasonRefNotFound, "a Network of the peering does not exist or is not accepted")
		return
	}

	cidr, connected := s.held(k, vpcs)
	overlap := s.overlap(k)
	switch {
	case connected && overlap != "":
		// Tearing down what carries traffic is worse than the lost route.
		r.deps.Recorder.Event(p, corev1.EventTypeWarning, netv1.ReasonCIDROverlap, overlap)
	case overlap != "":
		refuse(netv1.ReasonCIDROverlap, overlap)
		return
	case !connected:
		if cidr, ok = s.allocate(r.deps.Config().PeeringRange); !ok {
			refuse(netv1.ReasonAddressExhausted, "no connect range is free in "+r.deps.Config().PeeringRange)
			return
		}
	}

	side := slices.Index(k[:], local)
	status.Phase = netv1.PeeringActive
	status.ConnectCIDR = cidr.String()
	status.Routes = s.ends(k, vpcs, cidr)[side].imports
	netapi.Accept(&status.Status, generation)
	if s.programmed(vpcs) {
		netapi.Ready(&status.Status, generation)
	} else {
		netapi.NotReady(&status.Status, generation, netv1.ReasonPending, "waiting for both routers to have the peering")
	}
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
