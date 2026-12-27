package translate

import (
	"maps"
	"slices"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	gwv1 "sigs.k8s.io/gateway-api/apis/v1"

	gatewayapi "github.com/cloudyfolks-io/fabric/pkg/gateway"
)

func (t *translation) classes() {
	for i := range t.in.GatewayClasses {
		class := &t.in.GatewayClasses[i]
		if class.Spec.ControllerName != gatewayapi.ControllerName {
			continue
		}
		c := condition(gwv1.GatewayClassConditionStatusAccepted, true, gwv1.GatewayClassReasonAccepted, "", class.Generation)
		if class.Spec.ParametersRef != nil {
			c = condition(gwv1.GatewayClassConditionStatusAccepted, false, gwv1.GatewayClassReasonInvalidParameters, "parametersRef is not supported", class.Generation)
		}
		t.status.GatewayClasses[class.Name] = gwv1.GatewayClassStatus{Conditions: []metav1.Condition{c}}
	}
}

func (t *translation) gateways() {
	for _, object := range byAge(t.in.Gateways) {
		class, ours := t.status.GatewayClasses[string(object.Spec.GatewayClassName)]
		if !ours {
			continue
		}
		g := &gateway{object: object, name: nameOf(object)}
		switch {
		case class.Conditions[0].Status != metav1.ConditionTrue:
			g.refusal = refuse(gwv1.GatewayReasonInvalidParameters, "the GatewayClass is not accepted")
		case object.Spec.Infrastructure != nil && object.Spec.Infrastructure.ParametersRef != nil:
			g.refusal = refuse(gwv1.GatewayReasonInvalidParameters, "parametersRef is not supported")
		case slices.ContainsFunc(object.Spec.Addresses, func(a gwv1.GatewaySpecAddress) bool {
			return a.Type != nil && *a.Type != gwv1.IPAddressType
		}):
			g.refusal = refuse(gwv1.GatewayReasonUnsupportedAddress, "only addresses of the type IPAddress are supported")
		}
		for _, l := range object.Spec.Listeners {
			g.listeners = append(g.listeners, newListener(g, nil, l))
		}
		t.served = append(t.served, g)
		t.byName[g.name] = g
	}
}

func (t *translation) listenerSets() {
	for _, object := range byAge(t.in.ListenerSets) {
		ref := object.Spec.ParentRef
		if deref(ref.Group, gwv1.GroupName) != gwv1.GroupName || deref(ref.Kind, kindGateway) != kindGateway {
			continue
		}
		name := nameOf(object)
		name.Name = string(ref.Name)
		name.Namespace = string(deref(ref.Namespace, gwv1.Namespace(object.Namespace)))
		g, ok := t.byName[name]
		if !ok {
			continue
		}
		set := &listenerSet{object: object, gateway: g}
		t.sets[nameOf(object)] = set
		switch {
		case !t.allowsSet(g.object, object.Namespace):
			set.refusal = refuse(gwv1.ListenerSetReasonNotAllowed, "the Gateway does not allow ListenerSets of this namespace")
		case g.refusal != nil:
			set.refusal = refuse(gwv1.ListenerSetReasonParentNotAccepted, "the Gateway is not accepted")
		default:
			for _, entry := range object.Spec.Listeners {
				set.listeners = append(set.listeners, newListener(g, set, gwv1.Listener(entry)))
			}
			g.listeners = append(g.listeners, set.listeners...)
		}
	}
}

func (t *translation) allowsSet(g *gwv1.Gateway, namespace string) bool {
	if g.Spec.AllowedListeners == nil || g.Spec.AllowedListeners.Namespaces == nil {
		return false
	}
	allowed := g.Spec.AllowedListeners.Namespaces
	return t.namespaceAllowed(deref(allowed.From, gwv1.NamespacesFromNone), allowed.Selector, g.Namespace, namespace)
}

func (t *translation) namespaceAllowed(from gwv1.FromNamespaces, selector *metav1.LabelSelector, own, namespace string) bool {
	switch from {
	case gwv1.NamespacesFromAll:
		return true
	case gwv1.NamespacesFromSame:
		return own == namespace
	case gwv1.NamespacesFromSelector:
		s, err := metav1.LabelSelectorAsSelector(selector)
		return err == nil && s.Matches(labels.Set(t.namespaceLabels(namespace)))
	default:
		return false
	}
}

// namespaceLabels also works without the Namespace object: its name label is always there.
func (t *translation) namespaceLabels(namespace string) map[string]string {
	out := map[string]string{corev1.LabelMetadataName: namespace}
	maps.Copy(out, t.namespaces[namespace])
	return out
}

func deref[T any](p *T, otherwise T) T {
	if p == nil {
		return otherwise
	}
	return *p
}
