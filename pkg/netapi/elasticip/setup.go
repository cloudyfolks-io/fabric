// Package elasticip allocates and programs each ElasticIP.
package elasticip

import (
	"context"
	"slices"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
)

func init() { netapi.RegisterRestorer(restore) }

// Setup adds the controller to the manager.
func Setup(mgr manager.Manager, d *netapi.Deps) error {
	return newReconciler(mgr.GetClient(), d).register(mgr)
}

func (r *reconciler) register(mgr manager.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("elasticip").
		For(&netv1.ElasticIP{}).
		Watches(&netv1.InternetGateway{}, handler.EnqueueRequestsFromMapFunc(func(_ context.Context, o client.Object) []reconcile.Request {
			gateway := o.(*netv1.InternetGateway)
			return request(gateway.Namespace, gateway.Spec.ElasticIPRef.Name)
		})).
		Watches(&netv1.LoadBalancer{}, handler.EnqueueRequestsFromMapFunc(func(_ context.Context, o client.Object) []reconcile.Request {
			balancer := o.(*netv1.LoadBalancer)
			if ref := balancer.Spec.Frontend.ElasticIPRef; ref != nil {
				return request(balancer.Namespace, ref.Name)
			}
			return nil
		})).
		Watches(&corev1.Pod{}, r.referrers(func(o client.Object, ref netv1.WorkloadRef) bool {
			switch ref.Kind {
			case netv1.WorkloadPod:
				return ref.Name == o.GetName()
			case netv1.WorkloadVirtualMachine:
				return ref.Name == o.GetLabels()[vmNameLabel]
			}
			return false
		})).
		Watches(&netv1.PrivateIP{}, r.referrers(func(o client.Object, ref netv1.WorkloadRef) bool {
			return ref.Kind == netv1.WorkloadPrivateIP && ref.Name == o.GetName()
		})).
		Watches(&netv1.Subnet{}, r.referrers(func(client.Object, netv1.WorkloadRef) bool { return true })).
		Watches(&netv1.ExternalNetwork{}, handler.EnqueueRequestsFromMapFunc(r.all)).
		// A router with dynamic routing changes how its NAT rows look.
		Watches(&fabricv1.Vpc{}, handler.EnqueueRequestsFromMapFunc(r.all)).
		Complete(r)
}

func request(namespace, name string) []reconcile.Request {
	return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: namespace, Name: name}}}
}

func (r *reconciler) list(ctx context.Context, opts ...client.ListOption) []netv1.ElasticIP {
	var eips netv1.ElasticIPList
	if err := r.client.List(ctx, &eips, opts...); err != nil {
		klog.Errorf("list ElasticIPs: %v", err)
	}
	return eips.Items
}

func (r *reconciler) all(ctx context.Context, _ client.Object) []reconcile.Request {
	var out []reconcile.Request
	for _, eip := range r.list(ctx) {
		out = append(out, request(eip.Namespace, eip.Name)...)
	}
	return out
}

// referrers enqueues the ElasticIPs of the namespace of an object that have a matching target.
func (r *reconciler) referrers(match func(client.Object, netv1.WorkloadRef) bool) handler.EventHandler {
	return handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, o client.Object) []reconcile.Request {
		var out []reconcile.Request
		for _, eip := range r.list(ctx, client.InNamespace(o.GetNamespace())) {
			if slices.ContainsFunc(targets(&eip), func(ref netv1.WorkloadRef) bool { return match(o, ref) }) {
				out = append(out, request(eip.Namespace, eip.Name)...)
			}
		}
		return out
	})
}

func targets(eip *netv1.ElasticIP) []netv1.WorkloadRef {
	var out []netv1.WorkloadRef
	if eip.Spec.Target != nil {
		out = append(out, *eip.Spec.Target)
	}
	for _, forward := range eip.Spec.PortForwards {
		out = append(out, forward.Target)
	}
	return out
}
