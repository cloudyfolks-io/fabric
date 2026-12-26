package sharedservices

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"

	"github.com/ovn-kubernetes/libovsdb/ovsdb"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/ovs"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

// annotationClusterRouter remembers that the cluster router was attached here, so
// that only a port of ours is removed when the field is turned off.
const annotationClusterRouter = "network.cloudyfolks.io/shared-services-cluster-router"

// externalReconciler closes a shared services network between its members,
// attaches the cluster router and says whether identities can be taken.
type externalReconciler struct {
	client client.Client
	deps   *netapi.Deps
}

func (r *externalReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	ext := &netv1.ExternalNetwork{}
	if err := r.client.Get(ctx, req.NamespacedName, ext); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !serves(ext) {
		return r.remove(ctx, ext)
	}
	if !ext.DeletionTimestamp.IsZero() {
		if !controllerutil.ContainsFinalizer(ext, netv1.FinalizerSharedServices) {
			return ctrl.Result{}, nil
		}
		networks, err := listNetworks(ctx, r.client)
		if err != nil {
			return ctrl.Result{}, err
		}
		if members(networks, ext) == 0 {
			return r.remove(ctx, ext)
		}
	}
	dryRun := r.deps.Config().DryRun
	result := ctrl.Result{RequeueAfter: resyncPeriod}
	if dryRun {
		result.RequeueAfter = dryRunPeriod
	} else if err := r.patch(ctx, ext, func() { controllerutil.AddFinalizer(ext, netv1.FinalizerSharedServices) }); err != nil {
		return result, err
	}

	sw := ext.Status.OVNName
	if sw == "" {
		return result, nil
	}
	exists, err := r.deps.NB.LogicalSwitchExists(sw)
	if err != nil {
		return result, fmt.Errorf("find logical switch %s: %w", sw, err)
	}
	if !exists {
		return result, fmt.Errorf("logical switch %s of ExternalNetwork %s is not there yet", sw, ext.Name)
	}
	foreign, err := r.closeNetwork(ctx, ext, sw, dryRun)
	if err != nil {
		return result, err
	}
	if dryRun {
		return result, nil
	}
	if err := r.clusterRouter(ctx, ext, sw); err != nil {
		return result, err
	}
	return result, r.condition(ctx, ext, foreign)
}

func ownerOfExternal(ext *netv1.ExternalNetwork) netapi.Owner {
	return netapi.Owner{Kind: kindExternalNetwork, Name: ext.Name, UID: ext.UID}
}

// closeNetwork makes the ACL that drops traffic between members. An ACL with the
// same effect that another writer made counts. A drop of another writer with
// another match also drops, so its match is returned.
func (r *externalReconciler) closeNetwork(ctx context.Context, ext *netv1.ExternalNetwork, sw string, dryRun bool) (string, error) {
	match, ok := closedMatch(ext)
	if !ok {
		return "", nil
	}
	nb, ok := r.deps.NB.(aclClient)
	if !ok {
		return "", errors.New("the northbound client cannot write ACLs")
	}
	acls, err := nb.ListAcls(ovnnb.ACLDirectionToLport, map[string]string{"parent": sw})
	if err != nil {
		return "", fmt.Errorf("list the ACLs of %s: %w", sw, err)
	}
	owner := ownerOfExternal(ext).Value(netapi.WriterSharedServices)
	wanted := func(acl ovnnb.ACL) bool {
		return acl.Priority == netapi.ACLPrioritySharedServicesDrop && acl.Match == match && acl.Action == ovnnb.ACLActionDrop
	}
	foreign := ""
	for _, acl := range acls {
		if acl.Priority == netapi.ACLPrioritySharedServicesDrop && acl.Action == ovnnb.ACLActionDrop &&
			acl.Match != match && acl.ExternalIDs[netapi.OwnerKey] != owner {
			foreign = acl.Match
		}
	}
	present := slices.ContainsFunc(acls, wanted)
	stale := slices.ContainsFunc(acls, func(acl ovnnb.ACL) bool { return acl.ExternalIDs[netapi.OwnerKey] == owner && !wanted(acl) })
	if present && !stale {
		return foreign, nil
	}
	if dryRun {
		ctrl.LoggerFrom(ctx).Info("dry run: would close the network between its members", "switch", sw, "match", match)
		return foreign, nil
	}

	var ops []ovsdb.Operation
	if stale {
		if ops, err = r.deps.NB.DeleteAclsOps(sw, ovs.LogicalSwitchKey, "", map[string]string{netapi.OwnerKey: owner}); err != nil {
			return "", fmt.Errorf("remove the old ACL of %s: %w", sw, err)
		}
	}
	if !present {
		add, err := nb.CreateAclsOps(sw, ovs.LogicalSwitchKey, &ovnnb.ACL{
			UUID:        "shared_services_drop",
			Direction:   ovnnb.ACLDirectionToLport,
			Priority:    netapi.ACLPrioritySharedServicesDrop,
			Match:       match,
			Action:      ovnnb.ACLActionDrop,
			Tier:        util.NetpolACLTier,
			ExternalIDs: map[string]string{"parent": sw, "vendor": util.VendorTag, netapi.OwnerKey: owner},
		})
		if err != nil {
			return "", fmt.Errorf("add the ACL to %s: %w", sw, err)
		}
		ops = append(ops, add...)
	}
	if err := r.deps.NB.Transact("shared-services-acl "+strconv.Quote(sw), ops); err != nil {
		return "", fmt.Errorf("write the ACL of %s: %w", sw, err)
	}
	return foreign, nil
}

