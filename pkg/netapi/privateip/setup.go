// Package privateip claims and programs each PrivateIP.
//
// The claim holds the address in IPAM. With holders, a virtual switch port carries it: the
// ports of the holders are its parents and may send from the address.
package privateip

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/handoff/route"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
)

const (
	kind = "PrivateIP"
	// The engine writes the port security of a pod from what it reads itself, and a
	// lost read there drops the address until the next look here.
	resync = time.Minute
)

// Setup adds the controller to the manager.
func Setup(mgr manager.Manager, d *netapi.Deps) error {
	r := &reconciler{client: mgr.GetClient(), deps: d}
	if err := mgr.Add(manager.RunnableFunc(r.sweep)); err != nil {
		return err
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&netv1.PrivateIP{}).
		Watches(&netv1.Subnet{}, handler.EnqueueRequestsFromMapFunc(r.ofSubnet)).
		Watches(&corev1.Pod{}, handler.EnqueueRequestsFromMapFunc(r.ofPod)).
		Complete(r)
}

type reconciler struct {
	client client.Client
	deps   *netapi.Deps
}

func (r *reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	pip := &netv1.PrivateIP{}
	if err := r.client.Get(ctx, req.NamespacedName, pip); err != nil {
		if !k8serrors.IsNotFound(err) {
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, r.forget(req.NamespacedName)
	}
	if !pip.DeletionTimestamp.IsZero() {
		return r.delete(ctx, pip)
	}
	if controllerutil.AddFinalizer(pip, netv1.Finalizer) {
		if err := r.client.Update(ctx, pip); err != nil {
			return ctrl.Result{}, err
		}
	}

	before := pip.DeepCopy()
	result, err := r.apply(ctx, pip)
	if refusal := (*netapi.Refusal)(nil); errors.As(err, &refusal) {
		netapi.Refuse(&pip.Status.Status, pip.Generation, refusal.Reason, refusal.Message)
		// What another object holds may become free.
		result, err = ctrl.Result{RequeueAfter: resync}, nil
	} else if err != nil {
		netapi.NotReady(&pip.Status.Status, pip.Generation, netv1.ReasonPending, err.Error())
	}
	return result, errors.Join(err, netapi.Publish(ctx, r.client, pip, before))
}

// apply claims and programs the address and sets the conditions, unless it returns an error.
func (r *reconciler) apply(ctx context.Context, pip *netv1.PrivateIP) (ctrl.Result, error) {
	status, generation := &pip.Status.Status, pip.Generation
	subnet := &netv1.Subnet{}
	if err := r.client.Get(ctx, types.NamespacedName{Namespace: pip.Namespace, Name: pip.Spec.SubnetRef.Name}, subnet); err != nil {
		if k8serrors.IsNotFound(err) {
			return ctrl.Result{}, &netapi.Refusal{Reason: netv1.ReasonRefNotFound, Message: "no Subnet " + pip.Spec.SubnetRef.Name}
		}
		return ctrl.Result{}, err
	}
	pool := subnet.Status.OVNName
	if pool == "" {
		netapi.NotReady(status, generation, netv1.ReasonPending, "the Subnet is not ready")
		return ctrl.Result{}, nil
	}
	if route.Reserved(pool) {
		return ctrl.Result{}, &netapi.Refusal{Reason: netv1.ReasonNotPermitted, Message: "PrivateIP cannot use handoff switch " + pool}
	}
	if a := pip.Spec.Address; a != "" && !inside(a, subnet.Spec.CIDRs) {
		return ctrl.Result{}, &netapi.Refusal{Reason: netv1.ReasonInvalid, Message: a + " is not in the Subnet"}
	}

	addresses := pip.Status.Addresses
	if len(addresses) == 0 && pip.Spec.Address != "" {
		addresses = []string{pip.Spec.Address}
	}
	claim, err := r.deps.Addresses.Claim(ctx, netapi.Claim{Pool: pool, Key: claimKey(pip.Namespace, pip.Name), Addresses: addresses, MAC: pip.Status.MAC})
	if err != nil {
		return ctrl.Result{}, err
	}
	pip.Status.Addresses, pip.Status.MAC = claim.Addresses, claim.MAC
	if err := r.conflict(pip, pool, claim.Addresses); err != nil {
		if refusal := (*netapi.Refusal)(nil); errors.As(err, &refusal) {
			if err := r.withdraw(ctx, pip, pool); err != nil {
				return ctrl.Result{}, err
			}
		}
		return ctrl.Result{}, err
	}
	netapi.Accept(status, generation)

	if r.deps.Config().DryRun {
		message := fmt.Sprintf("dry run: %v would be programmed for %d holders", claim.Addresses, len(pip.Spec.Holders))
		r.deps.Recorder.Event(pip, corev1.EventTypeNormal, "DryRun", message)
		netapi.NotReady(status, generation, netv1.ReasonPending, message)
		return ctrl.Result{RequeueAfter: resync}, nil
	}
	if err := r.program(ctx, pip, pool); err != nil {
		return ctrl.Result{}, err
	}
	netapi.Ready(status, generation)
	if len(pip.Spec.Holders) == 0 {
		return ctrl.Result{}, nil
	}
	return ctrl.Result{RequeueAfter: resync}, nil
}

// withdraw takes back an address that is refused: nothing sends from it or claims it.
func (r *reconciler) withdraw(ctx context.Context, pip *netv1.PrivateIP, pool string) error {
	if !r.deps.Config().DryRun {
		ports, err := r.owned(pip.Namespace, pip.Name)
		if err != nil {
			return err
		}
		if err := r.unprogram(ports...); err != nil {
			return err
		}
		if err := r.revoke(ctx, pip, pool, pip.Status.Addresses); err != nil {
			return err
		}
	}
	r.deps.Addresses.Release(pool, claimKey(pip.Namespace, pip.Name))
	pip.Status.Addresses, pip.Status.MAC = nil, ""
	return nil
}

func (r *reconciler) delete(ctx context.Context, pip *netv1.PrivateIP) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(pip, netv1.Finalizer) {
		return ctrl.Result{}, nil
	}
	ports, err := r.owned(pip.Namespace, pip.Name)
	if err != nil {
		return ctrl.Result{}, err
	}
	if len(ports) != 0 && r.deps.Config().DryRun {
		r.deps.Recorder.Event(pip, corev1.EventTypeNormal, "DryRun", "dry run: the virtual ports would be deleted")
		return ctrl.Result{RequeueAfter: resync}, nil
	}
	if err := r.unprogram(ports...); err != nil {
		return ctrl.Result{}, err
	}
	subnet := &netv1.Subnet{}
	err = r.client.Get(ctx, types.NamespacedName{Namespace: pip.Namespace, Name: pip.Spec.SubnetRef.Name}, subnet)
	if client.IgnoreNotFound(err) != nil {
		return ctrl.Result{}, err
	}
	if pool := subnet.Status.OVNName; pool != "" {
		if !r.deps.Config().DryRun {
			if err := r.revoke(ctx, pip, pool, pip.Status.Addresses); err != nil {
				return ctrl.Result{}, err
			}
		}
		r.deps.Addresses.Release(pool, claimKey(pip.Namespace, pip.Name))
	}
	controllerutil.RemoveFinalizer(pip, netv1.Finalizer)
	return ctrl.Result{}, r.client.Update(ctx, pip)
}

