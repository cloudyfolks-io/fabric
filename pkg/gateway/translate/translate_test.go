package translate

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"io"
	"math/big"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/yaml"
	gwv1 "sigs.k8s.io/gateway-api/apis/v1"

	gatewayapi "github.com/cloudyfolks-io/fabric/pkg/gateway"
	"github.com/cloudyfolks-io/fabric/pkg/gateway/ir"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
)

var update = flag.Bool("update", false, "write the golden files")

const class = `
apiVersion: gateway.networking.k8s.io/v1
kind: GatewayClass
metadata: {name: fabric, generation: 1}
spec: {controllerName: gateway.network.cloudyfolks.io/controller}
`

// load reads YAML objects into an Input. Every Service port has one endpoint, 10.0.0.1.
func load(t *testing.T, docs ...string) Input {
	t.Helper()
	in := Input{Endpoints: func(k BackendKey) (Backends, *netapi.Refusal) {
		return Backends{Addresses: []netip.AddrPort{netip.AddrPortFrom(netip.MustParseAddr("10.0.0.1"), uint16(k.Port))}}, nil
	}}
	dec := yaml.NewYAMLOrJSONDecoder(strings.NewReader(strings.Join(append([]string{class}, docs...), "\n---\n")), 4096)
	for {
		var raw json.RawMessage
		err := dec.Decode(&raw)
		if errors.Is(err, io.EOF) {
			return in
		}
		require.NoError(t, err)
		if len(raw) == 0 || string(raw) == "null" {
			continue
		}
		var typ metav1.TypeMeta
		require.NoError(t, json.Unmarshal(raw, &typ))
		switch typ.Kind {
		case "GatewayClass":
			in.GatewayClasses = appendObject(t, in.GatewayClasses, raw)
		case "Gateway":
			in.Gateways = appendObject(t, in.Gateways, raw)
		case "ListenerSet":
			in.ListenerSets = appendObject(t, in.ListenerSets, raw)
		case "HTTPRoute":
			in.HTTPRoutes = appendObject(t, in.HTTPRoutes, raw)
		case "ReferenceGrant":
			in.ReferenceGrants = appendObject(t, in.ReferenceGrants, raw)
		case "Namespace":
			in.Namespaces = appendObject(t, in.Namespaces, raw)
		case "Service":
			in.Services = appendObject(t, in.Services, raw)
		case "Secret":
			in.Secrets = appendObject(t, in.Secrets, raw)
		default:
			t.Fatalf("unknown kind %q", typ.Kind)
		}
	}
}

func appendObject[T any](t *testing.T, list []T, raw []byte) []T {
	t.Helper()
	var object T
	require.NoError(t, json.Unmarshal(raw, &object))
	return append(list, object)
}

func certificate(t *testing.T) (cert, key []byte) {
	t.Helper()
	private, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "test"},
		NotBefore:    time.Unix(0, 0),
		NotAfter:     time.Unix(1<<32, 0),
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &private.PublicKey, private)
	require.NoError(t, err)
	keyDER, err := x509.MarshalECPrivateKey(private)
	require.NoError(t, err)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
}

func tlsSecret(t *testing.T, namespace, name string) corev1.Secret {
	t.Helper()
	cert, key := certificate(t)
	return corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Type:       corev1.SecretTypeTLS,
		Data:       map[string][]byte{corev1.TLSCertKey: cert, corev1.TLSPrivateKeyKey: key},
	}
}

func service(namespace, name string, ports ...int) string {
	list := make([]string, 0, len(ports))
	for _, p := range ports {
		list = append(list, "{port: "+strconv.Itoa(p)+"}")
	}
	return "{apiVersion: v1, kind: Service, metadata: {namespace: " + namespace + ", name: " + name + "}, spec: {ports: [" + strings.Join(list, ",") + "]}}"
}

func translateOK(t *testing.T, in Input) (ir.Config, Statuses) {
	t.Helper()
	cfg, status, err := Translate(in)
	require.NoError(t, err)
	return cfg, status
}

func conditionOf(t *testing.T, conditions []metav1.Condition, conditionType string) string {
	t.Helper()
	c := meta.FindStatusCondition(conditions, conditionType)
	require.NotNil(t, c, "no condition %s in %v", conditionType, conditions)
	return string(c.Status) + " " + c.Reason
}

func gatewayListener(t *testing.T, s Statuses, gateway, name string) gwv1.ListenerStatus {
	t.Helper()
	namespace, n, _ := strings.Cut(gateway, "/")
	for _, l := range s.Gateways[types.NamespacedName{Namespace: namespace, Name: n}].Listeners {
		if string(l.Name) == name {
			return l
		}
	}
	t.Fatalf("no listener %s of %s", name, gateway)
	return gwv1.ListenerStatus{}
}

func setListener(t *testing.T, s Statuses, set, name string) gwv1.ListenerEntryStatus {
	t.Helper()
	namespace, n, _ := strings.Cut(set, "/")
	for _, l := range s.ListenerSets[types.NamespacedName{Namespace: namespace, Name: n}].Listeners {
		if string(l.Name) == name {
			return l
		}
	}
	t.Fatalf("no listener %s of %s", name, set)
	return gwv1.ListenerEntryStatus{}
}

func parent(t *testing.T, s Statuses, route string) []metav1.Condition {
	t.Helper()
	namespace, n, _ := strings.Cut(route, "/")
	parents := s.HTTPRoutes[types.NamespacedName{Namespace: namespace, Name: n}].Parents
	require.Len(t, parents, 1, "parents of %s", route)
	return parents[0].Conditions
}

// hosts maps the hostnames of one gateway port to the names of their routes, in order.
func hosts(cfg ir.Config, port int32) map[string][]string {
	out := map[string][]string{}
	for _, l := range cfg.Listeners {
		if l.Port != port {
			continue
		}
		for _, h := range l.Hosts {
			names := []string{}
			for _, r := range h.Routes {
				names = append(names, r.Name)
			}
			out[h.Hostname] = names
		}
	}
	return out
}

func onlyRoute(t *testing.T, cfg ir.Config) ir.Route {
	t.Helper()
	require.Len(t, cfg.Listeners, 1)
	require.Len(t, cfg.Listeners[0].Hosts, 1)
	require.Len(t, cfg.Listeners[0].Hosts[0].Routes, 1)
	return cfg.Listeners[0].Hosts[0].Routes[0]
}

const httpGateway = `
apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata: {namespace: infra, name: gw, generation: 3}
spec:
  gatewayClassName: fabric
  listeners:
  - {name: http, port: 80, protocol: HTTP}
`

