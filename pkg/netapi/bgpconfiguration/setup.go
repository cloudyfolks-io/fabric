// Package bgpconfiguration keeps the record of each BGPConfiguration.
package bgpconfiguration

import (
	"context"

	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
)

const kind = "BGPConfiguration"

// Setup adds the controller to the manager.
func Setup(mgr manager.Manager, d *netapi.Deps) error {
	r := &reconciler{client: mgr.GetClient(), reader: mgr.GetAPIReader(), config: d.Config}
	return builder.ControllerManagedBy(mgr).Named("bgpconfiguration").
		For(&netv1.BGPConfiguration{}).
		Watches(&fabricv1.BgpConf{}, handler.EnqueueRequestsFromMapFunc(ownerOf)).
		Complete(r)
}

func ownerOf(_ context.Context, record client.Object) []reconcile.Request {
	labels := record.GetLabels()
	if labels[netv1.LabelOwnerKind] != kind {
		return nil
	}
	return []reconcile.Request{{NamespacedName: client.ObjectKey{Name: labels[netv1.LabelOwnerName]}}}
}
