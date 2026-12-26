// Package sharedservices attaches Networks to shared services networks.
//
// Every Network of a permitted namespace gets one identity address on each
// ExternalNetwork with purpose SharedServices, a router port there, and SNAT from
// the private ranges to the identity. The ExternalNetwork is closed between its members except for the
// reachable ranges. The deletion of such an ExternalNetwork waits until no Network
// is attached.
package sharedservices

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
)

const (
	kindNetwork         = "Network"
	kindExternalNetwork = "ExternalNetwork"

	// A change of the ConfigMap is no event, and another writer may remove the ACL.
	dryRunPeriod = time.Minute
	resyncPeriod = 10 * time.Minute
)

func init() {
	netapi.RegisterRestorer(restore)
}

// Setup adds the controllers to the manager.
func Setup(mgr manager.Manager, d *netapi.Deps) error {
	c := mgr.GetClient()
	networks := func(ctx context.Context, opts ...client.ListOption) []reconcile.Request {
		list := &netv1.NetworkList{}
		if err := c.List(ctx, list, opts...); err != nil {
			ctrl.LoggerFrom(ctx).Error(err, "list Networks")
			return nil
		}
		out := make([]reconcile.Request, 0, len(list.Items))
		for i := range list.Items {
			out = append(out, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&list.Items[i])})
		}
		return out
	}
	allNetworks := handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, _ client.Object) []reconcile.Request {
		return networks(ctx)
	})
	// allowedNamespaces can select by the labels of a namespace.
	networksOfNamespace := handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, ns client.Object) []reconcile.Request {
		return networks(ctx, client.InNamespace(ns.GetName()))
	})
	// The deletion of a Network waits for its Subnets.
	networkOfSubnet := handler.EnqueueRequestsFromMapFunc(func(_ context.Context, obj client.Object) []reconcile.Request {
		s, ok := obj.(*netv1.Subnet)
		if !ok {
			return nil
		}
		return []reconcile.Request{{NamespacedName: networkOf(s)}}
	})
	removed := predicate.Funcs{
		CreateFunc: func(event.CreateEvent) bool { return false },
		UpdateFunc: func(event.UpdateEvent) bool { return false },
	}
	sharedExternals := handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, _ client.Object) []reconcile.Request {
		externals, err := listExternals(ctx, c)
		if err != nil {
			ctrl.LoggerFrom(ctx).Error(err, "list ExternalNetworks")
			return nil
		}
		var out []reconcile.Request
		for _, ext := range externals {
			if ext.Spec.Purpose == netv1.PurposeSharedServices || controllerutil.ContainsFinalizer(ext, netv1.FinalizerSharedServices) {
				out = append(out, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(ext)})
			}
		}
		return out
	})

	err := ctrl.NewControllerManagedBy(mgr).
		Named("sharedservices-network").
		For(&netv1.Network{}).
		Watches(&netv1.ExternalNetwork{}, allNetworks, builder.WithPredicates(sharedOnly, attachmentChange)).
		Watches(&corev1.Namespace{}, networksOfNamespace, builder.WithPredicates(predicate.LabelChangedPredicate{})).
		Watches(&netv1.Subnet{}, networkOfSubnet, builder.WithPredicates(removed)).
		Complete(&networkReconciler{client: c, deps: d})
	if err != nil {
		return fmt.Errorf("add the controller of the Networks: %w", err)
	}
	err = ctrl.NewControllerManagedBy(mgr).
		Named("sharedservices-externalnetwork").
		For(&netv1.ExternalNetwork{}).
		Watches(&netv1.Network{}, sharedExternals).
		Complete(&externalReconciler{client: c, deps: d})
	if err != nil {
		return fmt.Errorf("add the controller of the ExternalNetworks: %w", err)
	}
	return nil
}

