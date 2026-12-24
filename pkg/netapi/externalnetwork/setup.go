// Package externalnetwork keeps the records of each ExternalNetwork.
package externalnetwork

import (
	"context"
	"errors"
	"math"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/internal"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
)

const (
	kind = "ExternalNetwork"
	// Nothing watches the configuration.
	recheck = time.Minute
	waiting = 5 * time.Second
)

// Setup adds the controller to the manager.
func Setup(mgr manager.Manager, d *netapi.Deps) error {
	r := &reconciler{client: mgr.GetClient(), reader: mgr.GetAPIReader(), deps: d}
	all := handler.EnqueueRequestsFromMapFunc(r.requests(func(*netv1.ExternalNetwork, client.Object) bool { return true }))
	// A Subnet changes with every address, so it only wakes its own ExternalNetwork.
	ofSubnet := handler.EnqueueRequestsFromMapFunc(r.requests(func(en *netv1.ExternalNetwork, subnet client.Object) bool {
		return recordName(en) == subnet.GetName()
	}))
	// One worker: two ExternalNetworks of one VLAN must not each make a Vlan.
	return ctrl.NewControllerManagedBy(mgr).Named("externalnetwork").
		For(&netv1.ExternalNetwork{}).
		Watches(&netv1.ExternalNetwork{}, all).
		Watches(&netv1.ProviderNetwork{}, all).
		Watches(&fabricv1.ProviderNetwork{}, all).
		Watches(&fabricv1.Vlan{}, all).
		Watches(&fabricv1.Subnet{}, ofSubnet).
		Complete(r)
}

type reconciler struct {
	client client.Client
	reader client.Reader
	deps   *netapi.Deps
}

func (r *reconciler) requests(match func(*netv1.ExternalNetwork, client.Object) bool) handler.MapFunc {
	return func(ctx context.Context, obj client.Object) []reconcile.Request {
		list := &netv1.ExternalNetworkList{}
		if err := r.client.List(ctx, list); err != nil {
			ctrl.LoggerFrom(ctx).Error(err, "list ExternalNetworks")
			return nil
		}
		var requests []reconcile.Request
		for i := range list.Items {
			if match(&list.Items[i], obj) {
				requests = append(requests, reconcile.Request{NamespacedName: types.NamespacedName{Name: list.Items[i].Name}})
			}
		}
		return requests
	}
}

func recordName(en *netv1.ExternalNetwork) string {
	return netapi.OVNName(en, en.Status.OVNName, func(_, name string) string { return name })
}

func (r *reconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	en := &netv1.ExternalNetwork{}
	if err := r.client.Get(ctx, req.NamespacedName, en); err != nil {
		return reconcile.Result{}, client.IgnoreNotFound(err)
	}
	if !en.DeletionTimestamp.IsZero() {
		return r.delete(ctx, en)
	}

	dryRun := r.deps.Config().DryRun
	if !dryRun && controllerutil.AddFinalizer(en, netv1.Finalizer) {
		if err := r.client.Update(ctx, en); err != nil {
			return reconcile.Result{}, err
		}
	}
	before := en.DeepCopy()
	err := r.sync(ctx, en, dryRun)
	if refusal := (*netapi.Refusal)(nil); errors.As(err, &refusal) {
		if refusal.Reason == netv1.ReasonPending {
			netapi.NotReady(&en.Status.Status, en.Generation, refusal.Reason, refusal.Message)
		} else {
			netapi.Refuse(&en.Status.Status, en.Generation, refusal.Reason, refusal.Message)
			r.deps.Recorder.Event(en, corev1.EventTypeWarning, refusal.Reason, refusal.Message)
		}
		err = nil
	}
	if err != nil {
		return reconcile.Result{}, err
	}
	return reconcile.Result{RequeueAfter: recheck}, netapi.Publish(ctx, r.client, en, before)
}

// report puts what the record says into the status.
func report(en *netv1.ExternalNetwork, subnet *fabricv1.Subnet, vlan *fabricv1.Vlan) {
	s := subnet.Status
	en.Status.Available = count(s.V4AvailableIPs, s.V6AvailableIPs)
	en.Status.InUse = count(s.V4UsingIPs, s.V6UsingIPs)
	ready := s.GetCondition(fabricv1.Ready)
	switch {
	case vlan != nil && vlan.Status.Conflict:
		netapi.NotReady(&en.Status.Status, en.Generation, netv1.ReasonConflict, "the Vlan "+vlan.Name+" is in conflict with another one")
	case s.IsReady():
		netapi.Ready(&en.Status.Status, en.Generation)
	case ready != nil && ready.Message != "":
		netapi.NotReady(&en.Status.Status, en.Generation, netv1.ReasonPending, ready.Message)
	default:
		netapi.NotReady(&en.Status.Status, en.Generation, netv1.ReasonPending, "the Subnet "+subnet.Name+" is not ready yet")
	}
}

func count(v4, v6 internal.BigInt) int64 {
	sum := v4.Add(v6)
	if !sum.Int.IsInt64() {
		return math.MaxInt64
	}
	return sum.Int.Int64()
}