// aclClient is what of the northbound client the ovs.NbClient interface does not name.
type aclClient interface {
	ListAcls(direction string, externalIDs map[string]string) ([]ovnnb.ACL, error)
	CreateAclsOps(parentName, parentType string, acls ...*ovnnb.ACL) ([]ovsdb.Operation, error)
}

func (r *externalReconciler) clusterRouter(ctx context.Context, ext *netv1.ExternalNetwork, sw string) error {
	wanted := ext.Spec.SharedServices.AttachClusterRouter
	attached := ext.Annotations[annotationClusterRouter] != ""
	switch {
	case wanted:
		// The mark goes first: a port that is not remembered would stay.
		if !attached {
			if err := r.patch(ctx, ext, func() { metav1.SetMetaDataAnnotation(&ext.ObjectMeta, annotationClusterRouter, "true") }); err != nil {
				return err
			}
		}
		if _, _, err := r.deps.Router.AttachExternal(util.DefaultVpc, sw); err != nil {
			return fmt.Errorf("attach the cluster router to %s: %w", ext.Name, err)
		}
	case attached:
		if err := r.deps.Router.DetachExternal(util.DefaultVpc, sw); err != nil {
			return fmt.Errorf("detach the cluster router from %s: %w", ext.Name, err)
		}
		return r.patch(ctx, ext, func() { delete(ext.Annotations, annotationClusterRouter) })
	}
	return nil
}

// condition says whether the ranges can be used and identities are left.
func (r *externalReconciler) condition(ctx context.Context, ext *netv1.ExternalNetwork, foreign string) error {
	condition := metav1.Condition{
		Type: netv1.ConditionSharedServicesReady, Status: metav1.ConditionTrue,
		Reason: netv1.ReasonReady, ObservedGeneration: ext.Generation,
	}
	refuse := func(reason, message string) {
		condition.Status, condition.Reason, condition.Message = metav1.ConditionFalse, reason, message
	}
	networks, err := listNetworks(ctx, r.client)
	if err != nil {
		return err
	}
	rng, rangeErr := checkRanges(ext)
	switch {
	case !ext.DeletionTimestamp.IsZero():
		refuse(netv1.ReasonInUse, fmt.Sprintf("the deletion waits for %d Networks: delete them, or take their namespaces out of allowedNamespaces", members(networks, ext)))
	case rangeErr != nil:
		refuse(netv1.ReasonInvalid, rangeErr.Error())
	case foreign != "":
		refuse(netv1.ReasonConflict, fmt.Sprintf("another ACL of priority %d drops %q: remove it from the Subnet record", netapi.ACLPrioritySharedServicesDrop, foreign))
	default:
		used := map[string]bool{}
		without := 0
		for _, n := range networks {
			if identity, ok := identityOn(n, ext); ok {
				used[identity] = true
				continue
			}
			if !n.DeletionTimestamp.IsZero() || n.Status.OVNName == "" {
				continue
			}
			ok, err := permitted(ctx, r.client, ext, n)
			if err != nil {
				return err
			}
			if ok {
				without++
			}
		}
		if _, free := freeIdentity(rng, used); !free && without > 0 {
			refuse(netv1.ReasonRangeExhausted, fmt.Sprintf("%d Networks have no identity: %s is used up", without, rng))
		}
	}
	before := ext.DeepCopy()
	meta.SetStatusCondition(&ext.Status.Conditions, condition)
	if err := netapi.Publish(ctx, r.client, ext, before); err != nil {
		return fmt.Errorf("publish the condition of ExternalNetwork %s: %w", ext.Name, err)
	}
	return nil
}

