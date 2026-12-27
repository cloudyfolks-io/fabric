package xds

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net/netip"
	"os"
	"slices"
	"testing"
	"time"

	clusterv3 "github.com/envoyproxy/go-control-plane/envoy/config/cluster/v3"
	listenerv3 "github.com/envoyproxy/go-control-plane/envoy/config/listener/v3"
	routev3 "github.com/envoyproxy/go-control-plane/envoy/config/route/v3"
	hcmv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/network/http_connection_manager/v3"
	cachev3 "github.com/envoyproxy/go-control-plane/pkg/cache/v3"
	resourcev3 "github.com/envoyproxy/go-control-plane/pkg/resource/v3"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
	"k8s.io/apimachinery/pkg/types"

	endpointv3 "github.com/envoyproxy/go-control-plane/envoy/config/endpoint/v3"

	"github.com/cloudyfolks-io/fabric/pkg/gateway/ir"
)

// testCA signs the certificates of a test.
type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	PEM  []byte
}

func newTestCA(t *testing.T) *testCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "ca"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return &testCA{cert: cert, key: key, PEM: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})}
}

func (ca *testCA) issue(t *testing.T, name string, hosts ...string) ir.Secret {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: name}, DNSNames: hosts,
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	require.NoError(t, err)
	keyDER, err := x509.MarshalECPrivateKey(key)
	require.NoError(t, err)
	return ir.Secret{
		Name: name,
		Cert: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		Key:  pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}),
	}
}

func prefixRoute(name, prefix, cluster string) ir.Route {
	return ir.Route{Name: name, Match: ir.Match{PathPrefix: prefix}, Backends: []ir.WeightedCluster{{Cluster: cluster, Weight: 1}}}
}

func endpoints(addresses ...string) []netip.AddrPort {
	out := make([]netip.AddrPort, len(addresses))
	for i, a := range addresses {
		out[i] = netip.MustParseAddrPort(a)
	}
	return out
}

func snapshot(t *testing.T, cfg ir.Config) *cachev3.Snapshot {
	t.Helper()
	s, err := Snapshot(cfg, "1", nil)
	require.NoError(t, err)
	require.NoError(t, s.Consistent())
	return s
}

// render is the snapshot as JSON with stable key order.
func render(t *testing.T, s *cachev3.Snapshot) []byte {
	t.Helper()
	out := map[string]map[string]any{}
	for kind, url := range map[string]string{
		"listeners": resourcev3.ListenerType, "routes": resourcev3.RouteType,
		"clusters": resourcev3.ClusterType, "endpoints": resourcev3.EndpointType,
		"secrets": resourcev3.SecretType,
	} {
		out[kind] = map[string]any{}
		for name, r := range s.GetResources(url) {
			raw, err := protojson.Marshal(r)
			require.NoError(t, err)
			var v any
			require.NoError(t, json.Unmarshal(raw, &v))
			out[kind][name] = v
		}
	}
	b, err := json.MarshalIndent(out, "", "  ")
	require.NoError(t, err)
	return append(b, '\n')
}

func golden(t *testing.T, name string, s *cachev3.Snapshot) {
	t.Helper()
	got := render(t, s)
	path := "testdata/" + name + ".json"
	if os.Getenv("UPDATE_GOLDEN") != "" {
		require.NoError(t, os.WriteFile(path, got, 0o644))
	}
	want, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, string(bytes.TrimSpace(want)), string(bytes.TrimSpace(got)))
}

func routeConfig(t *testing.T, s *cachev3.Snapshot, name string) *routev3.RouteConfiguration {
	t.Helper()
	r, ok := s.GetResources(resourcev3.RouteType)[name]
	require.True(t, ok, "route configurations: %v", s.GetResources(resourcev3.RouteType))
	return r.(*routev3.RouteConfiguration)
}