// route is an HTTPRoute infra/<name> of the gateway with the given spec lines.
func route(name, spec string) string {
	return `
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata: {namespace: infra, name: ` + name + `, generation: 2}
spec:
  parentRefs: [{name: gw}]
` + spec
}

func TestGatewayClass(t *testing.T) {
	_, status := translateOK(t, load(t, `
{apiVersion: gateway.networking.k8s.io/v1, kind: GatewayClass, metadata: {name: other}, spec: {controllerName: example.com/other}}
---
{apiVersion: gateway.networking.k8s.io/v1, kind: GatewayClass, metadata: {name: params}, spec: {controllerName: gateway.network.cloudyfolks.io/controller, parametersRef: {group: "", kind: ConfigMap, name: x}}}
---
{apiVersion: gateway.networking.k8s.io/v1, kind: Gateway, metadata: {namespace: infra, name: foreign}, spec: {gatewayClassName: other, listeners: [{name: http, port: 80, protocol: HTTP}]}}
---
{apiVersion: gateway.networking.k8s.io/v1, kind: Gateway, metadata: {namespace: infra, name: broken}, spec: {gatewayClassName: params, listeners: [{name: http, port: 80, protocol: HTTP}]}}
`))
	require.Len(t, status.GatewayClasses, 2)
	require.Equal(t, "True Accepted", conditionOf(t, status.GatewayClasses["fabric"].Conditions, "Accepted"))
	require.Equal(t, "False InvalidParameters", conditionOf(t, status.GatewayClasses["params"].Conditions, "Accepted"))
	require.Len(t, status.Gateways, 1)
	broken := status.Gateways[types.NamespacedName{Namespace: "infra", Name: "broken"}]
	require.Equal(t, "False InvalidParameters", conditionOf(t, broken.Conditions, "Accepted"))
}

func TestGatewayStatus(t *testing.T) {
	cfg, status := translateOK(t, load(t, httpGateway, route("a", ""), service("infra", "svc", 80)))
	gw := status.Gateways[types.NamespacedName{Namespace: "infra", Name: "gw"}]
	require.Equal(t, "True Accepted", conditionOf(t, gw.Conditions, "Accepted"))
	require.Equal(t, "True Programmed", conditionOf(t, gw.Conditions, "Programmed"))
	require.Equal(t, int64(3), gw.Conditions[0].ObservedGeneration)
	l := gatewayListener(t, status, "infra/gw", "http")
	require.Equal(t, int32(1), l.AttachedRoutes)
	require.Equal(t, "True Accepted", conditionOf(t, l.Conditions, "Accepted"))
	require.Equal(t, "True Programmed", conditionOf(t, l.Conditions, "Programmed"))
	require.Equal(t, "True ResolvedRefs", conditionOf(t, l.Conditions, "ResolvedRefs"))
	require.Equal(t, "False NoConflicts", conditionOf(t, l.Conditions, "Conflicted"))
	require.Len(t, l.SupportedKinds, 1)
	require.Equal(t, gwv1.Kind("HTTPRoute"), l.SupportedKinds[0].Kind)
	require.Equal(t, "True Accepted", conditionOf(t, parent(t, status, "infra/a"), "Accepted"))
	require.Equal(t, gwv1.GatewayController("gateway.network.cloudyfolks.io/controller"),
		status.HTTPRoutes[types.NamespacedName{Namespace: "infra", Name: "a"}].Parents[0].ControllerName)
	require.Equal(t, 500, onlyRoute(t, cfg).DirectStatus, "a rule without backends")
}

func TestUnsupportedGatewayFields(t *testing.T) {
	for name, test := range map[string]struct{ spec, want string }{
		"parameters":     {"infrastructure: {parametersRef: {group: g, kind: K, name: nn}}", "False InvalidParameters"},
		"address type":   {"addresses: [{type: Hostname, value: a.example.com}]", "False UnsupportedAddress"},
		"client ca":      {"tls: {frontend: {default: {validation: {caCertificateRefs: [{group: '', kind: ConfigMap, name: ca}]}}}}", "False ListenersNotValid"},
		"plain address":  {"addresses: [{value: 192.0.2.1}]", "True Accepted"},
		"unknown is not": {"listeners: [{name: t, port: 80, protocol: TCP}]", "False ListenersNotValid"},
	} {
		t.Run(name, func(t *testing.T) {
			listeners := "\n  listeners: [{name: https, port: 443, protocol: HTTPS, tls: {certificateRefs: [{name: cert}]}}]"
			if strings.HasPrefix(test.spec, "listeners") {
				listeners = ""
			}
			in := load(t, `
apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata: {namespace: infra, name: gw}
spec:
  gatewayClassName: fabric
  `+test.spec+listeners)
			in.Secrets = []corev1.Secret{tlsSecret(t, "infra", "cert")}
			cfg, status := translateOK(t, in)
			gw := status.Gateways[types.NamespacedName{Namespace: "infra", Name: "gw"}]
			require.Equal(t, test.want, conditionOf(t, gw.Conditions, "Accepted"))
			require.Equal(t, strings.HasPrefix(test.want, "True"), len(cfg.Listeners) == 1)
		})
	}
}

func TestListenerConflictsInOneGateway(t *testing.T) {
	cfg, status := translateOK(t, load(t, `
apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata: {namespace: infra, name: gw}
spec:
  gatewayClassName: fabric
  listeners:
  - {name: a, port: 80, protocol: HTTP, hostname: a.example.com}
  - {name: b, port: 80, protocol: HTTPS, hostname: b.example.com}
  - {name: fine, port: 81, protocol: HTTP}
  - {name: tcp, port: 82, protocol: TCP}
`))
	for _, name := range []string{"a", "b"} {
		l := gatewayListener(t, status, "infra/gw", name)
		require.Equal(t, "True ProtocolConflict", conditionOf(t, l.Conditions, "Conflicted"))
		require.Equal(t, "False ProtocolConflict", conditionOf(t, l.Conditions, "Accepted"))
		require.Equal(t, "False Invalid", conditionOf(t, l.Conditions, "Programmed"))
	}
	require.Equal(t, "False UnsupportedProtocol", conditionOf(t, gatewayListener(t, status, "infra/gw", "tcp").Conditions, "Accepted"))
	require.Empty(t, gatewayListener(t, status, "infra/gw", "tcp").SupportedKinds)
	gw := status.Gateways[types.NamespacedName{Namespace: "infra", Name: "gw"}]
	require.Equal(t, "True ListenersNotValid", conditionOf(t, gw.Conditions, "Accepted"))
	require.Len(t, cfg.Listeners, 1)
	require.Equal(t, int32(81), cfg.Listeners[0].Port)
}

