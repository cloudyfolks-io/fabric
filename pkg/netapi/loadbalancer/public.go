package loadbalancer

import (
	"context"
	"fmt"
	"slices"

	"k8s.io/apimachinery/pkg/api/meta"
	"sigs.k8s.io/controller-runtime/pkg/client"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
)

// public is the frontend of the ElasticIP that the balancer names.
func (r *reconciler) public(ctx context.Context, lb *netv1.LoadBalancer) (frontend, error) {
	name := lb.Spec.Frontend.ElasticIPRef.Name
	eip := &netv1.ElasticIP{}
	if err := r.client.Get(ctx, client.ObjectKey{Namespace: lb.Namespace, Name: name}, eip); err != nil {
		if client.IgnoreNotFound(err) != nil {
			return frontend{}, err
		}
		return frontend{}, &netapi.Refusal{Reason: netv1.ReasonRefNotFound, Message: "ElasticIP " + name + " does not exist"}
	}
	if eip.Spec.Target != nil {
		return frontend{}, &netapi.Refusal{Reason: netv1.ReasonConflict, Message: "ElasticIP " + name + " has a target"}
	}
	for _, listener := range lb.Spec.Listeners {
		if slices.ContainsFunc(eip.Spec.PortForwards, func(f netv1.PortForward) bool {
			protocol := f.Protocol
			if protocol == "" {
				protocol = netv1.ProtocolTCP
			}
			return f.Port == listener.Port && protocol == protocolOf(listener)
		}) {
			return frontend{}, &netapi.Refusal{Reason: netv1.ReasonConflict, Message: fmt.Sprintf("ElasticIP %s forwards %d/%s", name, listener.Port, protocolOf(listener))}
		}
	}
	if err := r.olderListener(ctx, lb); err != nil {
		return frontend{}, err
	}
	// The address of an ElasticIP never changes, so one that is in the status serves even
	// while the ElasticIP is not Ready.
	if len(eip.Status.Addresses) == 0 || eip.Status.ExternalNetwork == "" || meta.IsStatusConditionFalse(eip.Status.Conditions, netv1.ConditionAccepted) {
		return frontend{}, &pending{netv1.ReasonPending, "waiting for the address of ElasticIP " + name}
	}
	return frontend{Addresses: eip.Status.Addresses, ExternalNetwork: eip.Status.ExternalNetwork}, nil
}

// olderListener refuses a balancer that wants a port of the address that an older one has.
func (r *reconciler) olderListener(ctx context.Context, lb *netv1.LoadBalancer) error {
	var list netv1.LoadBalancerList
	if err := r.client.List(ctx, &list, client.InNamespace(lb.Namespace)); err != nil {
		return err
	}
	for i := range list.Items {
		other := &list.Items[i]
		ref := other.Spec.Frontend.ElasticIPRef
		if other.UID == lb.UID || ref == nil || *ref != *lb.Spec.Frontend.ElasticIPRef || !netapi.Older(other, lb) {
			continue
		}
		for _, listener := range lb.Spec.Listeners {
			if slices.ContainsFunc(other.Spec.Listeners, func(o netv1.Listener) bool {
				return o.Port == listener.Port && protocolOf(o) == protocolOf(listener)
			}) {
				return &netapi.Refusal{Reason: netv1.ReasonConflict, Message: fmt.Sprintf("LoadBalancer %s has %d/%s of the address", other.Name, listener.Port, protocolOf(listener))}
			}
		}
	}
	return nil
}