func listener(t *testing.T, s *cachev3.Snapshot, name string) *listenerv3.Listener {
	t.Helper()
	l, ok := s.GetResources(resourcev3.ListenerType)[name]
	require.True(t, ok, "listeners: %v", s.GetResources(resourcev3.ListenerType))
	return l.(*listenerv3.Listener)
}

// firstRoute translates one route on a plain listener and returns what Envoy gets.
func firstRoute(t *testing.T, r ir.Route) *routev3.Route {
	t.Helper()
	s := snapshot(t, ir.Config{Listeners: []ir.Listener{{
		Gateway: types.NamespacedName{Namespace: "ns", Name: "gw"}, Port: 80, Bind: 10000,
		Hosts: []ir.VirtualHost{{Routes: []ir.Route{r}}},
	}}})
	return routeConfig(t, s, "ns/gw/80").VirtualHosts[0].Routes[0]
}

// domainsByStatus lists the domains of the virtual hosts that only answer with a status.
func domainsByStatus(rc *routev3.RouteConfiguration, status uint32) []string {
	var out []string
	for _, vh := range rc.VirtualHosts {
		if len(vh.Routes) == 1 && vh.Routes[0].GetDirectResponse().GetStatus() == status {
			out = append(out, vh.Domains...)
		}
	}
	slices.Sort(out)
	return out
}

func TestSnapshotEmpty(t *testing.T) {
	s := snapshot(t, ir.Config{})
	require.Empty(t, s.GetResources(resourcev3.ListenerType))
	require.Equal(t, "1", s.GetVersion(resourcev3.ListenerType))
	require.Equal(t, "1", s.GetVersion(resourcev3.SecretType))
}

// The server of an ADS answers for a type only when Envoy asks for all of its
// resources: one secret that no listener names would keep all others from Envoy.
func TestOnlyNamedSecretsArePublished(t *testing.T) {
	ca := newTestCA(t)
	gw := types.NamespacedName{Namespace: "ns", Name: "gw"}
	s := snapshot(t, ir.Config{
		Listeners: []ir.Listener{
			{Gateway: gw, Port: 443, Bind: 10000, TLS: true, Hosts: []ir.VirtualHost{{Hostname: "a.example.com", SecretNames: []string{"a"}}}},
			{Gateway: gw, Port: 80, Bind: 10001, Hosts: []ir.VirtualHost{{SecretNames: []string{"plain"}}}},
		},
		Secrets: []ir.Secret{ca.issue(t, "a", "a.example.com"), ca.issue(t, "plain"), ca.issue(t, "unused")},
	})
	require.Len(t, s.GetResources(resourcev3.SecretType), 1)
	require.Contains(t, s.GetResources(resourcev3.SecretType), "a")
}

func TestSnapshotGolden(t *testing.T) {
	gw := types.NamespacedName{Namespace: "infra", Name: "public"}
	// Fixed text: the golden file must not change from run to run.
	secret := ir.Secret{Name: "infra/site", Cert: []byte("certificate"), Key: []byte("key")}
	golden(t, "basic", snapshot(t, ir.Config{
		Listeners: []ir.Listener{
			{Gateway: gw, Port: 80, Bind: 10000, Hosts: []ir.VirtualHost{{Routes: []ir.Route{{
				Name: "redirect", Match: ir.Match{PathPrefix: "/"},
				Filters: ir.Filters{Redirect: &ir.Redirect{Scheme: "https", Status: 301}},
			}}}}},
			{Gateway: gw, Port: 443, Bind: 10001, TLS: true, Hosts: []ir.VirtualHost{{
				Hostname: "s3.example.com", SecretNames: []string{"infra/site"},
				Routes: []ir.Route{prefixRoute("s3", "/", "rook/rgw/80")},
			}}},
		},
		Clusters: []ir.Cluster{
			{Name: "rook/rgw/80", Endpoints: endpoints("10.16.0.6:80", "10.16.0.5:80")},
			{Name: "infra/api/443", Endpoints: endpoints("[fd00::1]:6443"), TLS: &ir.UpstreamTLS{ServerName: "api.infra.svc", CA: []byte("ca")}},
		},
		Secrets: []ir.Secret{secret},
	}))
}