func setYAML(namespace, name, created, listeners string) string {
	return `
apiVersion: gateway.networking.k8s.io/v1
kind: ListenerSet
metadata: {namespace: ` + namespace + `, name: ` + name + `, creationTimestamp: "` + created + `"}
spec:
  parentRef: {name: gw, namespace: infra}
  listeners: ` + listeners
}

const sharedGateway = `
apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata: {namespace: infra, name: gw, creationTimestamp: "2026-06-01T00:00:00Z"}
spec:
  gatewayClassName: fabric
  allowedListeners: {namespaces: {from: Selector, selector: {matchLabels: {share: "yes"}}}}
  listeners:
  - {name: http, port: 80, protocol: HTTP, hostname: own.example.com}
---
{apiVersion: v1, kind: Namespace, metadata: {name: team, labels: {share: "yes"}}}
---
{apiVersion: v1, kind: Namespace, metadata: {name: stranger}}
`

func TestListenerSets(t *testing.T) {
	cfg, status := translateOK(t, load(t, sharedGateway,
		// older than the Gateway: the Gateway still wins
		setYAML("team", "old", "2026-01-01T00:00:00Z", `
  - {name: own, port: 80, protocol: HTTP, hostname: own.example.com}
  - {name: mine, port: 80, protocol: HTTP, hostname: mine.example.com}
  - {name: tls, port: 80, protocol: HTTPS, hostname: tls.example.com}`),
		setYAML("team", "new", "2026-07-01T00:00:00Z", `
  - {name: mine, port: 80, protocol: HTTP, hostname: mine.example.com}`),
		setYAML("stranger", "nope", "2026-01-01T00:00:00Z", `
  - {name: x, port: 80, protocol: HTTP, hostname: x.example.com}`),
	))
	require.Equal(t, "True HostnameConflict", conditionOf(t, setListener(t, status, "team/old", "own").Conditions, "Conflicted"))
	require.Equal(t, "True ProtocolConflict", conditionOf(t, setListener(t, status, "team/old", "tls").Conditions, "Conflicted"))
	require.Equal(t, "True Programmed", conditionOf(t, setListener(t, status, "team/old", "mine").Conditions, "Programmed"))
	require.Equal(t, "True HostnameConflict", conditionOf(t, setListener(t, status, "team/new", "mine").Conditions, "Conflicted"))
	require.Equal(t, "False NoConflicts", conditionOf(t, gatewayListener(t, status, "infra/gw", "http").Conditions, "Conflicted"))

	sets := status.ListenerSets
	require.Equal(t, "True Accepted", conditionOf(t, sets[types.NamespacedName{Namespace: "team", Name: "old"}].Conditions, "Accepted"))
	require.Equal(t, "False ListenersNotValid", conditionOf(t, sets[types.NamespacedName{Namespace: "team", Name: "new"}].Conditions, "Accepted"))
	require.Equal(t, "False NotAllowed", conditionOf(t, sets[types.NamespacedName{Namespace: "stranger", Name: "nope"}].Conditions, "Accepted"))
	gw := status.Gateways[types.NamespacedName{Namespace: "infra", Name: "gw"}]
	require.Equal(t, int32(1), *gw.AttachedListenerSets)
	require.Equal(t, "True Accepted", conditionOf(t, gw.Conditions, "Accepted"), "a ListenerSet does not spoil its Gateway")
	require.Equal(t, map[string][]string{"own.example.com": {}, "mine.example.com": {}}, hosts(cfg, 80))
}

func TestConflictedListenerTakesNoName(t *testing.T) {
	_, status := translateOK(t, load(t, sharedGateway,
		setYAML("team", "older", "2026-07-01T00:00:00Z", `
  - {name: x, port: 80, protocol: HTTPS, hostname: x.example.com}`),
		setYAML("team", "newer", "2026-08-01T00:00:00Z", `
  - {name: x, port: 80, protocol: HTTP, hostname: x.example.com}`),
	))
	require.Equal(t, "True ProtocolConflict", conditionOf(t, setListener(t, status, "team/older", "x").Conditions, "Conflicted"))
	require.Equal(t, "True Programmed", conditionOf(t, setListener(t, status, "team/newer", "x").Conditions, "Programmed"))
}

func TestListenerSetRoutes(t *testing.T) {
	routes := func(name, namespace, parentRef string) string {
		return `
{apiVersion: gateway.networking.k8s.io/v1, kind: HTTPRoute, metadata: {namespace: ` + namespace + `, name: ` + name + `}, spec: {parentRefs: [` + parentRef + `]}}`
	}
	cfg, status := translateOK(t, load(t, sharedGateway,
		setYAML("team", "set", "2026-07-01T00:00:00Z", `[{name: mine, port: 80, protocol: HTTP, hostname: mine.example.com}]`),
		setYAML("stranger", "nope", "2026-07-01T00:00:00Z", `[{name: x, port: 80, protocol: HTTP, hostname: x.example.com}]`),
		routes("set", "team", "{kind: ListenerSet, name: set}"),
		routes("gateway", "infra", "{name: gw}"),
		routes("refused", "stranger", "{kind: ListenerSet, name: nope}"),
	))
	require.Equal(t, map[string][]string{
		"own.example.com":  {"infra/gateway/0/0"},
		"mine.example.com": {"team/set/0/0"},
	}, hosts(cfg, 80))
	require.Equal(t, int32(1), setListener(t, status, "team/set", "mine").AttachedRoutes)
	require.Equal(t, "False NoMatchingParent", conditionOf(t, parent(t, status, "stranger/refused"), "Accepted"))
}

