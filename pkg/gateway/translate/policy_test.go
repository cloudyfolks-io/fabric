package translate

import (
	"encoding/json"
	"errors"
	"io"
	"net/netip"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/yaml"
	gwv1 "sigs.k8s.io/gateway-api/apis/v1"

	gatewayv1 "github.com/cloudyfolks-io/fabric/pkg/apis/gateway/v1"
	"github.com/cloudyfolks-io/fabric/pkg/gateway/ir"
)

// loadPolicies is load with the kinds that only the policies read.
func loadPolicies(t *testing.T, docs ...string) Input {
	t.Helper()
	var (
		rest       []string
		policies   []gatewayv1.RoutePolicy
		tls        []gwv1.BackendTLSPolicy
		configMaps []corev1.ConfigMap
	)
	dec := yaml.NewYAMLOrJSONDecoder(strings.NewReader(strings.Join(docs, "\n---\n")), 4096)
	for {
		var raw json.RawMessage
		err := dec.Decode(&raw)
		if errors.Is(err, io.EOF) {
			break
		}
		require.NoError(t, err)
		if len(raw) == 0 || string(raw) == "null" {
			continue
		}
		var typ metav1.TypeMeta
		require.NoError(t, json.Unmarshal(raw, &typ))
		switch typ.Kind {
		case "RoutePolicy":
			policies = appendObject(t, policies, raw)
		case "BackendTLSPolicy":
			tls = appendObject(t, tls, raw)
		case "ConfigMap":
			configMaps = appendObject(t, configMaps, raw)
		default:
			rest = append(rest, string(raw))
		}
	}
	in := load(t, rest...)
	in.RoutePolicies, in.BackendTLSPolicies, in.ConfigMaps = policies, tls, configMaps
	return in
}

// routesByRule maps "<route>/<rule>" to what is served for it.
func routesByRule(cfg ir.Config) map[string]ir.Route {
	out := map[string]ir.Route{}
	for _, l := range cfg.Listeners {
		for _, h := range l.Hosts {
			for _, r := range h.Routes {
				parts := strings.Split(r.Name, "/")
				out[parts[1]+"/"+parts[2]] = r
			}
		}
	}
	return out
}

func accepted(t *testing.T, s Statuses, policy string) []string {
	t.Helper()
	var out []string
	for _, a := range s.RoutePolicies[types.NamespacedName{Namespace: "infra", Name: policy}].Ancestors {
		require.EqualValues(t, "gateway.network.cloudyfolks.io/controller", a.ControllerName)
		out = append(out, conditionOf(t, a.Conditions, "Accepted"))
	}
	return out
}

func routePolicyYAML(name, created, targets, spec string) string {
	return "{apiVersion: gateway.network.cloudyfolks.io/v1, kind: RoutePolicy, metadata: {namespace: infra, name: " + name +
		", generation: 4, creationTimestamp: \"" + created + "\"}, spec: {targetRefs: [" + targets + "]" + spec + "}}"
}

const toApp = "{group: gateway.networking.k8s.io, kind: HTTPRoute, name: app}"

func toRule(rule string) string {
	return "{group: gateway.networking.k8s.io, kind: HTTPRoute, name: app, sectionName: " + rule + "}"
}

const twoRules = `
  rules:
  - name: admin
    matches: [{path: {value: /admin}}]
    backendRefs: [{name: app, port: 80}]
  - backendRefs: [{name: app, port: 80}]
`

func appRoute() []string {
	return []string{httpGateway, route("app", twoRules), service("infra", "app", 80)}
}

func TestRoutePolicy(t *testing.T) {
	cfg, status := translateOK(t, loadPolicies(t, append(appRoute(), routePolicyYAML("guard", "2026-01-01T00:00:00Z", toApp, `,
  rateLimit: {requestsPerSecond: 10, burst: 20},
  allowedSourceCIDRs: ["10.1.2.3/8", "2001:db8::1/64"],
  deniedPathRegexes: ["^/admin"]`))...))

	want := &ir.Policy{
		RequestsPerSecond: 10, Burst: 20,
		AllowedSourceCIDRs: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("2001:db8::/64")},
		DeniedPathRegexes:  []string{"^/admin"},
	}
	for name, r := range routesByRule(cfg) {
		require.Equal(t, want, r.Policy, name)
		require.Zero(t, r.DirectStatus, name)
	}
	require.Len(t, routesByRule(cfg), 2)
	require.Equal(t, []string{"True Accepted"}, accepted(t, status, "guard"))
	ancestor := status.RoutePolicies[types.NamespacedName{Namespace: "infra", Name: "guard"}].Ancestors[0].AncestorRef
	require.EqualValues(t, "HTTPRoute", *ancestor.Kind)
	require.EqualValues(t, "app", ancestor.Name)
}