func TestFilterChainsBySNI(t *testing.T) {
	ca := newTestCA(t)
	gw := types.NamespacedName{Namespace: "ns", Name: "gw"}
	s := snapshot(t, ir.Config{
		Listeners: []ir.Listener{{Gateway: gw, Port: 443, Bind: 10000, TLS: true, Hosts: []ir.VirtualHost{
			{Hostname: "", SecretNames: []string{"default"}, Routes: []ir.Route{prefixRoute("d", "/", "c")}},
			{Hostname: "example.org", SecretNames: []string{"default"}},
			{Hostname: "second.org", SecretNames: []string{"second"}},
			{Hostname: "a.wild.org", SecretNames: []string{"wild"}},
			{Hostname: "*.wild.org", SecretNames: []string{"wild"}},
			{Hostname: "b.wild.org", SecretNames: []string{"b"}},
		}}},
		Secrets: []ir.Secret{
			ca.issue(t, "default", "example.org"), ca.issue(t, "second", "second.org"),
			ca.issue(t, "wild", "*.wild.org"), ca.issue(t, "b", "b.wild.org"),
		},
		Clusters: []ir.Cluster{{Name: "c"}},
	})

	chains := map[string]string{}
	for _, chain := range listener(t, s, "ns/gw/443").FilterChains {
		sni := ""
		if names := chain.GetFilterChainMatch().GetServerNames(); len(names) > 0 {
			require.Len(t, names, 1, "one chain for each SNI name")
			sni = names[0]
		}
		chains[sni] = chainManager(t, chain).GetRds().GetRouteConfigName()
	}
	require.Equal(t, map[string]string{
		"":            "ns/gw/443/default",
		"example.org": "ns/gw/443/default",
		"second.org":  "ns/gw/443/second",
		"a.wild.org":  "ns/gw/443/wild",
		"*.wild.org":  "ns/gw/443/wild",
		"b.wild.org":  "ns/gw/443/b",
	}, chains)

	// The catch-all chain serves only the names of no other chain.
	require.Equal(t, []string{"*.wild.org", "a.wild.org", "b.wild.org", "second.org"},
		domainsByStatus(routeConfig(t, s, "ns/gw/443/default"), 421))
	// A connection to the wildcard certificate can be reused for b.wild.org, which is not of it.
	require.Equal(t, []string{"*", "b.wild.org"}, domainsByStatus(routeConfig(t, s, "ns/gw/443/wild"), 421))
	require.Equal(t, []string{"*"}, domainsByStatus(routeConfig(t, s, "ns/gw/443/second"), 421))
}

func TestNoCatchAllChain(t *testing.T) {
	ca := newTestCA(t)
	s := snapshot(t, ir.Config{
		Listeners: []ir.Listener{{Gateway: types.NamespacedName{Namespace: "ns", Name: "gw"}, Port: 443, Bind: 10000, TLS: true, Hosts: []ir.VirtualHost{
			{Hostname: "a.example.com", SecretNames: []string{"a"}},
			{Hostname: "b.example.com", SecretNames: []string{"b"}},
		}}},
		Secrets: []ir.Secret{ca.issue(t, "a", "a.example.com"), ca.issue(t, "b", "b.example.com")},
	})
	// An unknown Host matches no virtual host: Envoy answers 404.
	require.Len(t, routeConfig(t, s, "ns/gw/443/a").VirtualHosts, 1)
	require.Len(t, listener(t, s, "ns/gw/443").FilterChains, 2)
}