func TestCertificates(t *testing.T) {
	gateway := `
apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata: {namespace: infra, name: gw}
spec:
  gatewayClassName: fabric
  listeners:
  - {name: good, port: 443, protocol: HTTPS, hostname: good.example.com, tls: {certificateRefs: [{name: cert}]}}
  - {name: bad, port: 443, protocol: HTTPS, hostname: bad.example.com, tls: {certificateRefs: [REF]}}
`
	grant := func(from, to string) string {
		return `
{apiVersion: gateway.networking.k8s.io/v1, kind: ReferenceGrant, metadata: {namespace: certs, name: g}, spec: {from: [{group: gateway.networking.k8s.io, kind: ` + from + `, namespace: infra}], to: [{group: "", kind: Secret` + to + `}]}}`
	}
	broken := tlsSecret(t, "infra", "broken")
	broken.Data[corev1.TLSCertKey] = []byte("not PEM")
	chain := tlsSecret(t, "infra", "chain")
	chain.Data[corev1.TLSCertKey] = append(chain.Data[corev1.TLSCertKey], pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("junk")})...)
	// pem.Decode passes over these without an error.
	cut := tlsSecret(t, "infra", "cut")
	cut.Data[corev1.TLSCertKey] = append(cut.Data[corev1.TLSCertKey], "-----BEGIN CERTIFICATE-----\nMIIB\n"...)
	hole := tlsSecret(t, "infra", "hole")
	second, _ := certificate(t)
	hole.Data[corev1.TLSCertKey] = slices.Concat(hole.Data[corev1.TLSCertKey], []byte("-----BEGIN CERTIFICATE-----\nMIIB\n"), second)
	text := tlsSecret(t, "certs", "text")
	text.Data[corev1.TLSCertKey] = slices.Concat([]byte("subject=test\n"), text.Data[corev1.TLSCertKey], []byte("\n"))
	other := tlsSecret(t, "infra", "other")
	_, other.Data[corev1.TLSPrivateKeyKey] = certificate(t)
	opaque := tlsSecret(t, "infra", "opaque")
	opaque.Type = corev1.SecretTypeOpaque

	for name, test := range map[string]struct{ ref, grant, want string }{
		"missing":                {"{name: nothing}", "", "False InvalidCertificateRef"},
		"not PEM":                {"{name: broken}", "", "False InvalidCertificateRef"},
		"bad chain":              {"{name: chain}", "", "False InvalidCertificateRef"},
		"cut off chain":          {"{name: cut}", "", "False InvalidCertificateRef"},
		"broken block inside":    {"{name: hole}", "", "False InvalidCertificateRef"},
		"text around":            {"{namespace: certs, name: text}", grant("Gateway", ""), "True ResolvedRefs"},
		"wrong key":              {"{name: other}", "", "False InvalidCertificateRef"},
		"wrong type":             {"{name: opaque}", "", "False InvalidCertificateRef"},
		"wrong kind":             {"{kind: ConfigMap, name: cert}", "", "False InvalidCertificateRef"},
		"no grant":               {"{namespace: certs, name: cert}", "", "False RefNotPermitted"},
		"no grant, absent":       {"{namespace: certs, name: nothing}", "", "False RefNotPermitted"},
		"grant for another kind": {"{namespace: certs, name: cert}", grant("HTTPRoute", ""), "False RefNotPermitted"},
		"grant for another name": {"{namespace: certs, name: cert}", grant("Gateway", ", name: x"), "False RefNotPermitted"},
		"grant":                  {"{namespace: certs, name: cert}", grant("Gateway", ""), "True ResolvedRefs"},
		"grant by name":          {"{namespace: certs, name: cert}", grant("Gateway", ", name: cert"), "True ResolvedRefs"},
	} {
		t.Run(name, func(t *testing.T) {
			in := load(t, strings.Replace(gateway, "REF", test.ref, 1), test.grant)
			in.Secrets = []corev1.Secret{tlsSecret(t, "infra", "cert"), tlsSecret(t, "certs", "cert"), broken, chain, cut, hole, text, other, opaque}
			cfg, status := translateOK(t, in)
			require.Equal(t, test.want, conditionOf(t, gatewayListener(t, status, "infra/gw", "bad").Conditions, "ResolvedRefs"))
			require.Equal(t, "True Programmed", conditionOf(t, gatewayListener(t, status, "infra/gw", "good").Conditions, "Programmed"))
			require.Len(t, cfg.Listeners, 1)
			require.True(t, cfg.Listeners[0].TLS)
			if strings.HasPrefix(test.want, "True") {
				require.Len(t, cfg.Listeners[0].Hosts, 2)
				require.Regexp(t, "^certs/", cfg.Listeners[0].Hosts[0].SecretNames[0])
				require.Len(t, cfg.Secrets, 2)
				return
			}
			require.Equal(t, map[string][]string{"good.example.com": {}}, hosts(cfg, 443))
			require.Len(t, cfg.Secrets, 1)
			require.Equal(t, "infra/cert", cfg.Secrets[0].Name)
			require.Equal(t, []string{"infra/cert"}, cfg.Listeners[0].Hosts[0].SecretNames)
		})
	}
}

func TestListenerSetCertificateGrant(t *testing.T) {
	in := load(t, sharedGateway,
		setYAML("team", "set", "2026-07-01T00:00:00Z", `[{name: t, port: 443, protocol: HTTPS, hostname: t.example.com, tls: {certificateRefs: [{namespace: infra, name: cert}]}}]`))
	in.Secrets = []corev1.Secret{tlsSecret(t, "infra", "cert")}
	_, status := translateOK(t, in)
	require.Equal(t, "False RefNotPermitted", conditionOf(t, setListener(t, status, "team/set", "t").Conditions, "ResolvedRefs"))

	in.ReferenceGrants = load(t, `
{apiVersion: gateway.networking.k8s.io/v1, kind: ReferenceGrant, metadata: {namespace: infra, name: g}, spec: {from: [{group: gateway.networking.k8s.io, kind: ListenerSet, namespace: team}], to: [{group: "", kind: Secret}]}}`).ReferenceGrants
	_, status = translateOK(t, in)
	require.Equal(t, "True ResolvedRefs", conditionOf(t, setListener(t, status, "team/set", "t").Conditions, "ResolvedRefs"))
}

