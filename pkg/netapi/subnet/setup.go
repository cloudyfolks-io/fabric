// Package subnet keeps the records of each Subnet.
package subnet

import (
	"context"
	"fmt"
	"time"

	nadv1 "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/feature/ipv6"
	"github.com/cloudyfolks-io/fabric/pkg/feature/isolation"
	"github.com/cloudyfolks-io/fabric/pkg/feature/rangepolicy"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
)

const (
	// resync picks up a change of the configuration, which has no watch.
	resync = 5 * time.Minute
	// retry is for what changes without an event.
	retry = 10 * time.Second
)

// Setup adds the controller to the manager. It watches NetworkAttachmentDefinitions only
// when their CRD is installed: a watch on a missing kind stops fabric-controller.
func Setup(mgr manager.Manager, d *netapi.Deps) error {
	return setup(mgr, d, libraries{
		checkRange:      rangepolicy.Check,
		syncIsolation:   isolation.Sync,
		deleteIsolation: isolation.Delete,
		configureIPv6:   ipv6.ConfigureRecord,
	})
}

func setup(mgr manager.Manager, d *netapi.Deps, libs libraries) error {
	r := &reconciler{client: mgr.GetClient(), mapper: mgr.GetRESTMapper(), deps: d, libs: libs}
	b := ctrl.NewControllerManagedBy(mgr).Named("subnet").
		For(&netv1.Subnet{}).
		// A Subnet that goes or changes may free a range for another one.
		Watches(&netv1.Subnet{}, handler.EnqueueRequestsFromMapFunc(r.siblings), builder.WithPredicates(holdingChanged)).
		// The default of a namespace may be on another Network.
		Watches(&netv1.Subnet{}, handler.EnqueueRequestsFromMapFunc(r.ofNamespace), builder.WithPredicates(holdingChanged)).
		Watches(&netv1.Network{}, handler.EnqueueRequestsFromMapFunc(r.ofNetwork)).
		Watches(&fabricv1.Subnet{}, handler.EnqueueRequestsFromMapFunc(ofRecord)).
		Watches(&netv1.DNSZone{}, handler.EnqueueRequestsFromMapFunc(r.ofNamespace)).
		Watches(&corev1.Namespace{}, handler.EnqueueRequestsFromMapFunc(r.ofNamespace))
	installed, err := r.attachmentsInstalled()
	if err != nil {
		return fmt.Errorf("look for NetworkAttachmentDefinitions: %w", err)
	}
	if installed {
		b = b.Watches(&nadv1.NetworkAttachmentDefinition{}, handler.EnqueueRequestsFromMapFunc(ofAttachment))
	}
	return b.Complete(r)
}

// holdingChanged passes what can change which ranges a Subnet holds. Its counters change
// with every pod.
var holdingChanged = predicate.Funcs{UpdateFunc: func(e event.UpdateEvent) bool {
	before, okBefore := e.ObjectOld.(*netv1.Subnet)
	after, okAfter := e.ObjectNew.(*netv1.Subnet)
	if !okBefore || !okAfter {
		return true
	}
	refused := func(s *netv1.Subnet) bool {
		return meta.IsStatusConditionFalse(s.Status.Conditions, netv1.ConditionAccepted)
	}
	return before.Generation != after.Generation || before.Status.OVNName != after.Status.OVNName || refused(before) != refused(after)
}}

func (r *reconciler) attachmentsInstalled() (bool, error) {
	_, err := r.mapper.RESTMapping(nadv1.SchemeGroupVersion.WithKind("NetworkAttachmentDefinition").GroupKind(), nadv1.SchemeGroupVersion.Version)
	if meta.IsNoMatchError(err) {
		return false, nil
	}
	return err == nil, err
}

func (r *reconciler) requests(ctx context.Context, keep func(*netv1.Subnet) bool, opts ...client.ListOption) []reconcile.Request {
	list := &netv1.SubnetList{}
	if err := r.client.List(ctx, list, opts...); err != nil {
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

func (r *reconciler) ofNetwork(ctx context.Context, network client.Object) []reconcile.Request {
	key := client.ObjectKeyFromObject(network)
	return r.requests(ctx, func(s *netv1.Subnet) bool { return networkKey(s) == key })
}

func (r *reconciler) siblings(ctx context.Context, obj client.Object) []reconcile.Request {
	subnet, ok := obj.(*netv1.Subnet)
	if !ok {
		return nil
	}
	key := networkKey(subnet)
	return r.requests(ctx, func(s *netv1.Subnet) bool { return s.UID != subnet.UID && networkKey(s) == key })
}

// ofNamespace serves a Namespace, whose labels permit, and a DNSZone, which is referenced.
func (r *reconciler) ofNamespace(ctx context.Context, obj client.Object) []reconcile.Request {
	namespace := obj.GetNamespace()
	if namespace == "" {
		namespace = obj.GetName()
	}
	return r.requests(ctx, func(*netv1.Subnet) bool { return true }, client.InNamespace(namespace))
}

func ofRecord(_ context.Context, obj client.Object) []reconcile.Request {
	labels := obj.GetLabels()
	if labels[netv1.LabelOwnerKind] != kind {
		return nil
	}
	return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: labels[netv1.LabelOwnerNamespace], Name: labels[netv1.LabelOwnerName]}}}
}

// ofAttachment serves the attachment of a Subnet, which has its name.
func ofAttachment(_ context.Context, obj client.Object) []reconcile.Request {
	return []reconcile.Request{{NamespacedName: client.ObjectKeyFromObject(obj)}}
}
