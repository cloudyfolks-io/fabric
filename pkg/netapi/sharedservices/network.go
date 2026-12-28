package sharedservices

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/handoff/route"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
)

type networkReconciler struct {
	client client.Client
	deps   *netapi.Deps
}

// leg is an identity of a Network together with the network that it is on.
type leg struct {
	netv1.SharedServicesAttachment
	ext *netv1.ExternalNetwork
}

func (r *networkReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	n := &netv1.Network{}
	if err := r.client.Get(ctx, req.NamespacedName, n); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	// The router of the cluster is attached by the ExternalNetwork, without an identity.
	if req.NamespacedName == netapi.ClusterNetwork {
		return ctrl.Result{}, nil
	}
	list, err := listExternals(ctx, r.client)
	if err != nil {
		return ctrl.Result{}, err
	}
	externals := map[string]*netv1.ExternalNetwork{}
	for _, ext := range list {
		externals[ext.Name] = ext
	}
	cfg := r.deps.Config()
	result := ctrl.Result{}
	if cfg.DryRun {
		result.RequeueAfter = dryRunPeriod
	}

	if !n.DeletionTimestamp.IsZero() {
		return result, r.delete(ctx, n, externals, cfg.DryRun)
	}

	var gone []leg
	for _, a := range n.Status.SharedServices {
		ext, ok := externals[a.ExternalNetwork]
		if !ok {
			continue
		}
		stays := serves(ext)
		if stays {
			if stays, err = permitted(ctx, r.client, ext, n); err != nil {
				return result, err
			}
		}
		if !stays {
			gone = append(gone, leg{a, ext})
		}
	}
	legs := slices.DeleteFunc(slices.Clone(n.Status.SharedServices), func(a netv1.SharedServicesAttachment) bool {
		return slices.ContainsFunc(gone, func(l leg) bool { return l.ExternalNetwork == a.ExternalNetwork })
	})

	for _, ext := range list {
		if !serves(ext) || ext.Status.OVNName == "" {
			continue
		}
		ok, err := permitted(ctx, r.client, ext, n)
		if err != nil {
			return result, err
		}
		if !ok {
			continue
		}
		if legs, err = r.identity(ctx, n, ext, legs, cfg.DryRun); err != nil {
			return result, err
		}
	}
	if len(legs) == 0 && len(gone) == 0 {
		return result, nil
	}
	if !cfg.DryRun {
		if err := r.record(ctx, n, slices.Concat(legs, attachments(gone))); err != nil {
			return result, err
		}
	}

	// While a network of a leg is unknown, the rows that exist stay as they are.
	nats, known := natRows(n, legs, externals)
	if n.Status.OVNName != "" && known {
		// Handoff NATs must always name an existing gateway port. The
		// services leg can be independent of Vpc.extraExternalSubnets.
		_, handoff := route.For(n.Status.OVNName)
		if !handoff || cfg.DryRun {
			if err := r.program(ctx, n, nats); err != nil {
				return result, fmt.Errorf("program the NAT rows of Network %s: %w", req, err)
			}
		}
		if !cfg.DryRun {
			for _, a := range legs {
				if _, _, err := r.deps.Router.AttachExternal(n.Status.OVNName, externals[a.ExternalNetwork].Status.OVNName); err != nil {
					return result, fmt.Errorf("attach router %s to %s: %w", n.Status.OVNName, a.ExternalNetwork, err)
				}
			}
			if handoff {
				if err := r.program(ctx, n, nats); err != nil {
					return result, fmt.Errorf("program the NAT rows of Network %s: %w", req, err)
				}
			}
		}
	}
	if cfg.DryRun || len(gone) == 0 || !known {
		return result, nil
	}
	for _, l := range gone {
		if err := r.detach(n, l); err != nil {
			return result, err
		}
	}
	return result, r.record(ctx, n, legs)
}

// program makes the NAT rows of n exactly these.
func (r *networkReconciler) program(ctx context.Context, n *netv1.Network, nats []netapi.NAT) error {
	if len(nats) == 0 {
		return r.deps.Program.Remove(ctx, ownerOf(n))
	}
	return r.deps.Program.Apply(ctx, ownerOf(n), nats, nil)
}

