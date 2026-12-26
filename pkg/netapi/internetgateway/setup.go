// Package internetgateway programs each InternetGateway.
package internetgateway

import (
	"context"

	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
)

const (
	name = "internetgateway"
	kind = "InternetGateway"
)

func init() {
	netapi.RegisterContributor(name, contribute, &netv1.InternetGateway{})
}

// contribute says that a Network with a gateway that has rows leaves by its own address.
// status.address says so also while the gateway is not Ready. The Network controller itself attaches the router and lists the dedicated sources.
func contribute(ctx context.Context, c client.Reader, network *netv1.Network) (netapi.RouterParts, error) {
	var list netv1.InternetGatewayList
	if err := c.List(ctx, &list, client.InNamespace(network.Namespace)); err != nil {
		return netapi.RouterParts{}, err
	}
	for i := range list.Items {
		g := &list.Items[i]
		if g.Spec.NetworkRef.Name == network.Name && g.Status.Address != "" {
			return netapi.RouterParts{Egress: netv1.EgressDedicated}, nil
		}
	}
	return netapi.RouterParts{}, nil
}

// Setup adds the controller to the manager.
func Setup(mgr manager.Manager, d *netapi.Deps) error {
	r := &reconciler{client: mgr.GetClient(), deps: d}
	// A gateway depends on the others of its namespace, on what they name and on the
	// ExternalNetwork of its address.
	gateways := func(ctx context.Context, namespace string) []reconcile.Request {
		var list netv1.InternetGatewayList
		if err := r.client.List(ctx, &list, client.InNamespace(namespace)); err != nil {
			ctrl.LoggerFrom(ctx).Error(err, "list the InternetGateways")
			return nil
		}
		out := make([]reconcile.Request, len(list.Items))
		for i, g := range list.Items {
			out[i] = reconcile.Request{NamespacedName: types.NamespacedName{Namespace: g.Namespace, Name: g.Name}}
		}
		return out
	}
	sameNamespace := handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []reconcile.Request {
		return gateways(ctx, obj.GetNamespace())
	})
	every := handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, _ client.Object) []reconcile.Request {
		return gateways(ctx, "")
	})
	return ctrl.NewControllerManagedBy(mgr).Named(name).
		For(&netv1.InternetGateway{}).
		Watches(&netv1.InternetGateway{}, sameNamespace).
		Watches(&netv1.Network{}, sameNamespace).
		Watches(&netv1.Subnet{}, sameNamespace).
		Watches(&netv1.ElasticIP{}, sameNamespace).
		Watches(&netv1.ExternalNetwork{}, every).
		// A peering of another namespace decides whose traffic leaves by a gateway.
		Watches(&netv1.NetworkPeering{}, every).
		Watches(&fabricv1.Vpc{}, every, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Complete(r)
}
