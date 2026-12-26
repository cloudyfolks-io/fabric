// Package ippool keeps the record of each IPPool.
package ippool

import (
	"context"
	"errors"
	"math"
	"math/big"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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
	kind       = "IPPool"
	kindSubnet = "Subnet"
	// What no event reports: the end of a dry run, and a record that its owner lets go.
	retryAfter = 30 * time.Second
)

type reconciler struct {
	client client.Client
	config func() netapi.Config
}

// Setup adds the controller to the manager.
func Setup(mgr manager.Manager, d *netapi.Deps) error {
	r := &reconciler{client: mgr.GetClient(), config: d.Config}
	return ctrl.NewControllerManagedBy(mgr).
		Named("ippool").
		For(&netv1.IPPool{}).
		Watches(&netv1.Subnet{}, handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, o client.Object) []reconcile.Request {
			return r.poolsOf(ctx, o.GetNamespace(), o.GetName())
		})).
		Watches(&fabricv1.Subnet{}, handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, o client.Object) []reconcile.Request {
			l := o.GetLabels()
			if l[netv1.LabelOwnerKind] != kindSubnet {
				return nil
			}
			return r.poolsOf(ctx, l[netv1.LabelOwnerNamespace], l[netv1.LabelOwnerName])
		})).
		Watches(&fabricv1.IPPool{}, handler.EnqueueRequestsFromMapFunc(func(_ context.Context, o client.Object) []reconcile.Request {
			l := o.GetLabels()
			if l[netv1.LabelOwnerKind] != kind {
				return nil
			}
			return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: l[netv1.LabelOwnerNamespace], Name: l[netv1.LabelOwnerName]}}}
		})).
		Complete(r)
}

func (r *reconciler) poolsOf(ctx context.Context, namespace, subnet string) []reconcile.Request {
	pools := &netv1.IPPoolList{}
	if err := r.client.List(ctx, pools, client.InNamespace(namespace)); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "list the IPPools of a Subnet", "namespace", namespace, "subnet", subnet)
		return nil
	}
	var requests []reconcile.Request
	for _, p := range pools.Items {
		if p.Spec.SubnetRef.Name == subnet {
			requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&p)})
		}
	}
	return requests
}

func (r *reconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	pool := &netv1.IPPool{}
	if err := r.client.Get(ctx, req.NamespacedName, pool); err != nil {
		return reconcile.Result{}, client.IgnoreNotFound(err)
	}
	owner := netapi.Owner{Kind: kind, Namespace: pool.Namespace, Name: pool.Name, UID: pool.UID}
	dryRun := r.config().DryRun

	if !pool.DeletionTimestamp.IsZero() {
		if !controllerutil.ContainsFinalizer(pool, netv1.Finalizer) {
			return reconcile.Result{}, nil
		}
		if dryRun {
			return reconcile.Result{RequeueAfter: retryAfter}, nil
		}
		record := &fabricv1.IPPool{ObjectMeta: metav1.ObjectMeta{Name: recordName(pool)}}
		if err := netapi.DeleteRecord(ctx, r.client, owner, record); err != nil {
			return reconcile.Result{}, err
		}
		controllerutil.RemoveFinalizer(pool, netv1.Finalizer)
		return reconcile.Result{}, r.client.Update(ctx, pool)
	}
	if !dryRun && controllerutil.AddFinalizer(pool, netv1.Finalizer) {
		if err := r.client.Update(ctx, pool); err != nil {
			return reconcile.Result{}, err
		}
	}

	before := pool.DeepCopy()
	result, err := r.program(ctx, pool, owner, dryRun)
	if err != nil {
		return reconcile.Result{}, err
	}
	if dryRun {
		result.RequeueAfter = retryAfter
	}
	return result, netapi.Publish(ctx, r.client, pool, before)
}

func recordName(pool *netv1.IPPool) string {
	return netapi.OVNName(pool, "", netv1.RecordName)
}