func claimKey(namespace, name string) string {
	return kind + "/" + namespace + "/" + name
}

func inside(address string, cidrs []string) bool {
	a, err := netip.ParseAddr(address)
	return err == nil && slices.ContainsFunc(cidrs, func(cidr string) bool {
		p, err := netip.ParsePrefix(cidr)
		return err == nil && p.Contains(a)
	})
}

func (r *reconciler) ofSubnet(ctx context.Context, subnet client.Object) []reconcile.Request {
	return r.requests(ctx, subnet.GetNamespace(), func(pip *netv1.PrivateIP) bool {
		return pip.Spec.SubnetRef.Name == subnet.GetName()
	})
}

// ofPod finds what a pod holds. The engine adds the port of a pod before it marks the pod
// as allocated, so the change of the pod brings the PrivateIP to its new parent.
func (r *reconciler) ofPod(ctx context.Context, obj client.Object) []reconcile.Request {
	pod, ok := obj.(*corev1.Pod)
	if !ok {
		return nil
	}
	return r.requests(ctx, pod.Namespace, func(pip *netv1.PrivateIP) bool { return holds(pip, pod) })
}

func (r *reconciler) requests(ctx context.Context, namespace string, match func(*netv1.PrivateIP) bool) []reconcile.Request {
	list := &netv1.PrivateIPList{}
	if err := r.client.List(ctx, list, client.InNamespace(namespace)); err != nil {
		klog.Errorf("list PrivateIPs of namespace %s: %v", namespace, err)
		return nil
	}
	var out []reconcile.Request
	for i := range list.Items {
		if match(&list.Items[i]) {
			out = append(out, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&list.Items[i])})
		}
	}
	return out
}