func TestRouteAttachment(t *testing.T) {
	gateway := `
apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata: {namespace: infra, name: gw}
spec:
  gatewayClassName: fabric
  listeners:
  - {name: same, port: 80, protocol: HTTP, hostname: same.example.com}
  - {name: all, port: 80, protocol: HTTP, hostname: all.example.com, allowedRoutes: {namespaces: {from: All}}}
  - {name: labelled, port: 80, protocol: HTTP, hostname: labelled.example.com, allowedRoutes: {namespaces: {from: Selector, selector: {matchLabels: {a: b}}}}}
  - {name: kinds, port: 81, protocol: HTTP, allowedRoutes: {kinds: [{kind: GRPCRoute}]}}
  - {name: mixed, port: 82, protocol: HTTP, allowedRoutes: {kinds: [{kind: GRPCRoute}, {kind: HTTPRoute}]}}
`
	for name, test := range map[string]struct{ namespace, ref, hostnames, want string }{
		"same namespace":        {"infra", "sectionName: same", "", "True Accepted"},
		"other namespace":       {"app", "sectionName: same", "", "False NotAllowedByListeners"},
		"all namespaces":        {"app", "sectionName: all", "", "True Accepted"},
		"selected namespace":    {"picked", "sectionName: labelled", "", "True Accepted"},
		"not selected":          {"app", "sectionName: labelled", "", "False NotAllowedByListeners"},
		"other kind only":       {"infra", "sectionName: kinds", "", "False NotAllowedByListeners"},
		"kind among others":     {"infra", "sectionName: mixed", "", "True Accepted"},
		"no such section":       {"infra", "sectionName: nothing", "", "False NoMatchingParent"},
		"no such port":          {"infra", "port: 8080", "", "False NoMatchingParent"},
		"port":                  {"infra", "port: 82", "", "True Accepted"},
		"hostname of another":   {"infra", "sectionName: same", "[other.example.com]", "False NoMatchingListenerHostname"},
		"hostname by wildcard":  {"infra", "sectionName: same", `["*.example.com"]`, "True Accepted"},
		"wildcard not the apex": {"infra", "sectionName: same", `["*.same.example.com"]`, "False NoMatchingListenerHostname"},
	} {
		t.Run(name, func(t *testing.T) {
			hostnames := ""
			if test.hostnames != "" {
				hostnames = "\n  hostnames: " + test.hostnames
			}
			_, status := translateOK(t, load(t, gateway,
				`{apiVersion: v1, kind: Namespace, metadata: {name: picked, labels: {a: b}}}`,
				`
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata: {namespace: `+test.namespace+`, name: r}
spec:
  parentRefs: [{namespace: infra, name: gw, `+test.ref+`}]`+hostnames))
			require.Equal(t, test.want, conditionOf(t, parent(t, status, test.namespace+"/r"), "Accepted"))
		})
	}
	_, status := translateOK(t, load(t, gateway))
	require.Equal(t, "False InvalidRouteKinds", conditionOf(t, gatewayListener(t, status, "infra/gw", "kinds").Conditions, "ResolvedRefs"))
	require.Empty(t, gatewayListener(t, status, "infra/gw", "kinds").SupportedKinds)
	require.Len(t, gatewayListener(t, status, "infra/gw", "mixed").SupportedKinds, 1)
}

func TestForeignParentsGetNoStatus(t *testing.T) {
	_, status := translateOK(t, load(t, `
{apiVersion: gateway.networking.k8s.io/v1, kind: HTTPRoute, metadata: {namespace: infra, name: r}, spec: {parentRefs: [{name: nothing}, {group: "", kind: Service, name: s}]}}`))
	require.Empty(t, status.HTTPRoutes)
}

func TestHostnames(t *testing.T) {
	cfg, _ := translateOK(t, load(t, `
apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata: {namespace: infra, name: gw}
spec:
  gatewayClassName: fabric
  listeners:
  - {name: any, port: 80, protocol: HTTP}
  - {name: wildcard, port: 80, protocol: HTTP, hostname: "*.example.com"}
  - {name: exact, port: 80, protocol: HTTP, hostname: foo.example.com}
`,
		route("plain", "  rules: [{matches: [{path: {value: /plain}}]}]"),
		route("wild", `  hostnames: ["*.example.com", other.org]`),
		route("bar", "  hostnames: [bar.example.com]\n  rules: [{matches: [{path: {value: /bar}}]}]"),
	))
	require.Equal(t, map[string][]string{
		// the route without hostnames attaches to all three listeners
		"":                {"infra/plain/0/0"},
		"other.org":       {"infra/wild/0/0", "infra/plain/0/0"},
		"*.example.com":   {"infra/wild/0/0", "infra/plain/0/0"},
		"bar.example.com": {"infra/bar/0/0", "infra/wild/0/0", "infra/plain/0/0"},
		// only what is attached to the exact listener serves its name: the routes of
		// the wildcard and the empty listener do not leak into it
		"foo.example.com": {"infra/wild/0/0", "infra/plain/0/0"},
	}, hosts(cfg, 80))
}

func TestListenerIsolation(t *testing.T) {
	cfg, _ := translateOK(t, load(t, `
apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata: {namespace: infra, name: gw}
spec:
  gatewayClassName: fabric
  listeners:
  - {name: wildcard, port: 80, protocol: HTTP, hostname: "*.example.com"}
  - {name: exact, port: 80, protocol: HTTP, hostname: foo.example.com}
`, `
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata: {namespace: infra, name: wild}
spec:
  parentRefs: [{name: gw, sectionName: wildcard}]
  hostnames: [foo.example.com, bar.example.com]`))
	require.Equal(t, map[string][]string{
		"*.example.com":   {},
		"bar.example.com": {"infra/wild/0/0"},
		"foo.example.com": {},
	}, hosts(cfg, 80))
}

func TestPrecedence(t *testing.T) {
	at := func(name, created, spec string) string {
		return `
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata: {namespace: infra, name: ` + name + `, creationTimestamp: "` + created + `"}
spec:
  parentRefs: [{name: gw}]
` + spec
	}
	cfg, _ := translateOK(t, load(t, httpGateway,
		at("z-old", "2026-01-01T00:00:00Z", `  rules: [{matches: [{path: {value: /a}}]}]`),
		at("a-new", "2026-02-01T00:00:00Z", `  rules: [{matches: [{path: {value: /a}}]}]`),
		at("b-new", "2026-02-01T00:00:00Z", `  rules: [{matches: [{path: {value: /a}}]}]`),
		at("m", "2026-03-01T00:00:00Z", `  rules:
  - matches: [{path: {value: /a}, queryParams: [{name: q, value: "1"}]}]
  - matches: [{path: {value: /a}, headers: [{name: h, value: "1"}]}]
  - matches: [{path: {value: /a}, headers: [{name: h, value: "1"}, {name: i, value: "1"}]}]
  - matches: [{path: {value: /a}, method: GET}]
  - matches: [{path: {value: /longer}}]
  - matches: [{path: {type: RegularExpression, value: "/a.*"}}]
  - matches: [{path: {type: Exact, value: /a}}, {path: {value: /}}]`),
	))
	require.Equal(t, []string{
		"infra/m/6/0", // exact
		"infra/m/5/0", // regular expression
		"infra/m/4/0", // longest prefix
		"infra/m/3/0", // method
		"infra/m/2/0", // two headers
		"infra/m/1/0", // one header
		"infra/m/0/0", // query parameter
		"infra/z-old/0/0",
		"infra/a-new/0/0",
		"infra/b-new/0/0",
		"infra/m/6/1",
	}, hosts(cfg, 80)[""])
}