// serves says whether Networks are attached to ext. One that is being deleted keeps
// its members.
func serves(ext *netv1.ExternalNetwork) bool {
	return ext.Spec.Purpose == netv1.PurposeSharedServices
}

func attachments(legs []leg) []netv1.SharedServicesAttachment {
	out := make([]netv1.SharedServicesAttachment, len(legs))
	for i, l := range legs {
		out[i] = l.SharedServicesAttachment
	}
	return out
}

func ownerOf(n *netv1.Network) netapi.Owner {
	return netapi.Owner{Kind: kindNetwork, Namespace: n.Namespace, Name: n.Name, UID: n.UID}
}

func natRows(n *netv1.Network, legs []netv1.SharedServicesAttachment, externals map[string]*netv1.ExternalNetwork) ([]netapi.NAT, bool) {
	var nats []netapi.NAT
	for _, a := range legs {
		ext, ok := externals[a.ExternalNetwork]
		if !ok || ext.Status.OVNName == "" {
			return nil, false
		}
		for _, cidr := range snatCIDRs {
			nats = append(nats, netapi.NAT{Router: n.Status.OVNName, Type: "snat", ExternalIP: a.Identity, LogicalIP: cidr, ExternalNetwork: ext.Status.OVNName})
		}
	}
	return nats, true
}

// identity returns legs with the identity of n on ext: the recorded one, or a new one.
func (r *networkReconciler) identity(ctx context.Context, n *netv1.Network, ext *netv1.ExternalNetwork, legs []netv1.SharedServicesAttachment, dryRun bool) ([]netv1.SharedServicesAttachment, error) {
	networks, err := listNetworks(ctx, r.client)
	if err != nil {
		return nil, err
	}
	used := map[string]bool{}
	older := map[string]bool{}
	seenSelf := false
	for _, other := range networks {
		if other.UID == n.UID {
			seenSelf = true
			continue
		}
		for _, a := range other.Status.SharedServices {
			if a.ExternalNetwork != ext.Name {
				continue
			}
			used[a.Identity] = true
			if !seenSelf {
				older[a.Identity] = true
			}
		}
	}

	i := slices.IndexFunc(legs, func(a netv1.SharedServicesAttachment) bool { return a.ExternalNetwork == ext.Name })
	duplicate := i >= 0 && older[legs[i].Identity]
	if i >= 0 && !duplicate {
		if dryRun {
			return legs, nil
		}
		// A Network that was written after the start has no claim yet.
		_, err := r.deps.Addresses.Claim(ctx, netapi.Claim{Pool: ext.Status.OVNName, Key: claimKey(n), Addresses: []string{legs[i].Identity}})
		if err != nil {
			return nil, fmt.Errorf("claim the identity %s of Network %s/%s: %w", legs[i].Identity, n.Namespace, n.Name, err)
		}
		return legs, nil
	}
	// A duplicate stays until there is an identity that replaces it. A Network
	// without a router has nothing to attach and would only hold an address.
	if n.Status.OVNName == "" || !ext.DeletionTimestamp.IsZero() {
		return legs, nil
	}
	// The condition says that the network is closed between its members and that its
	// ranges can be used. With a Conflict it is closed more than was asked for.
	ready := meta.FindStatusCondition(ext.Status.Conditions, netv1.ConditionSharedServicesReady)
	if ready == nil || ready.ObservedGeneration != ext.Generation ||
		(ready.Status != metav1.ConditionTrue && ready.Reason != netv1.ReasonConflict) {
		return legs, nil
	}
	rng, err := checkRanges(ext)
	if err != nil {
		return legs, nil
	}
	for {
		address, ok := freeIdentity(rng, used)
		if !ok {
			r.deps.Recorder.Eventf(n, corev1.EventTypeWarning, netv1.ReasonRangeExhausted, "no identity is free in %s of ExternalNetwork %s", rng, ext.Name)
			return legs, nil
		}
		if dryRun {
			ctrl.LoggerFrom(ctx).Info("dry run: would take an identity", "externalNetwork", ext.Name, "identity", address)
			return legs, nil
		}
		_, err := r.deps.Addresses.Claim(ctx, netapi.Claim{Pool: ext.Status.OVNName, Key: claimKey(n), Addresses: []string{address}})
		var refusal *netapi.Refusal
		if errors.As(err, &refusal) && refusal.Reason == netv1.ReasonAddressInUse {
			used[address] = true
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("claim the identity %s: %w", address, err)
		}
		leg := netv1.SharedServicesAttachment{ExternalNetwork: ext.Name, Identity: address}
		if duplicate {
			legs = slices.Clone(legs)
			legs[i] = leg
			return legs, nil
		}
		return append(slices.Clip(legs), leg), nil
	}
}

