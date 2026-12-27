package translate

import (
	"bytes"
	"cmp"
	"crypto/x509"
	"encoding/pem"
	"maps"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	gwv1 "sigs.k8s.io/gateway-api/apis/v1"

	gatewayv1 "github.com/cloudyfolks-io/fabric/pkg/apis/gateway/v1"
	gatewayapi "github.com/cloudyfolks-io/fabric/pkg/gateway"
	"github.com/cloudyfolks-io/fabric/pkg/gateway/ir"
	"github.com/cloudyfolks-io/fabric/pkg/gateway/xds"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
)

// maxAncestors is the size of the list in a PolicyStatus.
const maxAncestors = 16

// policies adds what RoutePolicies and BackendTLSPolicies ask for to the built configuration.
func (t *translation) policies(cfg *ir.Config) {
	t.routePolicies(cfg)
	t.backendTLSPolicies(cfg)
}

// target is what a policy attaches to: an object, or one section of it.
type target struct {
	object  types.NamespacedName
	section string
}

type routePolicy struct {
	policy  ir.Policy
	refusal *netapi.Refusal
}

// routePolicies gives each rule the policy that names it, or else the one that names its
// route. Of two policies for the same target the older one counts. A rule whose policy
// cannot be applied answers 500, and so does every rule of a route when a policy names a
// rule that the route does not have: what the policy guards is then not known.
func (t *translation) routePolicies(cfg *ir.Config) {
	routes := map[types.NamespacedName]*gwv1.HTTPRoute{}
	for i := range t.in.HTTPRoutes {
		routes[nameOf(&t.in.HTTPRoutes[i])] = &t.in.HTTPRoutes[i]
	}
	winners := map[target]*routePolicy{}
	broken := map[types.NamespacedName]bool{}
	for _, object := range byAge(t.in.RoutePolicies) {
		compiled := compilePolicy(object.Spec)
		var ancestors []gwv1.PolicyAncestorStatus
		seen := map[target]bool{}
		for _, ref := range object.Spec.TargetRefs {
			key := target{
				object:  types.NamespacedName{Namespace: object.Namespace, Name: string(ref.Name)},
				section: string(deref(ref.SectionName, "")),
			}
			if seen[key] {
				continue
			}
			seen[key] = true
			var refusal *netapi.Refusal
			route := routes[key.object]
			switch {
			case string(ref.Group) != gwv1.GroupName || string(ref.Kind) != kindHTTPRoute:
				refusal = refuse(gwv1.PolicyReasonInvalid, "a target is an HTTPRoute")
			case route == nil:
				refusal = refuse(gwv1.PolicyReasonTargetNotFound, "no HTTPRoute "+key.object.String())
			case key.section != "" && !slices.ContainsFunc(route.Spec.Rules, func(r gwv1.HTTPRouteRule) bool {
				return string(deref(r.Name, "")) == key.section
			}):
				broken[key.object] = true
				refusal = refuse(gwv1.PolicyReasonTargetNotFound, "the HTTPRoute "+key.object.String()+" has no rule "+key.section)
			case winners[key] != nil:
				refusal = refuse(gwv1.PolicyReasonConflicted, "an older RoutePolicy has the same target")
			default:
				winners[key] = compiled
			}
			if compiled.refusal != nil {
				refusal = compiled.refusal
			}
			accepted := condition(gwv1.PolicyConditionAccepted, true, gwv1.PolicyReasonAccepted, "", object.Generation)
			if refusal != nil {
				accepted = condition(gwv1.PolicyConditionAccepted, false, refusal.Reason, refusal.Message, object.Generation)
			}
			group, kind := ref.Group, ref.Kind
			ancestors = append(ancestors, gwv1.PolicyAncestorStatus{
				AncestorRef:    gwv1.ParentReference{Group: &group, Kind: &kind, Name: ref.Name, SectionName: ref.SectionName},
				ControllerName: gatewayapi.ControllerName,
				Conditions:     []metav1.Condition{accepted},
			})
		}
		t.status.RoutePolicies[nameOf(object)] = gwv1.PolicyStatus{Ancestors: ancestors}
	}
	if len(winners) == 0 && len(broken) == 0 {
		return
	}
	for i := range cfg.Listeners {
		for j := range cfg.Listeners[i].Hosts {
			for k := range cfg.Listeners[i].Hosts[j].Routes {
				applyRoutePolicy(&cfg.Listeners[i].Hosts[j].Routes[k], routes, winners, broken)
			}
		}
	}
}

