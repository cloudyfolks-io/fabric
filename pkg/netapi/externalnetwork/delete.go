package externalnetwork

import (
	"context"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
)

var ownerLabels = []string{netv1.LabelOwnerKind, netv1.LabelOwnerNamespace, netv1.LabelOwnerName, netv1.LabelOwnerUID}

// delete removes the records once no address of the network is claimed: first the Subnet,
// and when the engine has let it go, the Vlan.
func (r *reconciler) delete(ctx context.Context, en *netv1.ExternalNetwork) (reconcile.Result, error) {
	if !controllerutil.ContainsFinalizer(en, netv1.Finalizer) {
		return reconcile.Result{}, nil
	}
	before := en.DeepCopy()
	hold := func(reason, message string) (reconcile.Result, error) {
		netapi.NotReady(&en.Status.Status, en.Generation, reason, message)
		return reconcile.Result{RequeueAfter: waiting}, netapi.Publish(ctx, r.client, en, before)
	}
	name := recordName(en)
	if r.deps.Config().DryRun {
		return hold(netv1.ReasonPending, "dry run: would delete the records of "+name)
	}
	subnet, err := r.subnet(ctx, name)
	if err != nil {
		return reconcile.Result{}, err
	}
	users, err := r.users(ctx, en, subnet)
	if err != nil {
		return reconcile.Result{}, err
	}
	if len(users) != 0 {
		return hold(netv1.ReasonInUse, "waits for "+strings.Join(users, ", "))
	}
	if subnet != nil && ownedBy(subnet, en.Name) {
		if subnet.DeletionTimestamp.IsZero() {
			if err := r.deleteRecord(ctx, subnet); err != nil {
				return reconcile.Result{}, err
			}
		}
		if subnet, err = r.subnet(ctx, name); err != nil {
			return reconcile.Result{}, err
		}
		if subnet != nil {
			return hold(netv1.ReasonPending, "waits until the Subnet "+name+" is gone")
		}
	}
	if err := r.releaseVlans(ctx, en); err != nil {
		return reconcile.Result{}, err
	}
	controllerutil.RemoveFinalizer(en, netv1.Finalizer)
	return reconcile.Result{}, client.IgnoreNotFound(r.client.Update(ctx, en))
}

func (r *reconciler) deleteRecord(ctx context.Context, record client.Object) error {
	// The record is ours by name, so it goes also when a restore gave the owner a new UID.
	owner := netapi.Owner{UID: types.UID(record.GetLabels()[netv1.LabelOwnerUID])}
	err := netapi.DeleteRecord(ctx, r.client, owner, record)
	if k8serrors.IsConflict(err) {
		return nil
	}
	return err
}

// users are what claims an address of the network or needs the network itself.
func (r *reconciler) users(ctx context.Context, en *netv1.ExternalNetwork, subnet *fabricv1.Subnet) ([]string, error) {
	// Only the addresses of a record that goes with the object are lost.
	if subnet != nil && !ownedBy(subnet, en.Name) {
		subnet = nil
	}
	users, err := r.claims(ctx, en, subnet)
	if err != nil {
		return nil, err
	}
	externals := &netv1.ExternalNetworkList{}
	if err := r.reader.List(ctx, externals); err != nil {
		return nil, err
	}
	for _, o := range externals.Items {
		if ref := o.Spec.BGPTransitRef; ref != nil && ref.Name == en.Name && o.Name != en.Name {
			users = append(users, "ExternalNetwork "+o.Name)
		}
	}
	return users, nil
}