// identityOn is the identity that n holds on ext.
func identityOn(n *netv1.Network, ext *netv1.ExternalNetwork) (string, bool) {
	i := slices.IndexFunc(n.Status.SharedServices, func(a netv1.SharedServicesAttachment) bool { return a.ExternalNetwork == ext.Name })
	if i < 0 {
		return "", false
	}
	return n.Status.SharedServices[i].Identity, true
}

// members counts the Networks that hold an identity on ext.
func members(networks []*netv1.Network, ext *netv1.ExternalNetwork) int {
	count := 0
	for _, n := range networks {
		if _, ok := identityOn(n, ext); ok {
			count++
		}
	}
	return count
}

// remove undoes what this controller made on a network that serves no Networks any more.
func (r *externalReconciler) remove(ctx context.Context, ext *netv1.ExternalNetwork) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(ext, netv1.FinalizerSharedServices) {
		return ctrl.Result{}, nil
	}
	if r.deps.Config().DryRun {
		return ctrl.Result{RequeueAfter: dryRunPeriod}, nil
	}
	networks, err := listNetworks(ctx, r.client)
	if err != nil {
		return ctrl.Result{}, err
	}
	// The network stays closed until its last member has left. A Network that
	// changes brings the reconciler back.
	if members(networks, ext) != 0 {
		return ctrl.Result{}, nil
	}
	sw := ext.Status.OVNName
	if sw != "" {
		if ext.Annotations[annotationClusterRouter] != "" {
			if err := r.deps.Router.DetachExternal(util.DefaultVpc, sw); err != nil {
				return ctrl.Result{}, fmt.Errorf("detach the cluster router from %s: %w", ext.Name, err)
			}
		}
		exists, err := r.deps.NB.LogicalSwitchExists(sw)
		if err != nil {
			return ctrl.Result{}, fmt.Errorf("find logical switch %s: %w", sw, err)
		}
		if exists {
			owner := ownerOfExternal(ext).Value(netapi.WriterSharedServices)
			if err := r.deps.NB.DeleteAcls(sw, ovs.LogicalSwitchKey, "", map[string]string{netapi.OwnerKey: owner}); err != nil {
				return ctrl.Result{}, fmt.Errorf("remove the ACL of %s: %w", sw, err)
			}
		}
	}
	if ext.DeletionTimestamp.IsZero() {
		before := ext.DeepCopy()
		meta.RemoveStatusCondition(&ext.Status.Conditions, netv1.ConditionSharedServicesReady)
		if err := netapi.Publish(ctx, r.client, ext, before); err != nil {
			return ctrl.Result{}, fmt.Errorf("remove the condition of ExternalNetwork %s: %w", ext.Name, err)
		}
	}
	return ctrl.Result{}, r.patch(ctx, ext, func() {
		controllerutil.RemoveFinalizer(ext, netv1.FinalizerSharedServices)
		delete(ext.Annotations, annotationClusterRouter)
	})
}

// patch writes the change of the metadata of ext, if it is one.
func (r *externalReconciler) patch(ctx context.Context, ext *netv1.ExternalNetwork, change func()) error {
	before := ext.DeepCopy()
	change()
	if slices.Equal(before.Finalizers, ext.Finalizers) && len(before.Annotations) == len(ext.Annotations) {
		return nil
	}
	err := r.client.Patch(ctx, ext, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
	if client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("patch ExternalNetwork %s: %w", ext.Name, err)
	}
	return nil
}