func applyRoutePolicy(r *ir.Route, routes map[types.NamespacedName]*gwv1.HTTPRoute, winners map[target]*routePolicy, broken map[types.NamespacedName]bool) {
	// The name of a route is "<namespace>/<name>/<rule>/<match>".
	parts := strings.Split(r.Name, "/")
	object := types.NamespacedName{Namespace: parts[0], Name: parts[1]}
	rule, _ := strconv.Atoi(parts[2])
	var p *routePolicy
	if rules := routes[object].Spec.Rules; rule < len(rules) && rules[rule].Name != nil {
		p = winners[target{object, string(*rules[rule].Name)}]
	}
	if p == nil {
		p = winners[target{object: object}]
	}
	switch {
	case broken[object] || p != nil && p.refusal != nil:
		*r = ir.Route{Name: r.Name, Match: r.Match, DirectStatus: 500}
	case p != nil && (p.policy.RequestsPerSecond > 0 || len(p.policy.AllowedSourceCIDRs) > 0 || len(p.policy.DeniedPathRegexes) > 0):
		policy := p.policy
		r.Policy = &policy
	}
}

func compilePolicy(spec gatewayv1.RoutePolicySpec) *routePolicy {
	out := &routePolicy{}
	invalid := func(message string) *routePolicy {
		out.refusal = refuse(gwv1.PolicyReasonInvalid, message)
		return out
	}
	if limit := spec.RateLimit; limit != nil {
		if limit.RequestsPerSecond < 1 || limit.Burst < 1 {
			return invalid("requestsPerSecond and burst of a rateLimit are at least 1")
		}
		out.policy.RequestsPerSecond, out.policy.Burst = uint32(limit.RequestsPerSecond), uint32(limit.Burst)
	}
	for _, cidr := range spec.AllowedSourceCIDRs {
		prefix, err := netip.ParsePrefix(cidr)
		if err != nil {
			return invalid(err.Error())
		}
		out.policy.AllowedSourceCIDRs = append(out.policy.AllowedSourceCIDRs, prefix.Masked())
	}
	for _, expression := range spec.DeniedPathRegexes {
		if _, ok := xds.PathExpression(expression); !ok {
			return invalid("the expression " + strconv.Quote(expression) + " is none or too large")
		}
	}
	out.policy.DeniedPathRegexes = spec.DeniedPathRegexes
	return out
}

type backendTLS struct {
	tls        ir.UpstreamTLS
	refusal    *netapi.Refusal // the policy cannot be applied
	unresolved *netapi.Refusal // of the first CA reference that is refused
}

// backendTLSPolicies sets how Envoy verifies the backends. A cluster whose policy cannot be
// applied loses its endpoints, so that nothing reaches the backend unverified.
func (t *translation) backendTLSPolicies(cfg *ir.Config) {
	if len(t.in.BackendTLSPolicies) == 0 {
		return
	}
	configMaps := map[types.NamespacedName]*corev1.ConfigMap{}
	for i := range t.in.ConfigMaps {
		configMaps[nameOf(&t.in.ConfigMaps[i])] = &t.in.ConfigMaps[i]
	}
	users := t.gatewaysOfServices()
	winners := map[target]*backendTLS{}
	for _, object := range byAge(t.in.BackendTLSPolicies) {
		compiled := compileBackendTLS(object, configMaps)
		var refusal *netapi.Refusal // why no target is the policy's
		won := false
		gateways := map[types.NamespacedName]bool{}
		for _, ref := range object.Spec.TargetRefs {
			key := target{
				object:  types.NamespacedName{Namespace: object.Namespace, Name: string(ref.Name)},
				section: string(deref(ref.SectionName, "")),
			}
			var r *netapi.Refusal
			i, found := t.services[key.object]
			switch {
			case ref.Group != "" || ref.Kind != "Service":
				r = refuse(gwv1.PolicyReasonInvalid, "a target is a Service")
			case !found:
				r = refuse(gwv1.PolicyReasonTargetNotFound, "no Service "+key.object.String())
			case key.section != "" && !slices.ContainsFunc(t.in.Services[i].Spec.Ports, func(p corev1.ServicePort) bool { return p.Name == key.section }):
				r = refuse(gwv1.PolicyReasonTargetNotFound, "the Service "+key.object.String()+" has no port "+key.section)
			case winners[key] != nil && winners[key] != compiled:
				r = refuse(gwv1.PolicyReasonConflicted, "an older BackendTLSPolicy has the same target")
			default:
				winners[key] = compiled
				won = true
			}
			refusal = cmp.Or(refusal, r)
			if ref.Group == "" && ref.Kind == "Service" {
				maps.Copy(gateways, users[key.object])
			}
		}
		if won {
			refusal = nil
		}
		if status, ok := backendTLSStatus(object.Generation, gateways, cmp.Or(refusal, compiled.refusal), compiled.unresolved); ok {
			t.status.BackendTLSPolicies[nameOf(object)] = status
		}
	}
	for i := range cfg.Clusters {
		t.verifyBackend(&cfg.Clusters[i], winners)
	}
}