// program writes the record of the pool and sets the status of the pool.
func (r *reconciler) program(ctx context.Context, pool *netv1.IPPool, owner netapi.Owner, dryRun bool) (reconcile.Result, error) {
	status, generation := &pool.Status.Status, pool.Generation
	pending := func(message string) {
		netapi.Accept(status, generation)
		netapi.NotReady(status, generation, netv1.ReasonPending, message)
	}

	subnet, found, err := r.subnetRecord(ctx, pool.Namespace, pool.Spec.SubnetRef.Name)
	switch {
	case k8serrors.IsNotFound(err):
		netapi.Refuse(status, generation, netv1.ReasonRefNotFound, "there is no Subnet "+pool.Spec.SubnetRef.Name)
		return reconcile.Result{}, nil
	case err != nil:
		return reconcile.Result{}, err
	case !found:
		pending("the Subnet is not programmed yet")
		return reconcile.Result{}, nil
	}

	name := recordName(pool)
	current := &fabricv1.IPPool{}
	exists := true
	if err := r.client.Get(ctx, client.ObjectKey{Name: name}, current); k8serrors.IsNotFound(err) {
		exists = false
	} else if err != nil {
		return reconcile.Result{}, err
	}
	labels := current.Labels
	ours := labels[netv1.LabelOwnerKind] == owner.Kind && labels[netv1.LabelOwnerNamespace] == owner.Namespace && labels[netv1.LabelOwnerName] == owner.Name
	upToDate := exists && ours && current.Spec.Subnet == subnet && slices.Equal(current.Spec.IPs, pool.Spec.IPs)

	switch {
	case exists && !current.DeletionTimestamp.IsZero():
		pending("the old record is being deleted")
		return reconcile.Result{}, nil
	case exists && !ours && labels[netv1.LabelOwnerUID] == "" && current.Spec.Subnet != subnet:
		netapi.Refuse(status, generation, netv1.ReasonConflict, "the record "+name+" is of another subnet")
		return reconcile.Result{RequeueAfter: retryAfter}, nil
	case exists && ours && current.Spec.Subnet != subnet && (len(current.Spec.Namespaces) > 0 || current.Spec.EnableAddressSet):
		// Only the record holds them, and the record of another subnet is a new one.
		netapi.Refuse(status, generation, netv1.ReasonInvalid,
			"the record "+name+" has namespaces or an address set, which a move to another subnet would lose: set subnetRef back")
		return reconcile.Result{}, nil
	case dryRun && !upToDate:
		pending("dry run: the record " + name + " is not written")
		return reconcile.Result{}, nil
	case exists && ours && current.Spec.Subnet != subnet:
		// The engine reads the subnet of a pool only when the pool is made.
		pending("the record of the old subnet is being deleted")
		return reconcile.Result{}, client.IgnoreNotFound(r.client.Delete(ctx, current, client.Preconditions{UID: &current.UID}))
	}

	if !dryRun {
		// The namespaces and the address set of an adopted record stay.
		err := netapi.ApplyRecordFields(ctx, r.client, owner, &fabricv1.IPPool{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec:       fabricv1.IPPoolSpec{Subnet: subnet, IPs: pool.Spec.IPs},
		}, "ips")
		if errors.Is(err, netapi.ErrRecordTaken) {
			netapi.Refuse(status, generation, netv1.ReasonConflict, err.Error())
			return reconcile.Result{RequeueAfter: retryAfter}, nil
		}
		if err != nil {
			return reconcile.Result{}, err
		}
	}

	pool.Status.Addresses = usage(current.Status)
	netapi.Accept(status, generation)
	condition := current.Status.GetCondition(fabricv1.Ready)
	switch {
	case upToDate && condition != nil && condition.Status == corev1.ConditionTrue:
		netapi.Ready(status, generation)
	case upToDate && condition != nil && condition.Status == corev1.ConditionFalse:
		netapi.NotReady(status, generation, netv1.ReasonNotProgrammed, condition.Message)
	default:
		netapi.NotReady(status, generation, netv1.ReasonPending, "the record is not programmed yet")
	}
	return reconcile.Result{}, nil
}

// subnetRecord is the name of the record of a Subnet, and whether the Subnet has it.
func (r *reconciler) subnetRecord(ctx context.Context, namespace, name string) (string, bool, error) {
	subnet := &netv1.Subnet{}
	if err := r.client.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, subnet); err != nil {
		return "", false, err
	}
	record := &fabricv1.Subnet{}
	recordName := netapi.OVNName(subnet, subnet.Status.OVNName, netv1.RecordName)
	if err := r.client.Get(ctx, client.ObjectKey{Name: recordName}, record); err != nil {
		return "", false, client.IgnoreNotFound(err)
	}
	l := record.Labels
	return recordName, l[netv1.LabelOwnerKind] == kindSubnet && l[netv1.LabelOwnerNamespace] == namespace && l[netv1.LabelOwnerName] == name, nil
}

func usage(status fabricv1.IPPoolStatus) []netv1.AddressUsage {
	var out []netv1.AddressUsage
	for _, f := range []struct {
		family           string
		available, using internal.BigInt
	}{
		{"IPv4", status.V4AvailableIPs, status.V4UsingIPs},
		{"IPv6", status.V6AvailableIPs, status.V6UsingIPs},
	} {
		total := new(big.Int).Add(&f.available.Int, &f.using.Int)
		if total.Sign() > 0 {
			out = append(out, netv1.AddressUsage{Family: f.family, Total: clamp(total), Used: clamp(&f.using.Int)})
		}
	}
	return out
}

// clamp keeps the count of an IPv6 range in an int64.
func clamp(n *big.Int) int64 {
	if !n.IsInt64() {
		return math.MaxInt64
	}
	return n.Int64()
}
