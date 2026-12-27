// Package providernetwork keeps the record of each ProviderNetwork.
package providernetwork

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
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
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
)

const (
	kind = "ProviderNetwork"
	// The bridge of a provider network is "br-<name>", and an interface name has at most 15 characters.
	maxNameLength = 12
	// Nothing watches the configuration, and nothing tells when a user of a record goes.
	recheck = time.Minute
	waiting = 5 * time.Second
)

// Setup adds the controller to the manager.
func Setup(mgr manager.Manager, d *netapi.Deps) error {
	r := &reconciler{client: mgr.GetClient(), reader: mgr.GetAPIReader(), deps: d}
	all := handler.EnqueueRequestsFromMapFunc(r.all)
	return ctrl.NewControllerManagedBy(mgr).Named("providernetwork").
		For(&netv1.ProviderNetwork{}).
		Watches(&fabricv1.ProviderNetwork{}, all).
		Watches(&fabricv1.Vlan{}, all).
		Watches(&netv1.ExternalNetwork{}, all).
		Complete(r)
}

// RecordName is the name of the record of a ProviderNetwork.
func RecordName(pn *netv1.ProviderNetwork) string {
	return netapi.OVNName(pn, "", func(_, name string) string { return name })
}

type reconciler struct {
	client client.Client
	reader client.Reader
	deps   *netapi.Deps
}

func (r *reconciler) all(ctx context.Context, _ client.Object) []reconcile.Request {
	list := &netv1.ProviderNetworkList{}
	if err := r.client.List(ctx, list); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "list ProviderNetworks")
		return nil
	}
	requests := make([]reconcile.Request, len(list.Items))
	for i := range list.Items {
		requests[i] = reconcile.Request{NamespacedName: types.NamespacedName{Name: list.Items[i].Name}}
	}
	return requests
}

func (r *reconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	pn := &netv1.ProviderNetwork{}
	if err := r.client.Get(ctx, req.NamespacedName, pn); err != nil {
		return reconcile.Result{}, client.IgnoreNotFound(err)
	}
	if !pn.DeletionTimestamp.IsZero() {
		return r.delete(ctx, pn)
	}

	dryRun := r.deps.Config().DryRun
	if !dryRun && controllerutil.AddFinalizer(pn, netv1.Finalizer) {
		if err := r.client.Update(ctx, pn); err != nil {
			return reconcile.Result{}, err
		}
	}
	before := pn.DeepCopy()
	result, err := r.sync(ctx, pn, dryRun)
	if refusal := (*netapi.Refusal)(nil); errors.As(err, &refusal) {
		netapi.Refuse(&pn.Status.Status, pn.Generation, refusal.Reason, refusal.Message)
		r.deps.Recorder.Event(pn, corev1.EventTypeWarning, refusal.Reason, refusal.Message)
		result, err = reconcile.Result{RequeueAfter: recheck}, nil
	}
	if err != nil {
		return reconcile.Result{}, err
	}
	return result, netapi.Publish(ctx, r.client, pn, before)
}

func (r *reconciler) sync(ctx context.Context, pn *netv1.ProviderNetwork, dryRun bool) (reconcile.Result, error) {
	name := RecordName(pn)
	if len(name) > maxNameLength {
		return reconcile.Result{}, &netapi.Refusal{Reason: netv1.ReasonInvalid, Message: fmt.Sprintf("the name %s has more than %d characters, so its bridge cannot be named", name, maxNameLength)}
	}
	current := &fabricv1.ProviderNetwork{}
	err := r.reader.Get(ctx, types.NamespacedName{Name: name}, current)
	if client.IgnoreNotFound(err) != nil {
		return reconcile.Result{}, err
	}
	if err == nil && current.Spec.DefaultInterface != pn.Spec.DefaultInterface {
		return reconcile.Result{}, &netapi.Refusal{Reason: netv1.ReasonConflict, Message: fmt.Sprintf("the provider network %s exists with the interface %s", name, current.Spec.DefaultInterface)}
	}

	desired := record(pn, name)
	// A record without an owner is what runs: it is taken over only when nothing of it changes.
	if current.UID != "" && current.Labels[netv1.LabelOwnerUID] == "" {
		change, err := Changes(ctx, r.reader, desired, ownedFields...)
		if err != nil {
			return reconcile.Result{}, err
		}
		if change != "" {
			return reconcile.Result{}, &netapi.Refusal{Reason: netv1.ReasonConflict, Message: "taking over the record would " + change}
		}
	}
	if dryRun {
		change, err := Changes(ctx, r.reader, desired, ownedFields...)
		if err != nil {
			return reconcile.Result{}, err
		}
		if change != "" {
			netapi.Accept(&pn.Status.Status, pn.Generation)
			netapi.NotReady(&pn.Status.Status, pn.Generation, netv1.ReasonPending, "dry run: would "+change)
			return reconcile.Result{RequeueAfter: recheck}, nil
		}
	} else {
		owner := netapi.Owner{Kind: kind, Name: pn.Name, UID: pn.UID}
		if err := netapi.ApplyRecord(ctx, r.client, owner, desired); err != nil {
			if errors.Is(err, netapi.ErrRecordTaken) {
				return reconcile.Result{}, &netapi.Refusal{Reason: netv1.ReasonConflict, Message: err.Error()}
			}
			return reconcile.Result{}, err
		}
	}
	netapi.Accept(&pn.Status.Status, pn.Generation)
	return reconcile.Result{RequeueAfter: recheck}, r.status(ctx, pn, current)
}