func (t *translation) verifyBackend(c *ir.Cluster, winners map[target]*backendTLS) {
	// The name of a cluster is "<namespace>/<service>/<port>".
	parts := strings.Split(c.Name, "/")
	if len(parts) != 3 {
		return
	}
	object := types.NamespacedName{Namespace: parts[0], Name: parts[1]}
	var p *backendTLS
	if i, ok := t.services[object]; ok {
		for _, port := range t.in.Services[i].Spec.Ports {
			if port.Name != "" && strconv.Itoa(int(port.Port)) == parts[2] && (port.Protocol == "" || port.Protocol == corev1.ProtocolTCP) {
				p = winners[target{object, port.Name}]
			}
		}
	}
	if p == nil {
		p = winners[target{object: object}]
	}
	switch {
	case p == nil:
	case p.refusal != nil:
		c.Endpoints = nil
	default:
		tls := p.tls
		c.TLS = &tls
	}
}

func compileBackendTLS(object *gwv1.BackendTLSPolicy, configMaps map[types.NamespacedName]*corev1.ConfigMap) *backendTLS {
	validation := object.Spec.Validation
	out := &backendTLS{tls: ir.UpstreamTLS{ServerName: string(validation.Hostname)}}
	wellKnown := deref(validation.WellKnownCACertificates, "")
	switch {
	case len(validation.SubjectAltNames) > 0:
		out.refusal = refuse(gwv1.PolicyReasonInvalid, "subjectAltNames are not supported")
	case wellKnown != "" && (wellKnown != gwv1.WellKnownCACertificatesSystem || len(validation.CACertificateRefs) > 0):
		out.refusal = refuse(gwv1.PolicyReasonInvalid, "the CA certificates are either caCertificateRefs or System")
	case wellKnown != "":
		// An empty CA is that of the system.
	default:
		for _, ref := range validation.CACertificateRefs {
			ca, refusal := caCertificates(object.Namespace, ref, configMaps)
			if refusal != nil {
				out.unresolved = cmp.Or(out.unresolved, refusal)
				continue
			}
			out.tls.CA = append(out.tls.CA, ca...)
		}
		if len(out.tls.CA) == 0 {
			out.refusal = refuse(gwv1.BackendTLSPolicyReasonNoValidCACertificate, "no CA certificate is valid")
		}
	}
	return out
}

