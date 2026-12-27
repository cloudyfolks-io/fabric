// Package network keeps the Vpc record of each Network.
package network

import (
	"context"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

// Setup adds the controller to the manager.
func Setup(mgr manager.Manager, d *netapi.Deps) error {
	return add(mgr, newReconciler(mgr.GetClient(), mgr.GetAPIReader(), d))
}

func add(mgr manager.Manager, r *reconciler) error {
	every := handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, _ client.Object) []reconcile.Request {
		return r.requests(ctx, func(*netv1.Network) bool { return true })
	})
	// A workload that uses a public address is in its own namespace, its Network maybe not.
	ofNamespace := handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []reconcile.Request {
		return r.requestsOfNamespace(ctx, obj.GetNamespace())
	})
	c, err := ctrl.NewControllerManagedBy(mgr).
		Named("netapi-network").
		For(&netv1.Network{}).
		Watches(&fabricv1.Vpc{}, handler.EnqueueRequestsFromMapFunc(recordOwner)).
		Watches(&netv1.Subnet{}, handler.EnqueueRequestsFromMapFunc(func(_ context.Context, obj client.Object) []reconcile.Request {
			subnet, ok := obj.(*netv1.Subnet)
			if !ok {
				return nil
			}
			return []reconcile.Request{{NamespacedName: networkOf(subnet)}}
		})).
		// Its counters change with every address, which no Network reads.
		Watches(&netv1.ExternalNetwork{}, every, builder.WithPredicates(externalChanged)).
		Watches(&netv1.InternetGateway{}, ofNamespace).
		Watches(&netv1.ElasticIP{}, ofNamespace).
		Watches(&netv1.LoadBalancer{}, ofNamespace).
		Watches(&netv1.PrivateIP{}, ofNamespace).
		// Only where a pod is attached matters, not its status.
		Watches(&corev1.Pod{}, handler.EnqueueRequestsFromMapFunc(r.requestsOfPod),
			builder.WithPredicates(predicate.Or[client.Object](predicate.AnnotationChangedPredicate{}, predicate.LabelChangedPredicate{}))).
		Build(r)
	if err != nil {
		return err
	}
	// The first request makes the cluster Network.
	if err := c.Watch(source.Func(func(_ context.Context, queue workqueue.TypedRateLimitingInterface[reconcile.Request]) error {
		queue.Add(reconcile.Request{NamespacedName: netapi.ClusterNetwork})
		return nil
	})); err != nil {
		return err
	}
	// Contributors may register after this controller, so their triggers are watched when
	// the manager starts.
	return mgr.Add(manager.RunnableFunc(func(context.Context) error {
		for _, contribution := range netapi.Contributions() {
			for _, trigger := range contribution.Triggers {
				if err := c.Watch(source.Kind(mgr.GetCache(), trigger, every)); err != nil {
					return err
				}
			}
		}
		return nil
	}))
}

// externalChanged passes the changes of an ExternalNetwork that a router can see.
var externalChanged = predicate.Funcs{UpdateFunc: func(e event.UpdateEvent) bool {
	before, wasOne := e.ObjectOld.(*netv1.ExternalNetwork)
	after, isOne := e.ObjectNew.(*netv1.ExternalNetwork)
	return !wasOne || !isOne || before.Generation != after.Generation || before.Status.OVNName != after.Status.OVNName
}}

func recordOwner(_ context.Context, obj client.Object) []reconcile.Request {
	if obj.GetName() == util.DefaultVpc {
		return []reconcile.Request{{NamespacedName: netapi.ClusterNetwork}}
	}
	labels := obj.GetLabels()
	if labels[netv1.LabelOwnerKind] != recordKindNetwork {
		return nil
	}
	return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: labels[netv1.LabelOwnerNamespace], Name: labels[netv1.LabelOwnerName]}}}
}

func (r *reconciler) requests(ctx context.Context, keep func(*netv1.Network) bool) []reconcile.Request {
	var list netv1.NetworkList
	if err := r.client.List(ctx, &list); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "list the Networks")
		return nil
	}
	var out []reconcile.Request
	for i := range list.Items {
		if keep(&list.Items[i]) {
			out = append(out, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&list.Items[i])})
		}
	}
	return out
}

// requestsOfNamespace are the Networks of the namespace and those of its Subnets.
func (r *reconciler) requestsOfNamespace(ctx context.Context, namespace string) []reconcile.Request {
	var subnets netv1.SubnetList
	if err := r.client.List(ctx, &subnets, client.InNamespace(namespace)); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "list the Subnets", "namespace", namespace)
		return nil
	}
	of := map[types.NamespacedName]bool{}
	for i := range subnets.Items {
		of[networkOf(&subnets.Items[i])] = true
	}
	return r.requests(ctx, func(n *netv1.Network) bool {
		return n.Namespace == namespace || of[client.ObjectKeyFromObject(n)]
	})
}

func (r *reconciler) requestsOfPod(ctx context.Context, obj client.Object) []reconcile.Request {
	routers := map[string]bool{}
	for key, value := range obj.GetAnnotations() {
		if strings.HasSuffix(key, routerAnnotationSuffix) {
			routers[value] = true
		}
	}
	if len(routers) == 0 {
		return nil
	}
	// The router of the cluster takes nothing from where a pod is.
	delete(routers, util.DefaultVpc)
	return r.requests(ctx, func(n *netv1.Network) bool { return routers[n.Status.OVNName] })
}
