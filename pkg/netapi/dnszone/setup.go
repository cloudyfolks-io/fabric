// Package dnszone keeps the records of each DNSZone.
package dnszone

import (
	"context"

	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
)

const kind = "DNSZone"

// Setup adds the controller to the manager.
func Setup(mgr manager.Manager, d *netapi.Deps) error {
	r := &reconciler{client: mgr.GetClient(), config: d.Config}
	return builder.ControllerManagedBy(mgr).
		Named("dnszone").
		For(&netv1.DNSZone{}).
		Watches(&netv1.Subnet{}, handler.EnqueueRequestsFromMapFunc(zonesOfSubnet)).
		Watches(&netv1.Network{}, handler.EnqueueRequestsFromMapFunc(r.zonesOfNetwork)).
		Watches(&fabricv1.DNSZone{}, handler.EnqueueRequestsFromMapFunc(r.zonesOfRecord)).
		Complete(r)
}

func request(namespace, name string) reconcile.Request {
	return reconcile.Request{NamespacedName: types.NamespacedName{Namespace: namespace, Name: name}}
}

// zonesOfSubnet sees the old and the new Subnet of an update, so a dropped reference counts.
func zonesOfSubnet(_ context.Context, obj client.Object) []reconcile.Request {
	s, ok := obj.(*netv1.Subnet)
	if !ok {
		return nil
	}
	var out []reconcile.Request
	for _, ref := range s.Spec.DNSZoneRefs {
		out = append(out, request(s.Namespace, ref.Name))
	}
	return out
}

func (r *reconciler) zonesOfNetwork(ctx context.Context, obj client.Object) []reconcile.Request {
	var subnets netv1.SubnetList
	if err := r.client.List(ctx, &subnets); err != nil {
		klog.Errorf("list subnets of network %s: %v", client.ObjectKeyFromObject(obj), err)
		return nil
	}
	var out []reconcile.Request
	for i := range subnets.Items {
		if networkOf(&subnets.Items[i]) == client.ObjectKeyFromObject(obj) {
			out = append(out, zonesOfSubnet(ctx, &subnets.Items[i])...)
		}
	}
	return out
}

// zonesOfRecord has the owner of the record and the zones that want to adopt it: one that
// was refused gets the record when its owner lets go of it.
func (r *reconciler) zonesOfRecord(ctx context.Context, obj client.Object) []reconcile.Request {
	var out []reconcile.Request
	if labels := obj.GetLabels(); labels[netv1.LabelOwnerKind] == kind {
		out = append(out, request(labels[netv1.LabelOwnerNamespace], labels[netv1.LabelOwnerName]))
	}
	var zones netv1.DNSZoneList
	if err := r.client.List(ctx, &zones); err != nil {
		klog.Errorf("list dns zones of record %s: %v", obj.GetName(), err)
		return out
	}
	for _, z := range zones.Items {
		if z.Annotations[netv1.AnnotationRecordName] == obj.GetName() {
			out = append(out, request(z.Namespace, z.Name))
		}
	}
	return out
}