// record writes the identities before anything is programmed with them.
func (r *networkReconciler) record(ctx context.Context, n *netv1.Network, legs []netv1.SharedServicesAttachment) error {
	before := n.DeepCopy()
	if len(legs) != 0 && controllerutil.AddFinalizer(n, netv1.FinalizerSharedServices) {
		if err := r.client.Patch(ctx, n, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
			return fmt.Errorf("add the finalizer: %w", err)
		}
		before = n.DeepCopy()
	}
	slices.SortFunc(legs, func(a, b netv1.SharedServicesAttachment) int {
		return strings.Compare(a.ExternalNetwork, b.ExternalNetwork)
	})
	n.Status.SharedServices = legs
	if err := netapi.Publish(ctx, r.client, n, before); err != nil {
		return fmt.Errorf("record the identities: %w", err)
	}
	if len(legs) != 0 {
		return nil
	}
	return r.release(ctx, n)
}

// detach removes the router port and gives the identity back. The NAT rows go first.
func (r *networkReconciler) detach(n *netv1.Network, l leg) error {
	sw := l.ext.Name
	if l.ext.Status.OVNName != "" {
		sw = l.ext.Status.OVNName
	}
	if n.Status.OVNName != "" {
		if err := r.deps.Router.DetachExternal(n.Status.OVNName, sw); err != nil {
			return fmt.Errorf("detach router %s from %s: %w", n.Status.OVNName, l.ExternalNetwork, err)
		}
	}
	r.deps.Addresses.Release(sw, claimKey(n))
	return nil
}

func (r *networkReconciler) delete(ctx context.Context, n *netv1.Network, externals map[string]*netv1.ExternalNetwork, dryRun bool) error {
	if !controllerutil.ContainsFinalizer(n, netv1.FinalizerSharedServices) {
		return nil
	}
	if dryRun {
		ctrl.LoggerFrom(ctx).Info("dry run: would remove the shared services attachment")
		return nil
	}
	// The Network itself stays while it has Subnets, and their workloads keep the services.
	subnets, err := r.hasSubnets(ctx, n)
	if err != nil || subnets {
		return err
	}
	if err := r.deps.Program.Remove(ctx, ownerOf(n)); err != nil {
		return fmt.Errorf("remove the NAT rows: %w", err)
	}
	for _, a := range n.Status.SharedServices {
		ext, ok := externals[a.ExternalNetwork]
		if !ok {
			ext = &netv1.ExternalNetwork{}
			ext.Name = a.ExternalNetwork
		}
		if err := r.detach(n, leg{a, ext}); err != nil {
			return err
		}
	}
	return r.release(ctx, n)
}

// hasSubnets says whether a Subnet that may be in n is there.
func (r *networkReconciler) hasSubnets(ctx context.Context, n *netv1.Network) (bool, error) {
	list := &netv1.SubnetList{}
	if err := r.client.List(ctx, list); err != nil {
		return false, fmt.Errorf("list Subnets: %w", err)
	}
	for i := range list.Items {
		s := &list.Items[i]
		if networkOf(s) != client.ObjectKeyFromObject(n) {
			continue
		}
		ok, err := netapi.Permitted(ctx, r.client, n.Namespace, n.Spec.AllowedNamespaces, s.Namespace)
		if err != nil || ok {
			return ok, err
		}
	}
	return false, nil
}

// release removes the finalizer.
func (r *networkReconciler) release(ctx context.Context, n *netv1.Network) error {
	before := n.DeepCopy()
	if !controllerutil.RemoveFinalizer(n, netv1.FinalizerSharedServices) {
		return nil
	}
	err := r.client.Patch(ctx, n, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
	return client.IgnoreNotFound(err)
}
