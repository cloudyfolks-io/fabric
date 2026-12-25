// Package securitygroup keeps each SecurityGroup.
//
// The compiler of pkg/feature/secgroup writes the ACLs of the port group. The record of
// the engine has no rules: it makes the engine keep the ports of the port group and the
// addresses of its address sets.
package securitygroup

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/feature/secgroup"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/ovs"
)

const (
	kind = "SecurityGroup"
	// recheck is for what no watch reports: the ConfigMap, a freed record, and a
	// failure behind a missing reference.
	recheck = time.Minute
)

// compiler is what pkg/feature/secgroup does.
type compiler struct {
	sync   func(ovs.NbClient, netapi.Owner, string, netv1.SecurityGroupSpec, secgroup.Remote) error
	delete func(ovs.NbClient, string) error
}

type reconciler struct {
	client   client.Client
	deps     *netapi.Deps
	compiler compiler
}

// Setup adds the controller to the manager.
func Setup(mgr manager.Manager, d *netapi.Deps) error {
	return add(mgr, d, compiler{sync: secgroup.Sync, delete: secgroup.Delete})
}

func add(mgr manager.Manager, d *netapi.Deps, c compiler) error {
	r := &reconciler{client: mgr.GetClient(), deps: d, compiler: c}
	return ctrl.NewControllerManagedBy(mgr).
		Named("securitygroup").
		For(&netv1.SecurityGroup{}).
		Watches(&netv1.SecurityGroup{}, handler.EnqueueRequestsFromMapFunc(r.referrers)).
		Watches(&fabricv1.SecurityGroup{}, handler.EnqueueRequestsFromMapFunc(ownerOfRecord)).
		Complete(r)
}

func ownerOfRecord(_ context.Context, record client.Object) []reconcile.Request {
	labels := record.GetLabels()
	if labels[netv1.LabelOwnerKind] != kind {
		return nil
	}
	return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: labels[netv1.LabelOwnerNamespace], Name: labels[netv1.LabelOwnerName]}}}
}

// referrers are the groups with a rule that names the changed group.
func (r *reconciler) referrers(ctx context.Context, changed client.Object) []reconcile.Request {
	groups := &netv1.SecurityGroupList{}
	if err := r.client.List(ctx, groups, client.InNamespace(changed.GetNamespace())); err != nil {
		klog.Errorf("list security groups of %s: %v", changed.GetNamespace(), err)
		return nil
	}
	var out []reconcile.Request
	for _, g := range groups.Items {
		if g.Name != changed.GetName() && slices.Contains(referenced(g.Spec), changed.GetName()) {
			out = append(out, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&g)})
		}
	}
	return out
}

// referenced are the groups that the rules name.
func referenced(spec netv1.SecurityGroupSpec) []string {
	var names []string
	add := func(p netv1.Peer) {
		if p.SecurityGroupRef != nil && !slices.Contains(names, p.SecurityGroupRef.Name) {
			names = append(names, p.SecurityGroupRef.Name)
		}
	}
	for _, rule := range spec.Ingress {
		add(rule.From)
	}
	for _, rule := range spec.Egress {
		add(rule.To)
	}
	return names
}

func (r *reconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	group := &netv1.SecurityGroup{}
	if err := r.client.Get(ctx, req.NamespacedName, group); err != nil {
		return reconcile.Result{}, client.IgnoreNotFound(err)
	}
	dryRun := r.deps.Config().DryRun
	if !group.DeletionTimestamp.IsZero() {
		return r.remove(ctx, group, dryRun)
	}
	if !dryRun {
		if err := r.setFinalizer(ctx, group, controllerutil.AddFinalizer); err != nil {
			return reconcile.Result{}, err
		}
	}
	before := group.DeepCopy()
	result, err := r.program(ctx, group, dryRun)
	return result, errors.Join(err, netapi.Publish(ctx, r.client, group, before))
}