// Every event of an ExternalNetwork queues every Network, so only what changes an
// attachment passes: not the counts that are published in the status.
var (
	sharedOnly = predicate.NewPredicateFuncs(func(obj client.Object) bool {
		ext, ok := obj.(*netv1.ExternalNetwork)
		return ok && serves(ext)
	})
	attachmentChange = predicate.Funcs{UpdateFunc: func(e event.UpdateEvent) bool {
		before, okBefore := e.ObjectOld.(*netv1.ExternalNetwork)
		after, okAfter := e.ObjectNew.(*netv1.ExternalNetwork)
		if !okBefore || !okAfter {
			return false
		}
		return before.Generation != after.Generation ||
			before.DeletionTimestamp.IsZero() != after.DeletionTimestamp.IsZero() ||
			before.Status.OVNName != after.Status.OVNName ||
			readiness(before) != readiness(after)
	}}
)

// readiness is what of the SharedServicesReady condition decides about identities.
func readiness(ext *netv1.ExternalNetwork) string {
	c := meta.FindStatusCondition(ext.Status.Conditions, netv1.ConditionSharedServicesReady)
	if c == nil {
		return ""
	}
	return fmt.Sprintf("%s/%s/%d", c.Status, c.Reason, c.ObservedGeneration)
}

// permitted says whether n may be on ext.
func permitted(ctx context.Context, c client.Reader, ext *netv1.ExternalNetwork, n *netv1.Network) (bool, error) {
	ok, err := netapi.Permitted(ctx, c, "", ext.Spec.AllowedNamespaces, n.Namespace)
	if err != nil {
		return false, fmt.Errorf("ExternalNetwork %s: %w", ext.Name, err)
	}
	return ok, nil
}

func networkOf(s *netv1.Subnet) types.NamespacedName {
	namespace := s.Spec.NetworkRef.Namespace
	if namespace == "" {
		namespace = s.Namespace
	}
	return types.NamespacedName{Namespace: namespace, Name: s.Spec.NetworkRef.Name}
}

// listExternals returns every ExternalNetwork by name.
func listExternals(ctx context.Context, c client.Reader) ([]*netv1.ExternalNetwork, error) {
	list := &netv1.ExternalNetworkList{}
	if err := c.List(ctx, list); err != nil {
		return nil, fmt.Errorf("list ExternalNetworks: %w", err)
	}
	out := make([]*netv1.ExternalNetwork, 0, len(list.Items))
	for i := range list.Items {
		out = append(out, &list.Items[i])
	}
	slices.SortFunc(out, func(a, b *netv1.ExternalNetwork) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}

// listNetworks returns every Network, the older first.
func listNetworks(ctx context.Context, c client.Reader) ([]*netv1.Network, error) {
	list := &netv1.NetworkList{}
	if err := c.List(ctx, list); err != nil {
		return nil, fmt.Errorf("list Networks: %w", err)
	}
	out := make([]*netv1.Network, 0, len(list.Items))
	for i := range list.Items {
		out = append(out, &list.Items[i])
	}
	slices.SortFunc(out, func(a, b *netv1.Network) int {
		if netapi.Older(a, b) {
			return -1
		}
		return 1
	})
	return out, nil
}

// restore gives IPAM the identities that Networks hold. Of a duplicate the older
// Network keeps the address.
func restore(ctx context.Context, c client.Reader) ([]netapi.Claim, error) {
	networks, err := listNetworks(ctx, c)
	if meta.IsNoMatchError(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	externals, err := listExternals(ctx, c)
	if meta.IsNoMatchError(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	pools := map[string]string{}
	for _, ext := range externals {
		pools[ext.Name] = ext.Status.OVNName
	}
	var claims []netapi.Claim
	taken := map[string]bool{}
	for _, n := range networks {
		for _, a := range n.Status.SharedServices {
			pool := pools[a.ExternalNetwork]
			if pool == "" || taken[pool+"/"+a.Identity] {
				continue
			}
			taken[pool+"/"+a.Identity] = true
			claims = append(claims, netapi.Claim{Pool: pool, Key: claimKey(n), Addresses: []string{a.Identity}})
		}
	}
	return claims, nil
}

func claimKey(n *netv1.Network) string {
	return kindNetwork + "/" + n.Namespace + "/" + n.Name
}