func TestSnapshotRefusesAmbiguousConfig(t *testing.T) {
	gw := types.NamespacedName{Namespace: "ns", Name: "gw"}
	for name, cfg := range map[string]ir.Config{
		"two listeners on one port of Envoy": {Listeners: []ir.Listener{
			{Gateway: gw, Port: 80, Bind: 10000}, {Gateway: gw, Port: 81, Bind: 10000},
		}},
		"one hostname twice": {Listeners: []ir.Listener{{Gateway: gw, Port: 80, Bind: 10000, Hosts: []ir.VirtualHost{
			{Hostname: "a.example.com"}, {Hostname: "a.example.com"},
		}}}},
		"unknown secret": {Listeners: []ir.Listener{{Gateway: gw, Port: 443, Bind: 10000, TLS: true, Hosts: []ir.VirtualHost{
			{Hostname: "a.example.com", SecretNames: []string{"missing"}},
		}}}},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Snapshot(cfg, "1", nil)
			require.Error(t, err)
		})
	}
}

func TestRouteTimeouts(t *testing.T) {
	r := prefixRoute("r", "/", "c")
	require.Zero(t, firstRoute(t, r).GetRoute().Timeout.AsDuration())
	require.NotNil(t, firstRoute(t, r).GetRoute().Timeout, "Envoy ends a request after 15s without it")

	r.Timeouts = ir.Timeouts{Request: time.Minute}
	require.Equal(t, time.Minute, firstRoute(t, r).GetRoute().Timeout.AsDuration())
	r.Timeouts = ir.Timeouts{Request: time.Minute, BackendRequest: time.Second}
	require.Equal(t, time.Second, firstRoute(t, r).GetRoute().Timeout.AsDuration())
	r.Timeouts = ir.Timeouts{BackendRequest: time.Second}
	require.Equal(t, time.Second, firstRoute(t, r).GetRoute().Timeout.AsDuration())
}

func TestRouteWithoutBackends(t *testing.T) {
	for name, r := range map[string]ir.Route{
		"none":           {Match: ir.Match{PathPrefix: "/"}},
		"all weightless": {Match: ir.Match{PathPrefix: "/"}, Backends: []ir.WeightedCluster{{Cluster: "c"}}},
	} {
		t.Run(name, func(t *testing.T) {
			require.EqualValues(t, 500, firstRoute(t, r).GetDirectResponse().GetStatus())
		})
	}
	require.EqualValues(t, 403, firstRoute(t, ir.Route{DirectStatus: 403}).GetDirectResponse().GetStatus())
}

func TestWeightedClusters(t *testing.T) {
	r := prefixRoute("r", "/", "a")
	r.Backends = []ir.WeightedCluster{{Cluster: "a", Weight: 3}, {Cluster: "b", Weight: 1}, {Cluster: "c"}}
	action := firstRoute(t, r).GetRoute()
	clusters := action.GetWeightedClusters().GetClusters()
	require.Len(t, clusters, 2)
	require.EqualValues(t, 3, clusters[0].Weight.GetValue())
	// A backend that does not exist is a cluster that is not published: its share gets 500.
	require.Equal(t, routev3.RouteAction_INTERNAL_SERVER_ERROR, action.ClusterNotFoundResponseCode)
}

// What Envoy would refuse in one route must not stop the routes of others.
func TestBadRouteAnswers500(t *testing.T) {
	bad := map[string]ir.Route{
		"header value": {Match: ir.Match{PathPrefix: "/"}, Filters: ir.Filters{RequestHeaders: &ir.HeaderChanges{
			Set: []ir.Header{{Name: "x", Value: "a\r\nb"}},
		}}},
		// The RoutePolicy filters are a piece of their own. Without them nothing may pass.
		"policy": {Match: ir.Match{PathPrefix: "/"}, Policy: &ir.Policy{RequestsPerSecond: 1, Burst: 1}},
	}
	for name, r := range bad {
		t.Run(name, func(t *testing.T) {
			if r.Policy != nil && applyPolicy != nil {
				t.Skip("policies are built")
			}
			r.Backends = []ir.WeightedCluster{{Cluster: "c", Weight: 1}}
			require.EqualValues(t, 500, firstRoute(t, r).GetDirectResponse().GetStatus())
		})
	}
}