func TestMatches(t *testing.T) {
	cfg, _ := translateOK(t, load(t, httpGateway, route("r", `  rules:
  - matches:
    - path: {value: /abc/}
      method: POST
      headers: [{name: Foo, value: "1"}, {name: foo, value: "2"}, {type: RegularExpression, name: re, value: "a.+"}]
      queryParams: [{name: q, value: "1"}, {name: q, value: "2"}]`)))
	require.Equal(t, ir.Match{
		PathPrefix:  "/abc",
		Method:      "POST",
		Headers:     []ir.ValueMatch{{Name: "Foo", Value: "1"}, {Name: "re", Value: "a.+", Regex: true}},
		QueryParams: []ir.ValueMatch{{Name: "q", Value: "1"}},
	}, onlyRoute(t, cfg).Match)
}

func TestBackends(t *testing.T) {
	grant := `
{apiVersion: gateway.networking.k8s.io/v1, kind: ReferenceGrant, metadata: {namespace: other, name: g}, spec: {from: [{group: gateway.networking.k8s.io, kind: HTTPRoute, namespace: infra}], to: [{group: "", kind: Service}]}}`
	svc := ir.WeightedCluster{Cluster: "infra/svc/80", Weight: 1}
	for name, test := range map[string]struct {
		refs, grant string
		resolved    string
		status      int
		backends    []ir.WeightedCluster
	}{
		"found":         {"[{name: svc, port: 80}]", "", "True ResolvedRefs", 0, []ir.WeightedCluster{svc}},
		"no service":    {"[{name: nothing, port: 80}]", "", "False BackendNotFound", 500, nil},
		"no port":       {"[{name: svc, port: 81}]", "", "False BackendNotFound", 500, nil},
		"not a service": {"[{kind: Thing, group: example.com, name: svc}]", "", "False InvalidKind", 500, nil},
		"no grant":      {"[{namespace: other, name: svc, port: 80}]", "", "False RefNotPermitted", 500, nil},
		"grant": {
			"[{namespace: other, name: svc, port: 80}]", grant, "True ResolvedRefs", 0,
			[]ir.WeightedCluster{{Cluster: "other/svc/80", Weight: 1}},
		},
		"weights": {
			"[{name: svc, port: 80, weight: 3}, {name: two, port: 80, weight: 7}]", "", "True ResolvedRefs", 0,
			[]ir.WeightedCluster{{Cluster: "infra/svc/80", Weight: 3}, {Cluster: "infra/two/80", Weight: 7}},
		},
		"one of two invalid": {
			"[{name: svc, port: 80}, {name: nothing, port: 80}]", "", "False BackendNotFound", 0,
			[]ir.WeightedCluster{svc, {Cluster: InvalidCluster, Weight: 1}},
		},
		"weight zero":             {"[{name: svc, port: 80, weight: 0}]", "", "True ResolvedRefs", 500, nil},
		"refused by the resolver": {"[{name: two, port: 81}]", "", "False UnsupportedValue", 500, nil},
	} {
		t.Run(name, func(t *testing.T) {
			in := load(t, httpGateway, route("r", "  rules: [{backendRefs: "+test.refs+"}]"),
				service("infra", "svc", 80), service("infra", "two", 80, 81), service("other", "svc", 80), test.grant)
			endpoints := in.Endpoints
			in.Endpoints = func(k BackendKey) (Backends, *netapi.Refusal) {
				if k.Port == 81 {
					return Backends{}, &netapi.Refusal{Reason: "UnsupportedValue", Message: "no"}
				}
				return endpoints(k)
			}
			cfg, status := translateOK(t, in)
			require.Equal(t, test.resolved, conditionOf(t, parent(t, status, "infra/r"), "ResolvedRefs"))
			require.Equal(t, "True Accepted", conditionOf(t, parent(t, status, "infra/r"), "Accepted"))
			r := onlyRoute(t, cfg)
			require.Equal(t, test.status, r.DirectStatus)
			require.Equal(t, test.backends, r.Backends)
			for _, b := range r.Backends {
				require.True(t, slices.ContainsFunc(cfg.Clusters, func(c ir.Cluster) bool { return c.Name == b.Cluster }), "cluster %s", b.Cluster)
			}
			if test.resolved == "False RefNotPermitted" {
				require.Empty(t, status.Backends)
				require.Empty(t, cfg.Clusters)
			}
		})
	}
}

func TestBackendsOfTheResolver(t *testing.T) {
	in := load(t, httpGateway,
		route("a", "  rules: [{backendRefs: [{name: svc, port: 80}]}]"),
		route("b", "  rules: [{backendRefs: [{name: svc, port: 80}, {name: svc, port: 81}]}]"),
		`{apiVersion: gateway.networking.k8s.io/v1, kind: HTTPRoute, metadata: {namespace: app, name: refused}, spec: {parentRefs: [{namespace: infra, name: gw}], rules: [{backendRefs: [{name: svc, port: 80}]}]}}`,
		service("infra", "svc", 80, 81), service("app", "svc", 80))
	in.Endpoints = func(k BackendKey) (Backends, *netapi.Refusal) {
		if k.Port == 81 {
			return Backends{}, &netapi.Refusal{Reason: "BackendNotFound", Message: "not yet"}
		}
		return Backends{}, nil
	}
	cfg, status := translateOK(t, in)
	require.Equal(t, []BackendKey{{"infra", "svc", 80}, {"infra", "svc", 81}}, status.Backends,
		"also what the resolver refuses, so that it can sync it, and nothing of a route that is not attached")
	require.Equal(t, []ir.Cluster{{Name: "infra/svc/80"}, {Name: InvalidCluster}}, cfg.Clusters, "a service without endpoints keeps its cluster")
}

