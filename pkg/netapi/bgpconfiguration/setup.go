// Package bgpconfiguration keeps the record of each BGPConfiguration.
package bgpconfiguration

import (
	"cmp"
	"context"
	"os"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

const kind = "BGPConfiguration"

// Setup adds the controller to the manager.
func Setup(mgr manager.Manager, d *netapi.Deps) error {
	r := &reconciler{
		client: mgr.GetClient(), reader: mgr.GetAPIReader(), config: d.Config,
		namespace: cmp.Or(os.Getenv(util.EnvPodNamespace), netapi.ConfigMapNamespace),
	}
	return builder.ControllerManagedBy(mgr).Named("bgpconfiguration").
		For(&netv1.BGPConfiguration{}).
		Watches(&fabricv1.BgpConf{}, handler.EnqueueRequestsFromMapFunc(ownerOf)).
		Watches(&corev1.Node{}, handler.EnqueueRequestsFromMapFunc(r.all), builder.WithPredicates(predicate.LabelChangedPredicate{})).
		Complete(r)
}

// all asks for every object: a changed Node may be selected by any of them.
func (r *reconciler) all(ctx context.Context, _ client.Object) []reconcile.Request {
	objs := &netv1.BGPConfigurationList{}
	if err := r.client.List(ctx, objs); err != nil {
		klog.Errorf("list the BGPConfigurations: %v", err)
		return nil
	}
	requests := make([]reconcile.Request, 0, len(objs.Items))
	for i := range objs.Items {
		requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKey{Name: objs.Items[i].Name}})
	}
	return requests
}

func ownerOf(_ context.Context, record client.Object) []reconcile.Request {
	labels := record.GetLabels()
	if labels[netv1.LabelOwnerKind] != kind {
		return nil
	}
	return []reconcile.Request{{NamespacedName: client.ObjectKey{Name: labels[netv1.LabelOwnerName]}}}
}