// Nothing tells which requests such a route means.
func TestRouteWithBadExpressionIsLeftOut(t *testing.T) {
	for name, match := range map[string]ir.Match{
		"path":            {PathRegex: "("},
		"too large":       {PathRegex: "(a{1000}){1}b{900}"},
		"header":          {Headers: []ir.ValueMatch{{Name: "x", Value: "(", Regex: true}}},
		"query parameter": {QueryParams: []ir.ValueMatch{{Name: "x", Value: "(", Regex: true}}},
		// Go knows these class names and RE2 does not.
		"long name of a class":      {PathRegex: `/\p{Letter}+`},
		"class name in lower case":  {PathRegex: `/\p{greek}`},
		"class in brackets":         {PathRegex: `/[a-z\p{LC}]`},
		"negated class":             {PathRegex: `/\P{^Cn}`},
		"class after a quoted part": {PathRegex: `/\Q.\E\p{ASCII}`},
		"script of a newer Unicode": {PathRegex: `/\p{Garay}`},
		"header with such a class":  {Headers: []ir.ValueMatch{{Name: "x", Value: `\p{Assigned}`, Regex: true}}},
	} {
		t.Run(name, func(t *testing.T) {
			s := snapshot(t, ir.Config{Listeners: []ir.Listener{{
				Gateway: types.NamespacedName{Namespace: "ns", Name: "gw"}, Port: 80, Bind: 10000,
				Hosts: []ir.VirtualHost{{Routes: []ir.Route{{Name: "bad", Match: match}, prefixRoute("good", "/", "c")}}},
			}}})
			routes := routeConfig(t, s, "ns/gw/80").VirtualHosts[0].Routes
			require.Len(t, routes, 1)
			require.Equal(t, "good", routes[0].Name)
		})
	}
}

func TestRouteWithExpressionThatRE2ReadsIsKept(t *testing.T) {
	for _, expression := range []string{
		`/\pL+`, `/\PN`, `/[\p{Greek}\P{^Lu}]`, `/\p{Any}`, `/\p{^Zs}`, `/\\p{Letter}`, `/\Q\p{Letter}\E`, `/\Q\p{Letter}`,
	} {
		t.Run(expression, func(t *testing.T) {
			require.Equal(t, expression, firstRoute(t, ir.Route{Match: ir.Match{PathRegex: expression}}).Match.GetSafeRegex().GetRegex())
		})
	}
}

// The default of Envoy is 1024 of each, for all requests to a Service.
func TestClusterTakesManyRequests(t *testing.T) {
	s := snapshot(t, ir.Config{Clusters: []ir.Cluster{{Name: "c"}}})
	cluster := s.GetResources(resourcev3.ClusterType)["c"].(*clusterv3.Cluster)
	thresholds := cluster.GetCircuitBreakers().GetThresholds()
	require.Len(t, thresholds, 1)
	require.EqualValues(t, upstreamLimit, thresholds[0].GetMaxConnections().GetValue())
	require.EqualValues(t, upstreamLimit, thresholds[0].GetMaxPendingRequests().GetValue())
	require.EqualValues(t, upstreamLimit, thresholds[0].GetMaxRequests().GetValue())
}

func TestPathMatch(t *testing.T) {
	require.Equal(t, "/", firstRoute(t, ir.Route{Match: ir.Match{PathPrefix: "/"}}).Match.GetPrefix())
	require.Equal(t, "/", firstRoute(t, ir.Route{}).Match.GetPrefix())
	require.Equal(t, "/a", firstRoute(t, ir.Route{Match: ir.Match{PathPrefix: "/a/"}}).Match.GetPathSeparatedPrefix())
	require.Equal(t, "/a/", firstRoute(t, ir.Route{Match: ir.Match{PathExact: "/a/"}}).Match.GetPath())
}