func TestFilters(t *testing.T) {
	cfg, _ := translateOK(t, load(t, httpGateway, service("infra", "svc", 80), route("r", `  rules:
  - matches: [{path: {value: /old}}]
    backendRefs: [{name: svc, port: 80}]
    timeouts: {request: 10s, backendRequest: 500ms}
    filters:
    - type: RequestHeaderModifier
      requestHeaderModifier: {set: [{name: X-A, value: "1"}], add: [{name: X-B, value: "2"}], remove: [X-C]}
    - type: ResponseHeaderModifier
      responseHeaderModifier: {remove: [Server]}
    - type: URLRewrite
      urlRewrite: {hostname: in.example.com, path: {type: ReplacePrefixMatch, replacePrefixMatch: /new}}
    - type: CORS
      cors: {allowOrigins: ["https://a.example.com"], allowMethods: [GET], allowHeaders: [X-A], exposeHeaders: [X-B], allowCredentials: true, maxAge: 60}`)))
	r := onlyRoute(t, cfg)
	require.Equal(t, ir.Filters{
		RequestHeaders:  &ir.HeaderChanges{Set: []ir.Header{{Name: "X-A", Value: "1"}}, Add: []ir.Header{{Name: "X-B", Value: "2"}}, Remove: []string{"X-C"}},
		ResponseHeaders: &ir.HeaderChanges{Remove: []string{"Server"}},
		Rewrite:         &ir.Rewrite{Hostname: "in.example.com", Path: &ir.PathModifier{Prefix: "/old", Value: "/new"}},
		CORS: &ir.CORS{
			AllowOrigins: []string{"https://a.example.com"}, AllowMethods: []string{"GET"},
			AllowHeaders: []string{"X-A"}, ExposeHeaders: []string{"X-B"},
			AllowCredentials: true, MaxAge: time.Minute,
		},
	}, r.Filters)
	require.Equal(t, ir.Timeouts{Request: 10 * time.Second, BackendRequest: 500 * time.Millisecond}, r.Timeouts)
}

func TestRedirect(t *testing.T) {
	for name, test := range map[string]struct {
		listener, filter string
		want             ir.Redirect
	}{
		"to https": {
			"{name: l, port: 80, protocol: HTTP}", "{scheme: https, statusCode: 301}",
			ir.Redirect{Scheme: "https", Port: 443, Status: 301},
		},
		"keeps the listener": {
			"{name: l, port: 8080, protocol: HTTP}", "{hostname: b.example.com}",
			ir.Redirect{Scheme: "http", Hostname: "b.example.com", Port: 8080, Status: 302},
		},
		"port and path": {
			"{name: l, port: 80, protocol: HTTP}", "{port: 8443, path: {type: ReplaceFullPath, replaceFullPath: /x}}",
			ir.Redirect{Scheme: "http", Port: 8443, Status: 302, Path: &ir.PathModifier{Full: true, Value: "/x"}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, _ := translateOK(t, load(t, `
apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata: {namespace: infra, name: gw}
spec: {gatewayClassName: fabric, listeners: [`+test.listener+`]}`,
				route("r", "  rules: [{filters: [{type: RequestRedirect, requestRedirect: "+test.filter+"}]}]")))
			r := onlyRoute(t, cfg)
			require.Zero(t, r.DirectStatus)
			require.Equal(t, &test.want, r.Filters.Redirect)
		})
	}
}

func TestUnsupportedRules(t *testing.T) {
	for name, test := range map[string]struct{ rule, reason string }{
		"extension":                       {"{filters: [{type: ExtensionRef, extensionRef: {group: g, kind: K, name: nn}}]}", "UnsupportedValue"},
		"mirror":                          {"{filters: [{type: RequestMirror, requestMirror: {backendRef: {name: svc, port: 80}}}]}", "UnsupportedValue"},
		"backend filter":                  {"{backendRefs: [{name: svc, port: 80, filters: [{type: RequestHeaderModifier, requestHeaderModifier: {remove: [A]}}]}]}", "UnsupportedValue"},
		"newline in a header value":       {`{filters: [{type: RequestHeaderModifier, requestHeaderModifier: {set: [{name: a, value: "b\nc"}]}}]}`, "UnsupportedValue"},
		"return in an added value":        {`{filters: [{type: ResponseHeaderModifier, responseHeaderModifier: {add: [{name: a, value: "b\rc"}]}}]}`, "UnsupportedValue"},
		"newline in a removed name":       {`{filters: [{type: RequestHeaderModifier, requestHeaderModifier: {remove: ["a\nb"]}}]}`, "UnsupportedValue"},
		"empty removed name":              {`{filters: [{type: ResponseHeaderModifier, responseHeaderModifier: {remove: [""]}}]}`, "UnsupportedValue"},
		"newline in a redirect path":      {`{filters: [{type: RequestRedirect, requestRedirect: {path: {type: ReplaceFullPath, replaceFullPath: "/a\nb"}}}]}`, "UnsupportedValue"},
		"NUL in a rewrite prefix":         {`{filters: [{type: URLRewrite, urlRewrite: {path: {type: ReplacePrefixMatch, replacePrefixMatch: "/a\0b"}}}]}`, "UnsupportedValue"},
		"newline in a CORS origin":        {`{filters: [{type: CORS, cors: {allowOrigins: ["https://a\nb"]}}]}`, "UnsupportedValue"},
		"newline in an exposed header":    {`{filters: [{type: CORS, cors: {exposeHeaders: ["a\nb"]}}]}`, "UnsupportedValue"},
		"host header":                     {"{backendRefs: [{name: svc, port: 80}], filters: [{type: RequestHeaderModifier, requestHeaderModifier: {set: [{name: Host, value: x}]}}]}", "UnsupportedValue"},
		"redirect+rewrite":                {"{filters: [{type: RequestRedirect, requestRedirect: {scheme: https}}, {type: URLRewrite, urlRewrite: {hostname: a.example.com}}]}", "IncompatibleFilters"},
		"redirect+backend":                {"{backendRefs: [{name: svc, port: 80}], filters: [{type: RequestRedirect, requestRedirect: {scheme: https}}]}", "IncompatibleFilters"},
		"repeated":                        {"{filters: [{type: URLRewrite, urlRewrite: {hostname: a.example.com}}, {type: URLRewrite, urlRewrite: {hostname: b.example.com}}]}", "IncompatibleFilters"},
		"prefix rewrite without a prefix": {"{matches: [{path: {type: Exact, value: /a}}], filters: [{type: URLRewrite, urlRewrite: {path: {type: ReplacePrefixMatch, replacePrefixMatch: /b}}}]}", "UnsupportedValue"},
	} {
		t.Run(name, func(t *testing.T) {
			in := load(t, httpGateway, service("infra", "svc", 80), route("r", "  rules: ["+test.rule+"]"))
			cfg, status := translateOK(t, in)
			require.Equal(t, "False "+test.reason, conditionOf(t, parent(t, status, "infra/r"), "Accepted"))
			r := onlyRoute(t, cfg)
			require.Equal(t, 500, r.DirectStatus, "fails closed, so that no other route takes the request")
			require.Equal(t, ir.Filters{}, r.Filters)
			require.Zero(t, gatewayListener(t, status, "infra/gw", "http").AttachedRoutes)

			in = load(t, httpGateway, service("infra", "svc", 80), route("r", "  rules: ["+test.rule+", {matches: [{path: {value: /fine}}], backendRefs: [{name: svc, port: 80}]}]"))
			_, status = translateOK(t, in)
			require.Equal(t, "True Accepted", conditionOf(t, parent(t, status, "infra/r"), "Accepted"))
			require.Equal(t, "True "+test.reason, conditionOf(t, parent(t, status, "infra/r"), "PartiallyInvalid"))
		})
	}
}

