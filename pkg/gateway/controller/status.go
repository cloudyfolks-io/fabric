package controller

import (
	"context"
	"reflect"
	"slices"

	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gwv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/cloudyfolks-io/fabric/pkg/gateway"
	"github.com/cloudyfolks-io/fabric/pkg/gateway/translate"
)

// writeStatuses writes what translate reports. It keeps what others write: the entries of
// other controllers, and addresses and condition types that translate does not give.
func writeStatuses(ctx context.Context, c client.Client, in translate.Input, st translate.Statuses) error {
	for i := range in.GatewayClasses {
		obj := &in.GatewayClasses[i]
		desired, ok := st.GatewayClasses[obj.Name]
		if !ok {
			continue
		}
		next := obj.DeepCopy()
		next.Status = desired
		next.Status.Conditions = conditions(obj.Status.Conditions, desired.Conditions)
		if err := update(ctx, c, obj, next, obj.Status, next.Status); err != nil {
			return err
		}
	}
	for i := range in.Gateways {
		obj := &in.Gateways[i]
		desired, ok := st.Gateways[client.ObjectKeyFromObject(obj)]
		if !ok {
			continue
		}
		next := obj.DeepCopy()
		next.Status = *desired.DeepCopy()
		next.Status.Conditions = conditions(obj.Status.Conditions, desired.Conditions)
		if desired.Addresses == nil {
			next.Status.Addresses = obj.Status.Addresses
		}
		for j := range next.Status.Listeners {
			l := &next.Status.Listeners[j]
			var current []metav1.Condition
			if k := slices.IndexFunc(obj.Status.Listeners, func(o gwv1.ListenerStatus) bool { return o.Name == l.Name }); k >= 0 {
				current = obj.Status.Listeners[k].Conditions
			}
			l.Conditions = conditions(current, l.Conditions)
		}
		if err := update(ctx, c, obj, next, obj.Status, next.Status); err != nil {
			return err
		}
	}
	for i := range in.ListenerSets {
		obj := &in.ListenerSets[i]
		desired, ok := st.ListenerSets[client.ObjectKeyFromObject(obj)]
		if !ok {
			continue
		}
		next := obj.DeepCopy()
		next.Status = *desired.DeepCopy()
		next.Status.Conditions = conditions(obj.Status.Conditions, desired.Conditions)
		for j := range next.Status.Listeners {
			l := &next.Status.Listeners[j]
			var current []metav1.Condition
			if k := slices.IndexFunc(obj.Status.Listeners, func(o gwv1.ListenerEntryStatus) bool { return o.Name == l.Name }); k >= 0 {
				current = obj.Status.Listeners[k].Conditions
			}
			l.Conditions = conditions(current, l.Conditions)
		}
		if err := update(ctx, c, obj, next, obj.Status, next.Status); err != nil {
			return err
		}
	}
	for i := range in.HTTPRoutes {
		obj := &in.HTTPRoutes[i]
		next := obj.DeepCopy()
		next.Status.Parents = parents(obj.Status.Parents, st.HTTPRoutes[client.ObjectKeyFromObject(obj)].Parents)
		if err := update(ctx, c, obj, next, obj.Status, next.Status); err != nil {
			return err
		}
	}
	for i := range in.BackendTLSPolicies {
		obj := &in.BackendTLSPolicies[i]
		next := obj.DeepCopy()
		next.Status.Ancestors = ancestors(obj.Status.Ancestors, st.BackendTLSPolicies[types.NamespacedName{Namespace: obj.Namespace, Name: obj.Name}].Ancestors)
		if err := update(ctx, c, obj, next, obj.Status, next.Status); err != nil {
			return err
		}
	}
	for i := range in.RoutePolicies {
		obj := &in.RoutePolicies[i]
		next := obj.DeepCopy()
		next.Status.Ancestors = ancestors(obj.Status.Ancestors, st.RoutePolicies[types.NamespacedName{Namespace: obj.Namespace, Name: obj.Name}].Ancestors)
		if err := update(ctx, c, obj, next, obj.Status, next.Status); err != nil {
			return err
		}
	}
	return nil
}

func update(ctx context.Context, c client.Client, current, next client.Object, was, is any) error {
	if equality.Semantic.DeepEqual(was, is) {
		return nil
	}
	// The object went away meanwhile: nothing to report.
	return client.IgnoreNotFound(c.Status().Update(ctx, next))
}

// conditions sets desired over current, so that a condition keeps the time of its last
// transition and the types that only others write stay.
func conditions(current, desired []metav1.Condition) []metav1.Condition {
	out := slices.Clone(current)
	for _, c := range desired {
		meta.SetStatusCondition(&out, c)
	}
	return out
}

func parents(current, desired []gwv1.RouteParentStatus) []gwv1.RouteParentStatus {
	out := []gwv1.RouteParentStatus{}
	for _, p := range current {
		if p.ControllerName != gateway.ControllerName {
			out = append(out, p)
		}
	}
	for _, p := range desired {
		var was []metav1.Condition
		if i := slices.IndexFunc(current, func(o gwv1.RouteParentStatus) bool {
			return o.ControllerName == gateway.ControllerName && reflect.DeepEqual(o.ParentRef, p.ParentRef)
		}); i >= 0 {
			was = current[i].Conditions
		}
		p.Conditions = conditions(was, p.Conditions)
		out = append(out, p)
	}
	return out
}

func ancestors(current, desired []gwv1.PolicyAncestorStatus) []gwv1.PolicyAncestorStatus {
	out := []gwv1.PolicyAncestorStatus{}
	for _, a := range current {
		if a.ControllerName != gateway.ControllerName {
			out = append(out, a)
		}
	}
	for _, a := range desired {
		var was []metav1.Condition
		if i := slices.IndexFunc(current, func(o gwv1.PolicyAncestorStatus) bool {
			return o.ControllerName == gateway.ControllerName && reflect.DeepEqual(o.AncestorRef, a.AncestorRef)
		}); i >= 0 {
			was = current[i].Conditions
		}
		a.Conditions = conditions(was, a.Conditions)
		out = append(out, a)
	}
	return out
}