func TestRoutePolicyOfARule(t *testing.T) {
	cfg, status := translateOK(t, loadPolicies(t, append(appRoute(),
		routePolicyYAML("all", "2026-01-01T00:00:00Z", toApp, `, rateLimit: {requestsPerSecond: 1, burst: 1}`),
		routePolicyYAML("admin", "2026-02-01T00:00:00Z", toRule("admin"), `, allowedSourceCIDRs: ["10.0.0.0/8"]`),
	)...))

	routes := routesByRule(cfg)
	require.EqualValues(t, 0, routes["app/0"].Policy.RequestsPerSecond)
	require.Len(t, routes["app/0"].Policy.AllowedSourceCIDRs, 1)
	require.EqualValues(t, 1, routes["app/1"].Policy.RequestsPerSecond)
	require.Empty(t, routes["app/1"].Policy.AllowedSourceCIDRs)
	require.Equal(t, []string{"True Accepted"}, accepted(t, status, "all"))
	require.Equal(t, []string{"True Accepted"}, accepted(t, status, "admin"))
}

func TestOlderRoutePolicyWins(t *testing.T) {
	cfg, status := translateOK(t, loadPolicies(t, append(appRoute(),
		routePolicyYAML("a-new", "2026-02-01T00:00:00Z", toApp, `, rateLimit: {requestsPerSecond: 2, burst: 2}`),
		routePolicyYAML("z-old", "2026-01-01T00:00:00Z", toApp, `, rateLimit: {requestsPerSecond: 1, burst: 1}`),
		// An invalid policy that lost takes nothing from the rules of the winner.
		routePolicyYAML("late", "2026-03-01T00:00:00Z", toApp, `, deniedPathRegexes: ["("]`),
	)...))

	for name, r := range routesByRule(cfg) {
		require.EqualValues(t, 1, r.Policy.RequestsPerSecond, name)
		require.Zero(t, r.DirectStatus, name)
	}
	require.Equal(t, []string{"True Accepted"}, accepted(t, status, "z-old"))
	require.Equal(t, []string{"False Conflicted"}, accepted(t, status, "a-new"))
	require.Equal(t, []string{"False Invalid"}, accepted(t, status, "late"))
}

func TestRoutePolicyFailsClosed(t *testing.T) {
	for name, tc := range map[string]struct {
		target, spec, condition string
		refused                 []string
	}{
		"bad expression":  {toApp, `, deniedPathRegexes: ["("]`, "False Invalid", []string{"app/0", "app/1"}},
		"huge expression": {toApp, `, deniedPathRegexes: ["(a{100}){10}b{100}"]`, "False Invalid", []string{"app/0", "app/1"}},
		// Go takes these, and Envoy would refuse all routes of the listener with one of them.
		"character above 0xFF": {toApp, `, deniedPathRegexes: ['\x{212a}ey']`, "False Invalid", []string{"app/0", "app/1"}},
		"unknown class name":   {toApp, `, deniedPathRegexes: ['\p{Letter}']`, "False Invalid", []string{"app/0", "app/1"}},
		"bad CIDR":             {toApp, `, allowedSourceCIDRs: ["10.0.0.1"]`, "False Invalid", []string{"app/0", "app/1"}},
		"bad limit":            {toApp, `, rateLimit: {requestsPerSecond: 1, burst: 0}`, "False Invalid", []string{"app/0", "app/1"}},
		"of one rule":          {toRule("admin"), `, deniedPathRegexes: ["("]`, "False Invalid", []string{"app/0"}},
		// Which rule the policy guards is not known, for example after a rename.
		"unknown rule": {toRule("gone"), `, allowedSourceCIDRs: ["10.0.0.0/8"]`, "False TargetNotFound", []string{"app/0", "app/1"}},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, status := translateOK(t, loadPolicies(t, append(appRoute(), routePolicyYAML("p", "2026-01-01T00:00:00Z", tc.target, tc.spec))...))
			require.Equal(t, []string{tc.condition}, accepted(t, status, "p"))
			var refused []string
			for rule, r := range routesByRule(cfg) {
				if r.DirectStatus == 500 {
					refused = append(refused, rule)
					require.Empty(t, r.Backends)
					require.Nil(t, r.Policy)
				} else {
					require.NotEmpty(t, r.Backends)
				}
			}
			require.ElementsMatch(t, tc.refused, refused)
		})
	}
}