func (r *reconciler) status(ctx context.Context, pn *netv1.ProviderNetwork, current *fabricv1.ProviderNetwork) error {
	vlans := &fabricv1.VlanList{}
	if err := r.reader.List(ctx, vlans); err != nil {
		return err
	}
	var ids []int32
	for _, v := range vlans.Items {
		if v.Spec.Provider == RecordName(pn) {
			ids = append(ids, int32(v.Spec.ID)) // #nosec G115 -- a VLAN id is at most 4095
		}
	}
	slices.Sort(ids)
	pn.Status.VLANs = slices.Compact(ids)
	pn.Status.ReadyNodes = current.Status.ReadyNodes
	pn.Status.NotReadyNodes = current.Status.NotReadyNodes

	switch {
	case current.Status.Ready && len(current.Status.ReadyNodes) != 0:
		netapi.Ready(&pn.Status.Status, pn.Generation)
	case len(current.Status.NotReadyNodes) != 0:
		netapi.NotReady(&pn.Status.Status, pn.Generation, netv1.ReasonPending, "not ready on "+strings.Join(current.Status.NotReadyNodes, ", "))
	default:
		netapi.NotReady(&pn.Status.Status, pn.Generation, netv1.ReasonPending, "no node has reported yet")
	}
	return nil
}

// ownedFields are the whole spec of the record: the object states all of it.
var ownedFields = []string{
	"defaultInterface", "customInterfaces", "nodeSelector", "excludeNodes", "exchangeLinkName",
	"autoCreateVlanSubinterfaces", "preserveVlanInterfaces", "vlanInterfaces",
}

func record(pn *netv1.ProviderNetwork, name string) *fabricv1.ProviderNetwork {
	var custom []fabricv1.CustomInterface
	for _, c := range pn.Spec.CustomInterfaces {
		custom = append(custom, fabricv1.CustomInterface{Interface: c.Interface, Nodes: c.Nodes})
	}
	return &fabricv1.ProviderNetwork{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: fabricv1.ProviderNetworkSpec{
			DefaultInterface:            pn.Spec.DefaultInterface,
			CustomInterfaces:            custom,
			NodeSelector:                pn.Spec.NodeSelector,
			ExcludeNodes:                pn.Spec.ExcludeNodes,
			ExchangeLinkName:            pn.Spec.ExchangeLinkName,
			AutoCreateVlanSubinterfaces: pn.Spec.AutoCreateVlanSubinterfaces,
			PreserveVlanInterfaces:      pn.Spec.PreserveVlanInterfaces,
			VlanInterfaces:              pn.Spec.VlanInterfaces,
		},
	}
}

func (r *reconciler) delete(ctx context.Context, pn *netv1.ProviderNetwork) (reconcile.Result, error) {
	if !controllerutil.ContainsFinalizer(pn, netv1.Finalizer) {
		return reconcile.Result{}, nil
	}
	before := pn.DeepCopy()
	hold := func(reason, message string) (reconcile.Result, error) {
		netapi.NotReady(&pn.Status.Status, pn.Generation, reason, message)
		return reconcile.Result{RequeueAfter: waiting}, netapi.Publish(ctx, r.client, pn, before)
	}
	if r.deps.Config().DryRun {
		return hold(netv1.ReasonPending, "dry run: would delete the record "+RecordName(pn))
	}
	users, err := r.users(ctx, pn)
	if err != nil {
		return reconcile.Result{}, err
	}
	if len(users) != 0 {
		return hold(netv1.ReasonInUse, "waits for "+strings.Join(users, ", "))
	}
	current := &fabricv1.ProviderNetwork{ObjectMeta: metav1.ObjectMeta{Name: RecordName(pn)}}
	owner := netapi.Owner{Kind: kind, Name: pn.Name, UID: pn.UID}
	if err := netapi.DeleteRecord(ctx, r.client, owner, current); err != nil && !k8serrors.IsConflict(err) {
		return reconcile.Result{}, err
	}
	controllerutil.RemoveFinalizer(pn, netv1.Finalizer)
	return reconcile.Result{}, client.IgnoreNotFound(r.client.Update(ctx, pn))
}

// users are the ExternalNetworks of the ProviderNetwork and, when there are none, the Vlans
// of the record that goes with it.
func (r *reconciler) users(ctx context.Context, pn *netv1.ProviderNetwork) ([]string, error) {
	externals := &netv1.ExternalNetworkList{}
	if err := r.reader.List(ctx, externals); err != nil {
		return nil, err
	}
	var users []string
	for _, e := range externals.Items {
		if ref := e.Spec.ProviderNetworkRef; ref != nil && ref.Name == pn.Name {
			users = append(users, "ExternalNetwork "+e.Name)
		}
	}
	if len(users) != 0 {
		return users, nil
	}
	record := &fabricv1.ProviderNetwork{}
	if err := r.reader.Get(ctx, types.NamespacedName{Name: RecordName(pn)}, record); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	// A refused object never owned the record, so its Vlans do not keep the object.
	if record.Labels[netv1.LabelOwnerKind] != kind || record.Labels[netv1.LabelOwnerName] != pn.Name {
		return nil, nil
	}
	vlans := &fabricv1.VlanList{}
	if err := r.reader.List(ctx, vlans); err != nil {
		return nil, err
	}
	for _, v := range vlans.Items {
		if v.Spec.Provider == RecordName(pn) {
			users = append(users, "Vlan "+v.Name)
		}
	}
	return users, nil
}