func (r *reconciler) setFinalizer(ctx context.Context, group *netv1.SecurityGroup, change func(client.Object, string) bool) error {
	before := group.DeepCopy()
	if !change(group, netv1.Finalizer) {
		return nil
	}
	return r.client.Patch(ctx, group, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
}

func ownerOf(group *netv1.SecurityGroup) netapi.Owner {
	return netapi.Owner{Kind: kind, Namespace: group.Namespace, Name: group.Name, UID: group.UID}
}

func recordOf(group *netv1.SecurityGroup) string {
	return netapi.OVNName(group, group.Status.OVNName, netv1.SecurityGroupRecordName)
}

// resolve returns the port groups of the referenced groups and the names without one. A
// group need not be reconciled yet: its port group follows from the name of its record. A
// group that counted as missing until then would lose the allow rules that an adopted
// referrer already has.
func (r *reconciler) resolve(ctx context.Context, group *netv1.SecurityGroup) (map[string]string, []string, error) {
	found := map[string]string{}
	var missing []string
	for _, name := range referenced(group.Spec) {
		other := group
		if name != group.Name {
			other = &netv1.SecurityGroup{}
			err := r.client.Get(ctx, types.NamespacedName{Namespace: group.Namespace, Name: name}, other)
			if client.IgnoreNotFound(err) != nil {
				return nil, nil, err
			}
			if err != nil || !other.DeletionTimestamp.IsZero() {
				missing = append(missing, name)
				continue
			}
			taken, err := r.recordTaken(ctx, other)
			if err != nil {
				return nil, nil, err
			}
			if taken {
				missing = append(missing, name)
				continue
			}
		}
		found[name] = ovs.GetSgPortGroupName(recordOf(other))
	}
	return found, missing, nil
}

// recordTaken says whether the group cannot have its record, because another object owns it.
func (r *reconciler) recordTaken(ctx context.Context, group *netv1.SecurityGroup) (bool, error) {
	if group.Status.OVNName != "" {
		return false, nil
	}
	record := &fabricv1.SecurityGroup{}
	if err := r.client.Get(ctx, types.NamespacedName{Name: recordOf(group)}, record); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	return record.Labels[netv1.LabelOwnerUID] != "" && !ownedBy(record, group), nil
}

// ownedBy compares by name, as netapi.ApplyRecord does.
func ownedBy(record *fabricv1.SecurityGroup, group *netv1.SecurityGroup) bool {
	l := record.Labels
	return l[netv1.LabelOwnerKind] == kind && l[netv1.LabelOwnerNamespace] == group.Namespace && l[netv1.LabelOwnerName] == group.Name
}

func (r *reconciler) program(ctx context.Context, group *netv1.SecurityGroup, dryRun bool) (reconcile.Result, error) {
	status, generation := &group.Status.Status, group.Generation
	name := recordOf(group)
	portGroup := ovs.GetSgPortGroupName(name)
	remotes, missing, err := r.resolve(ctx, group)
	if err != nil {
		return reconcile.Result{}, err
	}
	notFound := "security group not found: " + strings.Join(missing, ", ")

	if dryRun {
		if len(missing) != 0 {
			netapi.Refuse(status, generation, netv1.ReasonRefNotFound, notFound)
		} else {
			netapi.Accept(status, generation)
			netapi.NotReady(status, generation, netv1.ReasonPending, "dry run: port group "+portGroup+" is not changed")
		}
		klog.Infof("dry run: security group %s/%s would program port group %s of record %s", group.Namespace, group.Name, portGroup, name)
		return reconcile.Result{RequeueAfter: recheck}, nil
	}

	owner := ownerOf(group)
	// The rules of an adopted record stay until the compiled ones are in place.
	err = netapi.ApplyRecordFields(ctx, r.client, owner, &fabricv1.SecurityGroup{ObjectMeta: metav1.ObjectMeta{Name: name}})
	if errors.Is(err, netapi.ErrRecordTaken) {
		netapi.Refuse(status, generation, netv1.ReasonConflict, err.Error())
		return reconcile.Result{RequeueAfter: recheck}, nil
	}
	if err != nil {
		return reconcile.Result{}, fmt.Errorf("apply record %s: %w", name, err)
	}
	group.Status.OVNName = name

	err = r.compiler.sync(r.deps.NB, owner, portGroup, group.Spec, func(other string) (string, bool) {
		pg, ok := remotes[other]
		return pg, ok
	})
	if len(missing) != 0 {
		// The error of the compiler says which rules are programmed without the group. It
		// joins a failed write to it, so only the bare error stands for the reference alone.
		if bare, ok := err.(*secgroup.MissingGroupsError); ok { //nolint:errorlint
			notFound = bare.Error()
		} else if err != nil {
			netapi.Refuse(status, generation, netv1.ReasonRefNotFound, notFound+"; "+err.Error())
			return reconcile.Result{}, fmt.Errorf("program port group %s: %w", portGroup, err)
		}
		netapi.Refuse(status, generation, netv1.ReasonRefNotFound, notFound)
		return reconcile.Result{RequeueAfter: recheck}, nil
	}
	netapi.Accept(status, generation)
	if err != nil {
		netapi.NotReady(status, generation, netv1.ReasonPending, err.Error())
		return reconcile.Result{}, fmt.Errorf("program port group %s: %w", portGroup, err)
	}

	synced, err := r.syncedByEngine(ctx, name)
	if err != nil {
		return reconcile.Result{}, err
	}
	if synced {
		netapi.Ready(status, generation)
	} else {
		netapi.NotReady(status, generation, netv1.ReasonPending, "waiting for the ports of port group "+portGroup)
	}
	return reconcile.Result{}, nil
}

// syncedByEngine takes the rules of an earlier release out of the record, which the engine
// would program beside the compiled ones, and says whether the engine is done with it.
func (r *reconciler) syncedByEngine(ctx context.Context, name string) (bool, error) {
	record := &fabricv1.SecurityGroup{}
	if err := r.client.Get(ctx, types.NamespacedName{Name: name}, record); err != nil {
		// The cache may not have a new record yet. Its event comes.
		return false, client.IgnoreNotFound(err)
	}
	if !equality.Semantic.DeepEqual(record.Spec, fabricv1.SecurityGroupSpec{}) {
		record.Spec = fabricv1.SecurityGroupSpec{}
		if err := r.client.Update(ctx, record); err != nil {
			return false, fmt.Errorf("remove the rules of record %s: %w", name, err)
		}
	}
	s := record.Status
	return s.ObservedGeneration == record.Generation && s.IngressLastSyncSuccess && s.EgressLastSyncSuccess &&
		s.PortGroup == ovs.GetSgPortGroupName(name), nil
}

func (r *reconciler) remove(ctx context.Context, group *netv1.SecurityGroup, dryRun bool) (reconcile.Result, error) {
	if !controllerutil.ContainsFinalizer(group, netv1.Finalizer) {
		return reconcile.Result{}, nil
	}
	name := recordOf(group)
	if dryRun {
		klog.Infof("dry run: security group %s/%s would delete record %s and its port group", group.Namespace, group.Name, name)
		return reconcile.Result{RequeueAfter: recheck}, nil
	}

	record := &fabricv1.SecurityGroup{ObjectMeta: metav1.ObjectMeta{Name: name}}
	err := r.client.Get(ctx, types.NamespacedName{Name: name}, record)
	if client.IgnoreNotFound(err) != nil {
		return reconcile.Result{}, err
	}
	// Without a record only a group that had it leaves a port group behind.
	ours := err != nil && group.Status.OVNName != ""
	if err == nil {
		ours = ownedBy(record, group)
	}
	if ours {
		// The record first: the engine then deletes what it still writes for it.
		if err := netapi.DeleteRecord(ctx, r.client, ownerOf(group), record); err != nil {
			return reconcile.Result{}, fmt.Errorf("delete record %s: %w", name, err)
		}
		if err := r.compiler.delete(r.deps.NB, ovs.GetSgPortGroupName(name)); err != nil {
			return reconcile.Result{}, fmt.Errorf("delete the port group of record %s: %w", name, err)
		}
	}
	return reconcile.Result{}, r.setFinalizer(ctx, group, controllerutil.RemoveFinalizer)
}