// caCertificates returns the certificates of the key ca.crt, each parsed: Envoy refuses the
// whole configuration for one that is none.
func caCertificates(namespace string, ref gwv1.LocalObjectReference, configMaps map[types.NamespacedName]*corev1.ConfigMap) ([]byte, *netapi.Refusal) {
	if ref.Group != "" && ref.Group != "core" || ref.Kind != "ConfigMap" {
		return nil, refuse(gwv1.BackendTLSPolicyReasonInvalidKind, "a CA certificate is in a ConfigMap")
	}
	name := types.NamespacedName{Namespace: namespace, Name: string(ref.Name)}
	object := configMaps[name]
	if object == nil {
		return nil, refuse(gwv1.BackendTLSPolicyReasonInvalidCACertificateRef, "no ConfigMap "+name.String())
	}
	var out bytes.Buffer
	for rest := []byte(object.Data["ca.crt"]); ; {
		var block *pem.Block
		if block, rest = pem.Decode(rest); block == nil {
			break
		}
		if _, err := x509.ParseCertificate(block.Bytes); err != nil || block.Type != "CERTIFICATE" {
			return nil, refuse(gwv1.BackendTLSPolicyReasonInvalidCACertificateRef, "ca.crt of the ConfigMap "+name.String()+" holds what is no certificate")
		}
		if err := pem.Encode(&out, &pem.Block{Type: block.Type, Bytes: block.Bytes}); err != nil {
			return nil, refuse(gwv1.BackendTLSPolicyReasonInvalidCACertificateRef, err.Error())
		}
	}
	if out.Len() == 0 {
		return nil, refuse(gwv1.BackendTLSPolicyReasonInvalidCACertificateRef, "the ConfigMap "+name.String()+" has no certificate in ca.crt")
	}
	return out.Bytes(), nil
}

// gatewaysOfServices says for each Service which Gateways of this controller have a route to
// it. They are the ancestors of its BackendTLSPolicy.
func (t *translation) gatewaysOfServices() map[types.NamespacedName]map[types.NamespacedName]bool {
	out := map[types.NamespacedName]map[types.NamespacedName]bool{}
	for i := range t.in.HTTPRoutes {
		route := &t.in.HTTPRoutes[i]
		var gateways []types.NamespacedName
		for _, p := range t.status.HTTPRoutes[nameOf(route)].Parents {
			name := types.NamespacedName{
				Namespace: string(deref(p.ParentRef.Namespace, gwv1.Namespace(route.Namespace))),
				Name:      string(p.ParentRef.Name),
			}
			if deref(p.ParentRef.Kind, kindGateway) == kindListenerSet {
				name = t.sets[name].gateway.name
			}
			gateways = append(gateways, name)
		}
		for _, rule := range route.Spec.Rules {
			for _, ref := range rule.BackendRefs {
				service := types.NamespacedName{Namespace: string(deref(ref.Namespace, gwv1.Namespace(route.Namespace))), Name: string(ref.Name)}
				for _, g := range gateways {
					if out[service] == nil {
						out[service] = map[types.NamespacedName]bool{}
					}
					out[service][g] = true
				}
			}
		}
	}
	return out
}

// backendTLSStatus is false when no Gateway of this controller has to do with the policy.
func backendTLSStatus(generation int64, gateways map[types.NamespacedName]bool, refusal, unresolved *netapi.Refusal) (gwv1.PolicyStatus, bool) {
	accepted := condition(gwv1.PolicyConditionAccepted, true, gwv1.PolicyReasonAccepted, "", generation)
	if refusal != nil {
		accepted = condition(gwv1.PolicyConditionAccepted, false, refusal.Reason, refusal.Message, generation)
	}
	resolved := condition(gwv1.BackendTLSPolicyConditionResolvedRefs, true, gwv1.BackendTLSPolicyReasonResolvedRefs, "", generation)
	if unresolved != nil {
		resolved = condition(gwv1.BackendTLSPolicyConditionResolvedRefs, false, unresolved.Reason, unresolved.Message, generation)
	}
	names := slices.SortedFunc(maps.Keys(gateways), func(a, b types.NamespacedName) int { return cmp.Compare(a.String(), b.String()) })
	var out gwv1.PolicyStatus
	for _, name := range names[:min(len(names), maxAncestors)] {
		group, kind, namespace := gwv1.Group(gwv1.GroupName), gwv1.Kind(kindGateway), gwv1.Namespace(name.Namespace)
		out.Ancestors = append(out.Ancestors, gwv1.PolicyAncestorStatus{
			AncestorRef:    gwv1.ParentReference{Group: &group, Kind: &kind, Namespace: &namespace, Name: gwv1.ObjectName(name.Name)},
			ControllerName: gatewayapi.ControllerName,
			Conditions:     []metav1.Condition{accepted, resolved},
		})
	}
	return out, len(out.Ancestors) > 0
}