func TestRoutePolicyWithoutARoute(t *testing.T) {
	cfg, status := translateOK(t, loadPolicies(t, append(appRoute(), routePolicyYAML("p", "2026-01-01T00:00:00Z",
		"{group: gateway.networking.k8s.io, kind: HTTPRoute, name: other}", `, rateLimit: {requestsPerSecond: 1, burst: 1}`))...))
	require.Equal(t, []string{"False TargetNotFound"}, accepted(t, status, "p"))
	for _, r := range routesByRule(cfg) {
		require.Nil(t, r.Policy)
		require.Zero(t, r.DirectStatus)
	}
}

func TestEmptyRoutePolicy(t *testing.T) {
	cfg, status := translateOK(t, loadPolicies(t, append(appRoute(), routePolicyYAML("p", "2026-01-01T00:00:00Z", toApp, ""))...))
	require.Equal(t, []string{"True Accepted"}, accepted(t, status, "p"))
	for _, r := range routesByRule(cfg) {
		require.Nil(t, r.Policy)
	}
}

const tlsService = `{apiVersion: v1, kind: Service, metadata: {namespace: infra, name: app}, spec: {ports: [{name: https, port: 443}, {name: other, port: 8443}]}}`

const tlsRules = `
  rules:
  - backendRefs: [{name: app, port: 443}]
  - matches: [{path: {value: /other}}]
    backendRefs: [{name: app, port: 8443}]
`

func backendTLSInput(t *testing.T, docs ...string) Input {
	t.Helper()
	return loadPolicies(t, append([]string{httpGateway, route("app", tlsRules), tlsService}, docs...)...)
}

func caConfigMap(t *testing.T, name, data string) string {
	t.Helper()
	raw, err := json.Marshal(corev1.ConfigMap{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"},
		ObjectMeta: metav1.ObjectMeta{Namespace: "infra", Name: name},
		Data:       map[string]string{"ca.crt": data},
	})
	require.NoError(t, err)
	return string(raw)
}

func tlsPolicy(name, created, target, validation string) string {
	return "{apiVersion: gateway.networking.k8s.io/v1, kind: BackendTLSPolicy, metadata: {namespace: infra, name: " + name +
		", generation: 5, creationTimestamp: \"" + created + "\"}, spec: {targetRefs: [" + target + "], validation: {" + validation + "}}}"
}

const (
	toService = `{group: "", kind: Service, name: app}`
	toPort    = `{group: "", kind: Service, name: app, sectionName: other}`
	byCA      = `hostname: app.internal, caCertificateRefs: [{group: "", kind: ConfigMap, name: ca}]`
)

func clusters(cfg ir.Config) map[string]ir.Cluster {
	out := map[string]ir.Cluster{}
	for _, c := range cfg.Clusters {
		out[c.Name] = c
	}
	return out
}

func tlsConditions(t *testing.T, s Statuses, policy string) []string {
	t.Helper()
	var out []string
	for _, a := range s.BackendTLSPolicies[types.NamespacedName{Namespace: "infra", Name: policy}].Ancestors {
		require.EqualValues(t, "Gateway", *a.AncestorRef.Kind)
		require.EqualValues(t, "gw", a.AncestorRef.Name)
		require.EqualValues(t, "gateway.network.cloudyfolks.io/controller", a.ControllerName)
		out = append(out, conditionOf(t, a.Conditions, "Accepted"), conditionOf(t, a.Conditions, "ResolvedRefs"))
	}
	return out
}

func TestBackendTLSPolicy(t *testing.T) {
	ca, _ := certificate(t)
	cfg, status := translateOK(t, backendTLSInput(t, caConfigMap(t, "ca", "# the CA\n"+string(ca)),
		tlsPolicy("app", "2026-01-01T00:00:00Z", toService, byCA),
		tlsPolicy("port", "2026-02-01T00:00:00Z", toPort, `hostname: other.internal, wellKnownCACertificates: System`),
	))

	got := clusters(cfg)
	require.Equal(t, &ir.UpstreamTLS{ServerName: "app.internal", CA: ca}, got["infra/app/443"].TLS)
	require.NotEmpty(t, got["infra/app/443"].Endpoints)
	require.Equal(t, &ir.UpstreamTLS{ServerName: "other.internal"}, got["infra/app/8443"].TLS)
	require.Equal(t, []string{"True Accepted", "True ResolvedRefs"}, tlsConditions(t, status, "app"))
	require.Equal(t, []string{"True Accepted", "True ResolvedRefs"}, tlsConditions(t, status, "port"))
}