func TestInvalidRegularExpression(t *testing.T) {
	cfg, status := translateOK(t, load(t, httpGateway, route("r", `  rules: [{matches: [{path: {type: RegularExpression, value: "("}}]}, {matches: [{headers: [{type: RegularExpression, name: h, value: "("}]}]}]`)))
	require.Equal(t, "False UnsupportedValue", conditionOf(t, parent(t, status, "infra/r"), "Accepted"))
	require.Empty(t, hosts(cfg, 80)[""], "Envoy would refuse the whole configuration")
}

// What Envoy 1.39 refuses or what is too large for it, and what it takes.
func TestRegularExpressions(t *testing.T) {
	for expression, ok := range map[string]bool{
		"/[a-z]{200}":                            true,
		"/v[0-9]+/(users|groups)/[^/]{1,64}":     true,
		`/a\x41\x{e9}\101`:                       true,
		`/a\\p{Letter}`:                          true,
		"/[a-z]{1000}":                           false,
		"(a{100}){10}":                           false,
		"[acegikmoqsuwyACEGIKMOQSUWY02468]{600}": false,
		`\p{Letter}`:                             false,
		`[\PL]`:                                  false,
		`\x{212A}`:                               false,
		`\400`:                                   false,
	} {
		_, err := valueMatch("h", expression, "RegularExpression")
		require.Equal(t, ok, err == nil, "%s: %v", expression, err)
	}
}

func TestBindPorts(t *testing.T) {
	gateways := `
{apiVersion: gateway.networking.k8s.io/v1, kind: Gateway, metadata: {namespace: infra, name: a}, spec: {gatewayClassName: fabric, listeners: [{name: http, port: 80, protocol: HTTP}]}}
---
{apiVersion: gateway.networking.k8s.io/v1, kind: Gateway, metadata: {namespace: infra, name: b}, spec: {gatewayClassName: fabric, listeners: [{name: http, port: 80, protocol: HTTP}, {name: more, port: 8080, protocol: HTTP}]}}
`
	binds := func(cfg ir.Config) []string {
		var out []string
		for _, l := range cfg.Listeners {
			out = append(out, l.Gateway.Name+":"+strconv.Itoa(int(l.Port))+"="+strconv.Itoa(int(l.Bind)))
		}
		return out
	}
	cfg, _ := translateOK(t, load(t, gateways))
	require.Equal(t, []string{"a:80=10000", "b:80=10001", "b:8080=10002"}, binds(cfg))

	cfg, _ = translateOK(t, load(t, gateways,
		`{apiVersion: v1, kind: Service, metadata: {namespace: fabric-gateway, name: b, labels: {gateway.network.cloudyfolks.io/gateway: infra.b}}, spec: {ports: [{port: 80, targetPort: 10000}, {port: 9999, targetPort: 10001}]}}`,
		// not the Service of the fleet: a project must not choose ports
		`{apiVersion: v1, kind: Service, metadata: {namespace: app, name: a, labels: {gateway.network.cloudyfolks.io/gateway: infra.a}}, spec: {ports: [{port: 80, targetPort: 10002}]}}`,
	))
	require.Equal(t, []string{"a:80=10002", "b:80=10000", "b:8080=10003"}, binds(cfg))
}

func TestOrderOfTheInputDoesNotMatter(t *testing.T) {
	in := golden(t)
	want, wantStatus := translateOK(t, in)
	slices.Reverse(in.Gateways)
	slices.Reverse(in.ListenerSets)
	slices.Reverse(in.HTTPRoutes)
	slices.Reverse(in.Secrets)
	slices.Reverse(in.Services)
	cfg, status := translateOK(t, in)
	require.Equal(t, want, cfg)
	require.Equal(t, wantStatus, status)
}

func golden(t *testing.T) Input {
	t.Helper()
	raw, err := os.ReadFile("testdata/platform.yaml")
	require.NoError(t, err)
	in := load(t, string(raw))
	in.Secrets = []corev1.Secret{tlsSecret(t, "bedrock-gateway", "platform"), tlsSecret(t, "rook-ceph", "s3")}
	return in
}

func TestGolden(t *testing.T) {
	cfg, _ := translateOK(t, golden(t))
	for i := range cfg.Secrets {
		cfg.Secrets[i].Cert, cfg.Secrets[i].Key = nil, nil
	}
	got, err := json.MarshalIndent(cfg, "", "  ")
	require.NoError(t, err)
	got = append(got, '\n')
	if *update {
		require.NoError(t, os.WriteFile("testdata/platform.golden.json", got, 0o600))
	}
	want, err := os.ReadFile("testdata/platform.golden.json")
	require.NoError(t, err)
	require.Equal(t, string(want), string(got))
}

// The VPC of the backends goes with the cluster: Envoy binds its address for that VPC.
func TestClustersKeepTheVPCOfTheirBackends(t *testing.T) {
	in := load(t, httpGateway, route("r", "  rules: [{backendRefs: [{name: svc, port: 80}]}]"), service("infra", "svc", 80))
	in.Endpoints = func(BackendKey) (Backends, *netapi.Refusal) {
		return Backends{VPC: "vpc-a"}, nil
	}
	cfg, _ := translateOK(t, in)
	require.Equal(t, []ir.Cluster{{Name: "infra/svc/80", VPC: "vpc-a"}}, cfg.Clusters)
}

// The label of the Service of a Gateway with a long name is cut, and its ports stay.
func TestBindsOfALongGatewayNameStay(t *testing.T) {
	name := strings.Repeat("g", 80)
	long := strings.Replace(httpGateway, "name: gw", "name: "+name, 1)
	kept := `{apiVersion: v1, kind: Service, metadata: {namespace: fabric-gateway, name: kept, labels: {"gateway.network.cloudyfolks.io/gateway": "` +
		gatewayapi.ServiceLabelValue("infra", name) + `"}}, spec: {ports: [{port: 80, targetPort: 10007}]}}`
	cfg, _ := translateOK(t, load(t, long, kept))
	require.Len(t, cfg.Listeners, 1)
	require.Equal(t, int32(10007), cfg.Listeners[0].Bind)
}
