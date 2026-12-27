// Package ipallocation shows the addresses of workloads as IPAllocations.
package ipallocation

import (
	"context"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

const (
	// ownerKind marks an IPAllocation as the mirror of the IP record with its name. It has
	// no owner reference, which cannot name a cluster object from a namespace.
	ownerKind  = "IP"
	vmPodLabel = "vm.kubevirt.io/name"
	// workloadIndex finds the IP records of a workload.
	workloadIndex = "ipallocation.workload"
	retryAfter    = 30 * time.Second
)

type reconciler struct {
	client client.Client
	config func() netapi.Config
}

// Setup adds the controller to the manager.
func Setup(mgr manager.Manager, d *netapi.Deps) error {
	r := &reconciler{client: mgr.GetClient(), config: d.Config}
	if err := mgr.GetFieldIndexer().IndexField(context.Background(), &fabricv1.IP{}, workloadIndex, func(o client.Object) []string {
		ip := o.(*fabricv1.IP)
		return []string{ip.Spec.Namespace + "/" + ip.Spec.PodName}
	}); err != nil {
		return err
	}
	isVMPod := predicate.NewPredicateFuncs(func(o client.Object) bool { return o.GetLabels()[vmPodLabel] != "" })
	return ctrl.NewControllerManagedBy(mgr).
		Named("ipallocation").
		For(&netv1.IPAllocation{}).
		Watches(&fabricv1.IP{}, handler.EnqueueRequestsFromMapFunc(func(_ context.Context, o client.Object) []reconcile.Request {
			return requests([]fabricv1.IP{*o.(*fabricv1.IP)})
		})).
		// The labels say whose a subnet is. Its status changes with every address.
		Watches(&fabricv1.Subnet{}, handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, o client.Object) []reconcile.Request {
			return r.recordsWith(ctx, client.MatchingLabels{util.SubnetNameLabel: o.GetName()})
		}), builder.WithPredicates(predicate.LabelChangedPredicate{})).
		Watches(&corev1.Pod{}, handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, o client.Object) []reconcile.Request {
			return r.recordsWith(ctx, client.MatchingFields{workloadIndex: o.GetNamespace() + "/" + o.GetLabels()[vmPodLabel]})
		}), builder.WithPredicates(isVMPod)).
		Complete(r)
}

func (r *reconciler) recordsWith(ctx context.Context, opt client.ListOption) []reconcile.Request {
	ips := &fabricv1.IPList{}
	if err := r.client.List(ctx, ips, opt); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "list IP records")
		return nil
	}
	return requests(ips.Items)
}

// requests names the IPAllocation of each record that has a namespace.
func requests(ips []fabricv1.IP) []reconcile.Request {
	var out []reconcile.Request
	for _, ip := range ips {
		if ip.Spec.Namespace != "" {
			out = append(out, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: ip.Spec.Namespace, Name: ip.Name}})
		}
	}
	return out
}

func (r *reconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	current := &netv1.IPAllocation{}
	exists := true
	if err := r.client.Get(ctx, req.NamespacedName, current); k8serrors.IsNotFound(err) {
		exists = false
	} else if err != nil {
		return reconcile.Result{}, err
	}
	if exists && current.Labels[netv1.LabelOwnerKind] != ownerKind {
		return reconcile.Result{}, nil
	}
	spec, err := r.wanted(ctx, req.NamespacedName)
	if err != nil {
		return reconcile.Result{}, err
	}
	if r.config().DryRun {
		return reconcile.Result{RequeueAfter: retryAfter}, nil
	}

	switch {
	case spec == nil && exists:
		return reconcile.Result{}, client.IgnoreNotFound(r.client.Delete(ctx, current))
	case spec == nil:
		return reconcile.Result{}, nil
	case !exists:
		err := r.client.Create(ctx, &netv1.IPAllocation{
			ObjectMeta: metav1.ObjectMeta{Namespace: req.Namespace, Name: req.Name, Labels: map[string]string{netv1.LabelOwnerKind: ownerKind}},
			Spec:       *spec,
		})
		// The namespace of the workload may be gone or going.
		if k8serrors.IsNotFound(err) || k8serrors.HasStatusCause(err, corev1.NamespaceTerminatingCause) {
			return reconcile.Result{}, nil
		}
		return reconcile.Result{}, err
	case equality.Semantic.DeepEqual(current.Spec, *spec):
		return reconcile.Result{}, nil
	default:
		current.Spec = *spec
		return reconcile.Result{}, r.client.Update(ctx, current)
	}
}

// wanted is what the IPAllocation shows. It is nil unless the record is of a workload in
// the subnet of a Subnet.
func (r *reconciler) wanted(ctx context.Context, key types.NamespacedName) (*netv1.IPAllocationSpec, error) {
	ip := &fabricv1.IP{}
	if err := r.client.Get(ctx, client.ObjectKey{Name: key.Name}, ip); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	if ip.Spec.Namespace != key.Namespace || !ip.DeletionTimestamp.IsZero() {
		return nil, nil
	}
	subnet := &fabricv1.Subnet{}
	if err := r.client.Get(ctx, client.ObjectKey{Name: ip.Spec.Subnet}, subnet); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	if subnet.Labels[netv1.LabelOwnerKind] != "Subnet" {
		return nil, nil
	}

	spec := &netv1.IPAllocationSpec{
		SubnetRef: netv1.ObjectRef{Name: subnet.Labels[netv1.LabelOwnerName]},
		OwnerKind: ip.Spec.PodType,
		OwnerName: ip.Spec.PodName,
		PodName:   ip.Spec.PodName,
		Addresses: []string{},
		MAC:       ip.Spec.MacAddress,
		NodeName:  ip.Spec.NodeName,
	}
	if ns := subnet.Labels[netv1.LabelOwnerNamespace]; ns != key.Namespace {
		spec.SubnetRef.Namespace = ns
	}
	for _, address := range []string{ip.Spec.V4IPAddress, ip.Spec.V6IPAddress} {
		if address != "" {
			spec.Addresses = append(spec.Addresses, address)
		}
	}
	switch spec.OwnerKind {
	case "":
		spec.OwnerKind = "Pod"
	case util.KindVirtualMachine:
		pod, err := r.vmPod(ctx, ip)
		if err != nil {
			return nil, err
		}
		spec.PodName = pod
	}
	return spec, nil
}

// vmPod is the pod of a VM on the node of its address. During a migration there is one on
// each node.
func (r *reconciler) vmPod(ctx context.Context, ip *fabricv1.IP) (string, error) {
	pods := &corev1.PodList{}
	if err := r.client.List(ctx, pods, client.InNamespace(ip.Spec.Namespace), client.MatchingLabels{vmPodLabel: ip.Spec.PodName}); err != nil {
		return "", err
	}
	for _, pod := range pods.Items {
		if pod.Spec.NodeName == ip.Spec.NodeName && pod.Status.Phase != corev1.PodSucceeded && pod.Status.Phase != corev1.PodFailed {
			return pod.Name, nil
		}
	}
	return "", nil
}