func TestOlderBackendTLSPolicyWins(t *testing.T) {
	ca, _ := certificate(t)
	cfg, status := translateOK(t, backendTLSInput(t, caConfigMap(t, "ca", string(ca)),
		tlsPolicy("a-new", "2026-02-01T00:00:00Z", toService, `hostname: new.internal, wellKnownCACertificates: System`),
		tlsPolicy("z-old", "2026-01-01T00:00:00Z", toService, byCA),
	))

	require.Equal(t, "app.internal", clusters(cfg)["infra/app/443"].TLS.ServerName)
	require.Equal(t, []string{"False Conflicted", "True ResolvedRefs"}, tlsConditions(t, status, "a-new"))
	require.Equal(t, []string{"True Accepted", "True ResolvedRefs"}, tlsConditions(t, status, "z-old"))
}

// A backend with a policy that cannot be applied is never reached without verification.
func TestBackendTLSPolicyFailsClosed(t *testing.T) {
	ca, key := certificate(t)
	for name, tc := range map[string]struct {
		validation, data string
		conditions       []string
	}{
		"no ConfigMap": {
			`hostname: a.internal, caCertificateRefs: [{group: "", kind: ConfigMap, name: gone}]`, string(ca),
			[]string{"False NoValidCACertificate", "False InvalidCACertificateRef"},
		},
		"no certificate": {
			byCA, "none",
			[]string{"False NoValidCACertificate", "False InvalidCACertificateRef"},
		},
		"a key": {
			byCA, string(key),
			[]string{"False NoValidCACertificate", "False InvalidCACertificateRef"},
		},
		"another kind": {
			`hostname: a.internal, caCertificateRefs: [{group: "", kind: Secret, name: ca}]`, string(ca),
			[]string{"False NoValidCACertificate", "False InvalidKind"},
		},
		"subject names": {
			byCA + `, subjectAltNames: [{type: Hostname, hostname: b.internal}]`, string(ca),
			[]string{"False Invalid", "True ResolvedRefs"},
		},
		"unknown set": {
			`hostname: a.internal, wellKnownCACertificates: example.com/set`, string(ca),
			[]string{"False Invalid", "True ResolvedRefs"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, status := translateOK(t, backendTLSInput(t, caConfigMap(t, "ca", tc.data),
				tlsPolicy("p", "2026-01-01T00:00:00Z", toService, tc.validation)))
			require.Equal(t, tc.conditions, tlsConditions(t, status, "p"))
			for name, c := range clusters(cfg) {
				require.Empty(t, c.Endpoints, name)
			}
			require.Len(t, cfg.Clusters, 2)
		})
	}
}

func TestBackendTLSPolicyWithOneBadReference(t *testing.T) {
	ca, _ := certificate(t)
	cfg, status := translateOK(t, backendTLSInput(t, caConfigMap(t, "ca", string(ca)),
		tlsPolicy("p", "2026-01-01T00:00:00Z", toService,
			`hostname: a.internal, caCertificateRefs: [{group: "", kind: ConfigMap, name: gone}, {group: "", kind: ConfigMap, name: ca}]`)))
	require.Equal(t, ca, clusters(cfg)["infra/app/443"].TLS.CA)
	require.Equal(t, []string{"True Accepted", "False InvalidCACertificateRef"}, tlsConditions(t, status, "p"))
}

// A policy of a Service that no route of this controller uses is not reported.
func TestBackendTLSPolicyOfAnUnusedService(t *testing.T) {
	_, status := translateOK(t, backendTLSInput(t, service("infra", "unused", 80),
		tlsPolicy("p", "2026-01-01T00:00:00Z", `{group: "", kind: Service, name: unused}`, `hostname: a.internal, wellKnownCACertificates: System`)))
	require.Empty(t, status.BackendTLSPolicies)
}

// The ancestor of a policy is the Gateway, also when the route hangs on a ListenerSet.
func TestBackendTLSPolicyBehindAListenerSet(t *testing.T) {
	_, status := translateOK(t, loadPolicies(t, `
{apiVersion: gateway.networking.k8s.io/v1, kind: Gateway, metadata: {namespace: infra, name: gw}, spec: {gatewayClassName: fabric, allowedListeners: {namespaces: {from: All}}, listeners: [{name: http, port: 80, protocol: HTTP}]}}
---
{apiVersion: gateway.networking.k8s.io/v1, kind: ListenerSet, metadata: {namespace: infra, name: set}, spec: {parentRef: {name: gw}, listeners: [{name: more, port: 8080, protocol: HTTP}]}}
---
{apiVersion: gateway.networking.k8s.io/v1, kind: HTTPRoute, metadata: {namespace: infra, name: app}, spec: {parentRefs: [{kind: ListenerSet, name: set}], rules: [{backendRefs: [{name: app, port: 443}]}]}}
`, tlsService, tlsPolicy("p", "2026-01-01T00:00:00Z", toService, `hostname: a.internal, wellKnownCACertificates: System`)))
	require.Equal(t, []string{"True Accepted", "True ResolvedRefs"}, tlsConditions(t, status, "p"))
}
