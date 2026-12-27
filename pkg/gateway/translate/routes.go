package translate

import (
	"cmp"
	"slices"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	gwv1 "sigs.k8s.io/gateway-api/apis/v1"

	gatewayapi "github.com/cloudyfolks-io/fabric/pkg/gateway"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
)

type attachment struct {
	route *compiled
	// hosts are the hostnames of the route that meet those of the listener.
	hosts []hostPair
}

// hostPair is a hostname that the route serves on a listener, and the hostname of the route that
// gave it, which decides the precedence.
type hostPair struct{ served, written string }

func (t *translation) routes() {
	for _, object := range byAge(t.in.HTTPRoutes) {
		var parents []gwv1.RouteParentStatus
		var c *compiled
		accepted := false
		for _, ref := range object.Spec.ParentRefs {
			listeners, ours := t.parentListeners(object.Namespace, ref)
			if !ours {
				continue
			}
			if c == nil {
				c = t.compile(object)
			}
			refusal := t.attach(c, ref, listeners)
			accepted = accepted || refusal == nil
			parents = append(parents, gwv1.RouteParentStatus{
				ParentRef:      ref,
				ControllerName: gatewayapi.ControllerName,
				Conditions:     routeConditions(c, refusal),
			})
		}
		if c == nil {
			continue
		}
		t.status.HTTPRoutes[nameOf(object)] = gwv1.HTTPRouteStatus{RouteStatus: gwv1.RouteStatus{Parents: parents}}
		if accepted {
			for _, k := range c.backends {
				t.backends[k] = true
			}
		}
	}
}

// parentListeners returns the listeners that a parentRef means, and whether the parent is ours.
func (t *translation) parentListeners(namespace string, ref gwv1.ParentReference) ([]*listener, bool) {
	if deref(ref.Group, gwv1.GroupName) != gwv1.GroupName {
		return nil, false
	}
	name := types.NamespacedName{Namespace: string(deref(ref.Namespace, gwv1.Namespace(namespace))), Name: string(ref.Name)}
	switch deref(ref.Kind, kindGateway) {
	case kindGateway:
		g, ok := t.byName[name]
		if !ok {
			return nil, false
		}
		return slices.DeleteFunc(slices.Clone(g.listeners), func(l *listener) bool { return l.set != nil }), true
	case kindListenerSet:
		set, ok := t.sets[name]
		if !ok {
			return nil, false
		}
		return set.listeners, true
	}
	return nil, false
}

// attach adds the route to every listener of the parent that takes it.
func (t *translation) attach(c *compiled, ref gwv1.ParentReference, listeners []*listener) *netapi.Refusal {
	listeners = slices.DeleteFunc(slices.Clone(listeners), func(l *listener) bool {
		return ref.SectionName != nil && *ref.SectionName != l.Name || ref.Port != nil && *ref.Port != l.Port
	})
	if len(listeners) == 0 {
		return refuse(gwv1.RouteReasonNoMatchingParent, "the parent has no such listener")
	}
	listeners = slices.DeleteFunc(listeners, func(l *listener) bool { return !t.allowsRoute(l, c.object.Namespace) })
	if len(listeners) == 0 {
		return refuse(gwv1.RouteReasonNotAllowedByListeners, "no listener allows HTTPRoutes of this namespace")
	}
	met := false
	for _, l := range listeners {
		hosts := intersect(l.host, c.object.Spec.Hostnames)
		if len(hosts) == 0 {
			continue
		}
		met = true
		// A route of which every rule is refused is not accepted, and still answers 500.
		l.routes[nameOf(c.object)] = &attachment{route: c, hosts: hosts}
	}
	if !met {
		return refuse(gwv1.RouteReasonNoMatchingListenerHostname, "no hostname of the route is one of a listener")
	}
	if c.allRefused {
		return c.unsupported
	}
	return nil
}

func (t *translation) allowsRoute(l *listener, namespace string) bool {
	if len(l.supported) == 0 {
		return false
	}
	from, selector := gwv1.NamespacesFromSame, (*metav1.LabelSelector)(nil)
	if l.AllowedRoutes != nil && l.AllowedRoutes.Namespaces != nil {
		from, selector = deref(l.AllowedRoutes.Namespaces.From, from), l.AllowedRoutes.Namespaces.Selector
	}
	return t.namespaceAllowed(from, selector, l.namespace(), namespace)
}

// covers says whether every name that host stands for is one that pattern stands for.
func covers(pattern, host string) bool {
	if pattern == "" || pattern == host {
		return true
	}
	suffix, wildcard := strings.CutPrefix(pattern, "*")
	return wildcard && strings.HasSuffix(host, suffix)
}

func intersect(listenerHost string, hostnames []gwv1.Hostname) []hostPair {
	if len(hostnames) == 0 {
		return []hostPair{{served: listenerHost}}
	}
	var out []hostPair
	for _, h := range hostnames {
		switch written := string(h); {
		case covers(listenerHost, written):
			out = append(out, hostPair{served: written, written: written})
		case covers(written, listenerHost):
			out = append(out, hostPair{served: listenerHost, written: written})
		}
	}
	return out
}

func routeConditions(c *compiled, refusal *netapi.Refusal) []metav1.Condition {
	generation := c.object.Generation
	accepted := condition(gwv1.RouteConditionAccepted, true, gwv1.RouteReasonAccepted, "", generation)
	if refusal != nil {
		accepted = condition(gwv1.RouteConditionAccepted, false, refusal.Reason, refusal.Message, generation)
	}
	resolved := condition(gwv1.RouteConditionResolvedRefs, true, gwv1.RouteReasonResolvedRefs, "", generation)
	if r := c.unresolved; r != nil {
		resolved = condition(gwv1.RouteConditionResolvedRefs, false, r.Reason, r.Message, generation)
	}
	out := []metav1.Condition{accepted, resolved}
	if r := c.unsupported; r != nil && !c.allRefused {
		out = append(out, condition(gwv1.RouteConditionPartiallyInvalid, true, r.Reason, cmp.Or(r.Message, "a rule is not supported"), generation))
	}
	return out
}