func TestHeaderValuesAreNotFormats(t *testing.T) {
	r := prefixRoute("r", "/", "c")
	r.Filters.RequestHeaders = &ir.HeaderChanges{
		Set: []ir.Header{{Name: "x-a", Value: "100%"}, {Name: "Host", Value: "internal.example.com"}},
		Add: []ir.Header{{Name: "x-b", Value: "%DOWNSTREAM_REMOTE_ADDRESS%"}},
	}
	got := firstRoute(t, r)
	require.Len(t, got.RequestHeadersToAdd, 2)
	require.Equal(t, "100%%", got.RequestHeadersToAdd[0].Header.Value)
	require.Equal(t, "%%DOWNSTREAM_REMOTE_ADDRESS%%", got.RequestHeadersToAdd[1].Header.Value)
	require.Equal(t, "internal.example.com", got.GetRoute().GetHostRewriteLiteral())
}

func TestRedirectPort(t *testing.T) {
	for _, c := range []struct {
		name     string
		listener int32
		redirect ir.Redirect
		want     uint32
	}{
		{"to https from 80", 80, ir.Redirect{Scheme: "https"}, 0},
		{"host from 80", 80, ir.Redirect{Hostname: "b.example.com"}, 0},
		{"host from 8080 keeps the port of the listener", 8080, ir.Redirect{Hostname: "b.example.com"}, 8080},
		{"to https from 8080", 8080, ir.Redirect{Scheme: "https"}, 443},
		{"explicit port", 80, ir.Redirect{Port: 8443}, 8443},
		{"explicit default port", 80, ir.Redirect{Scheme: "https", Port: 443}, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := snapshot(t, ir.Config{Listeners: []ir.Listener{{
				Gateway: types.NamespacedName{Namespace: "ns", Name: "gw"}, Port: c.listener, Bind: 10000,
				Hosts: []ir.VirtualHost{{Routes: []ir.Route{{Filters: ir.Filters{Redirect: &c.redirect}}}}},
			}}})
			got := s.GetResources(resourcev3.RouteType)
			require.Len(t, got, 1)
			for _, rc := range got {
				require.Equal(t, c.want, rc.(*routev3.RouteConfiguration).VirtualHosts[0].Routes[0].GetRedirect().GetPortRedirect())
			}
		})
	}
}

func chainManager(t *testing.T, chain *listenerv3.FilterChain) *hcmv3.HttpConnectionManager {
	t.Helper()
	require.Len(t, chain.Filters, 1)
	m := &hcmv3.HttpConnectionManager{}
	require.NoError(t, chain.Filters[0].GetTypedConfig().UnmarshalTo(m))
	return m
}

// Ranges of VPCs overlap: a cluster of a VPC is reached only from the address of its VPC.
func TestClustersOfAVPCBindTheirSource(t *testing.T) {
	backend := []netip.AddrPort{netip.MustParseAddrPort("10.0.0.5:80")}
	cfg := ir.Config{Clusters: []ir.Cluster{
		{Name: "bound", VPC: "vpc-a", Endpoints: backend},
		{Name: "unbound", VPC: "vpc-b", Endpoints: backend},
		{Name: "direct", Endpoints: backend},
	}}
	s, err := Snapshot(cfg, "1", map[string]netip.Addr{"vpc-a": netip.MustParseAddr("100.112.0.7")})
	require.NoError(t, err)

	clusters := s.GetResources(resourcev3.ClusterType)
	endpoints := s.GetResources(resourcev3.EndpointType)
	address := func(name string) string {
		return clusters[name].(*clusterv3.Cluster).GetUpstreamBindConfig().GetSourceAddress().GetAddress()
	}
	count := func(name string) int {
		return len(endpoints[name].(*endpointv3.ClusterLoadAssignment).GetEndpoints())
	}
	require.Equal(t, "100.112.0.7", address("bound"))
	require.Equal(t, 1, count("bound"))
	require.Zero(t, count("unbound"), "a backend of a VPC without a source must get no traffic")
	require.Empty(t, address("direct"))
	require.Equal(t, 1, count("direct"))
}