// claims are what holds an address of the network. Without a record there is no address
// that a port or a Service can lose.
func (r *reconciler) claims(ctx context.Context, en *netv1.ExternalNetwork, subnet *fabricv1.Subnet) ([]string, error) {
	var (
		eips     netv1.ElasticIPList
		networks netv1.NetworkList
		gateways netv1.EgressGatewayList
		services corev1.ServiceList
	)
	for _, list := range []client.ObjectList{&eips, &networks, &gateways, &services} {
		if err := r.reader.List(ctx, list); err != nil {
			return nil, err
		}
	}
	var claims []string
	for _, e := range eips.Items {
		if e.Status.ExternalNetwork == en.Name && len(e.Status.Addresses) != 0 {
			claims = append(claims, "ElasticIP "+e.Namespace+"/"+e.Name)
		}
	}
	for _, n := range networks.Items {
		if slices.ContainsFunc(n.Status.ExternalAddresses, func(a netv1.ExternalAddress) bool { return a.ExternalNetwork == en.Name }) ||
			slices.ContainsFunc(n.Status.SharedServices, func(a netv1.SharedServicesAttachment) bool { return a.ExternalNetwork == en.Name }) {
			claims = append(claims, "Network "+n.Namespace+"/"+n.Name)
		}
	}
	for _, g := range gateways.Items {
		if g.Spec.ExternalNetworkRef.Name == en.Name || g.Spec.ViaRef.Name == en.Name {
			claims = append(claims, "EgressGateway "+g.Name)
		}
	}
	if subnet == nil {
		return claims, nil
	}
	// A Service holds its address in IPAM only, which no count of the Subnet has.
	cidrs := append(strings.Split(subnet.Spec.CIDRBlock, ","), en.Spec.CIDRs...)
	for _, svc := range services.Items {
		if svc.Spec.Type == corev1.ServiceTypeLoadBalancer &&
			slices.ContainsFunc(svc.Status.LoadBalancer.Ingress, func(i corev1.LoadBalancerIngress) bool { return contains(cidrs, i.IP) }) {
			claims = append(claims, "Service "+svc.Namespace+"/"+svc.Name)
		}
	}
	// Ports take addresses without a public object of this API.
	if used := count(subnet.Status.V4UsingIPs, subnet.Status.V6UsingIPs); used != 0 {
		claims = append(claims, fmt.Sprintf("%d addresses of the Subnet %s", used, subnet.Name))
	}
	return claims, nil
}

func contains(cidrs []string, ip string) bool {
	addr, err := netip.ParseAddr(ip)
	return err == nil && slices.ContainsFunc(cidrs, func(c string) bool {
		prefix, err := netip.ParsePrefix(c)
		return err == nil && prefix.Contains(addr)
	})
}

// releaseVlans deletes the Vlans of the ExternalNetwork. One that another Subnet uses
// stays, and passes to the ExternalNetwork of that Subnet when it has one.
func (r *reconciler) releaseVlans(ctx context.Context, en *netv1.ExternalNetwork) error {
	vlans := &fabricv1.VlanList{}
	if err := r.reader.List(ctx, vlans, client.MatchingLabels{netv1.LabelOwnerKind: kind, netv1.LabelOwnerName: en.Name}); err != nil {
		return err
	}
	subnets := &fabricv1.SubnetList{}
	if err := r.reader.List(ctx, subnets); err != nil {
		return err
	}
	for i := range vlans.Items {
		vlan := &vlans.Items[i]
		var users []*fabricv1.Subnet
		for j := range subnets.Items {
			if subnets.Items[j].Spec.Vlan == vlan.Name {
				users = append(users, &subnets.Items[j])
			}
		}
		if len(users) == 0 {
			if err := r.deleteRecord(ctx, vlan); err != nil {
				return err
			}
			continue
		}
		before := vlan.DeepCopy()
		labels := maps.Clone(vlan.Labels)
		for _, key := range ownerLabels {
			delete(labels, key)
		}
		if i := slices.IndexFunc(users, func(s *fabricv1.Subnet) bool { return s.Labels[netv1.LabelOwnerKind] == kind }); i >= 0 {
			for _, key := range ownerLabels {
				labels[key] = users[i].Labels[key]
			}
		}
		vlan.Labels = labels
		if err := r.client.Patch(ctx, vlan, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
			return err
		}
	}
	return nil
}
