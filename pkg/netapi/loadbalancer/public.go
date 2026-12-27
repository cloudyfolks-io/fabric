package loadbalancer

import (
	"context"
	"fmt"
	"slices"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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
	// A balancer that serves the address keeps it: a target that comes later is for the
	// ElasticIP to refuse, unless it is programmed already.
	if eip.Spec.Target != nil && (len(lb.Status.Listeners) == 0 || programmed(eip)) {
		return frontend{}, &netapi.Refusal{Reason: netv1.ReasonConflict, Message: "ElasticIP " + name + " has a target"}
	}
	free, conflict, err := r.freeListeners(ctx, lb, eip)
	if err != nil {
		return frontend{}, err
	}
	if len(free) == 0 {
		return frontend{}, conflict
	}
	// The address of an ElasticIP never changes, so one that is in the status serves even
	// while the ElasticIP is not Ready.
	// An ElasticIP that refuses a target because of this balancer is not Accepted either.
	refused := eip.Spec.Target == nil && meta.IsStatusConditionFalse(eip.Status.Conditions, netv1.ConditionAccepted)
	if len(eip.Status.Addresses) == 0 || eip.Status.ExternalNetwork == "" || refused {
		return frontend{}, &pending{netv1.ReasonPending, "waiting for the address of ElasticIP " + name}
	}
	return frontend{Addresses: eip.Status.Addresses, ExternalNetwork: eip.Status.ExternalNetwork, Listeners: free, Conflict: conflict}, nil
}

func programmed(eip *netv1.ElasticIP) bool {
	ready := meta.FindStatusCondition(eip.Status.Conditions, netv1.ConditionReady)
	return ready != nil && ready.Status == metav1.ConditionTrue && ready.ObservedGeneration == eip.Generation
}

// freeListeners returns the listeners whose port of the address no port forward and no
// older balancer has, and why the others are refused.
func (r *reconciler) freeListeners(ctx context.Context, lb *netv1.LoadBalancer, eip *netv1.ElasticIP) ([]netv1.Listener, error, error) {
	var list netv1.LoadBalancerList
	if err := r.client.List(ctx, &list, client.InNamespace(lb.Namespace)); err != nil {
		return nil, nil, err
	}
	var free []netv1.Listener
	var conflict error
	for _, listener := range lb.Spec.Listeners {
		if holder := holderOf(lb, listener, eip, list.Items); holder != "" {
			conflict = &netapi.Refusal{Reason: netv1.ReasonConflict, Message: fmt.Sprintf("%s %d/%s of the address", holder, listener.Port, protocolOf(listener))}
			continue
		}
		free = append(free, listener)
	}
	return free, conflict, nil
}

func holderOf(lb *netv1.LoadBalancer, listener netv1.Listener, eip *netv1.ElasticIP, balancers []netv1.LoadBalancer) string {
	if slices.ContainsFunc(eip.Spec.PortForwards, func(f netv1.PortForward) bool {
		protocol := f.Protocol
		if protocol == "" {
			protocol = netv1.ProtocolTCP
		}
		return f.Port == listener.Port && protocol == protocolOf(listener)
	}) {
		return "ElasticIP " + eip.Name + " forwards"
	}
	for i := range balancers {
		other := &balancers[i]
		ref := other.Spec.Frontend.ElasticIPRef
		if other.UID == lb.UID || ref == nil || *ref != *lb.Spec.Frontend.ElasticIPRef || !netapi.Older(other, lb) {
			continue
		}
		if slices.ContainsFunc(other.Spec.Listeners, func(o netv1.Listener) bool {
			return o.Port == listener.Port && protocolOf(o) == protocolOf(listener)
		}) {
			return "LoadBalancer " + other.Name + " has"
		}
	}
	return ""
}
