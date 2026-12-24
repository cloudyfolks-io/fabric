// Package sharedservices attaches Networks to shared services networks.
//
// Every Network gets one identity address on each ExternalNetwork with purpose
// SharedServices, a router port there, and SNAT from the private ranges to the
// identity. The ExternalNetwork is closed between its members except for the
// reachable ranges.
package sharedservices

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/manager"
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
	allNetworks := handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, _ client.Object) []reconcile.Request {
		list := &netv1.NetworkList{}
		if err := c.List(ctx, list); err != nil {
			ctrl.LoggerFrom(ctx).Error(err, "list Networks")
			return nil
		}
		out := make([]reconcile.Request, 0, len(list.Items))
		for i := range list.Items {
			out = append(out, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&list.Items[i])})
		}
		return out
	})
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
		Watches(&netv1.ExternalNetwork{}, allNetworks).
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
