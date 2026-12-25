package xds

// The tests of this file run a real Envoy in Docker on the network of the host,
// with an ADS server of the test. They need ENVOY_IMAGE:
//
//	ENVOY_IMAGE=docker.io/envoyproxy/envoy:distroless-v1.39.6 go test ./pkg/gateway/xds/

import (
	"bufio"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	discoveryv3 "github.com/envoyproxy/go-control-plane/envoy/service/discovery/v3"
	cachev3 "github.com/envoyproxy/go-control-plane/pkg/cache/v3"
	resourcev3 "github.com/envoyproxy/go-control-plane/pkg/resource/v3"
	serverv3 "github.com/envoyproxy/go-control-plane/pkg/server/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"k8s.io/apimachinery/pkg/types"

	"github.com/cloudyfolks-io/fabric/pkg/gateway/ir"
)

const nodeID = "envoy-test"

// envoy is a running Envoy and the server that configures it.
type envoy struct {
	t       *testing.T
	cache   cachev3.SnapshotCache
	mu      sync.Mutex
	refused []string
	acked   map[string]string // version by type
	version int
}

func freePort(t *testing.T) int32 {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer l.Close()
	return int32(l.Addr().(*net.TCPAddr).Port)
}

func startEnvoy(t *testing.T) *envoy {
	t.Helper()
	image := os.Getenv("ENVOY_IMAGE")
	if image == "" {
		t.Skip("ENVOY_IMAGE is not set")
	}
	e := &envoy{t: t, cache: cachev3.NewSnapshotCache(true, cachev3.IDHash{}, nil), acked: map[string]string{}}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	server := serverv3.NewServer(ctx, e.cache, serverv3.CallbackFuncs{
		StreamRequestFunc: func(_ int64, req *discoveryv3.DiscoveryRequest) error {
			e.mu.Lock()
			defer e.mu.Unlock()
			if d := req.GetErrorDetail(); d != nil {
				e.refused = append(e.refused, req.GetTypeUrl()+": "+d.GetMessage())
			} else if req.GetVersionInfo() != "" {
				e.acked[req.GetTypeUrl()] = req.GetVersionInfo()
			}
			return nil
		},
	})
	g := grpc.NewServer()
	discoveryv3.RegisterAggregatedDiscoveryServiceServer(g, server)
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	go func() { _ = g.Serve(lis) }()
	t.Cleanup(g.Stop)

	bootstrap := fmt.Sprintf(`
node: {id: %s, cluster: test}
layered_runtime:
  layers: [{name: static, static_layer: {re2.max_program_size.error_level: %d}}]
dynamic_resources:
  ads_config: {api_type: GRPC, transport_api_version: V3, grpc_services: [{envoy_grpc: {cluster_name: ads}}]}
  cds_config: {ads: {}, resource_api_version: V3}
  lds_config: {ads: {}, resource_api_version: V3}
static_resources:
  clusters:
  - name: ads
    type: STATIC
    typed_extension_protocol_options:
      envoy.extensions.upstreams.http.v3.HttpProtocolOptions:
        "@type": type.googleapis.com/envoy.extensions.upstreams.http.v3.HttpProtocolOptions
        explicit_http_config: {http2_protocol_options: {}}
    load_assignment:
      cluster_name: ads
      endpoints: [{lb_endpoints: [{endpoint: {address: {socket_address: {address: 127.0.0.1, port_value: %d}}}}]}]
`, nodeID, MaxProgramSize, lis.Addr().(*net.TCPAddr).Port)

	name := fmt.Sprintf("fabric-xds-test-%d", lis.Addr().(*net.TCPAddr).Port)
	log := &strings.Builder{}
	cmd := exec.Command("docker", "run", "--rm", "--name", name, "--network", "host", image,
		"--config-yaml", bootstrap, "--disable-hot-restart", "--log-level", "warning")
	cmd.Stdout, cmd.Stderr = log, log
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		_ = exec.Command("docker", "rm", "-f", name).Run()
		_ = cmd.Wait()
		if t.Failed() {
			t.Log(log.String())
		}
	})
	return e
}

// apply publishes the configuration and waits until Envoy has taken all of it.
func (e *envoy) apply(cfg ir.Config) {
	e.t.Helper()
	e.version++
	version := strconv.Itoa(e.version)
	s, err := Snapshot(cfg, version, nil)
	require.NoError(e.t, err)
	require.NoError(e.t, s.Consistent())
	require.NoError(e.t, e.cache.SetSnapshot(context.Background(), nodeID, s))

	want := []string{resourcev3.ListenerType, resourcev3.ClusterType}
	for _, url := range []string{resourcev3.RouteType, resourcev3.EndpointType, resourcev3.SecretType} {
		if len(s.GetResources(url)) > 0 {
			want = append(want, url)
		}
	}
	require.EventuallyWithT(e.t, func(c *assert.CollectT) {
		e.mu.Lock()
		defer e.mu.Unlock()
		require.Empty(e.t, e.refused, "Envoy refused the configuration")
		for _, url := range want {
			assert.Equal(c, version, e.acked[url], url)
		}
	}, time.Minute, 100*time.Millisecond)
}

// backend answers with what it got.
type echo struct {
	Name    string      `json:"name"`
	Method  string      `json:"method"`
	URI     string      `json:"uri"`
	Host    string      `json:"host"`
	Headers http.Header `json:"headers"`
}

func backendHandler(name string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Header.Get("Upgrade") != "":
			conn, buf, err := w.(http.Hijacker).Hijack()
			if err != nil {
				return
			}
			defer conn.Close()
			fmt.Fprintf(buf, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: %s\r\nConnection: Upgrade\r\n\r\n", r.Header.Get("Upgrade"))
			_ = buf.Flush()
			_, _ = io.Copy(conn, buf)
		case strings.HasPrefix(r.URL.Path, "/upload"):
			sum := sha256.New()
			n, err := io.Copy(sum, r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			fmt.Fprintf(w, "%d %x", n, sum.Sum(nil))
		case strings.HasPrefix(r.URL.Path, "/download"):
			_, _ = io.Copy(w, io.LimitReader(pattern{}, gib))
		default:
			if d, err := time.ParseDuration(r.URL.Query().Get("sleep")); err == nil {
				time.Sleep(d)
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(echo{Name: name, Method: r.Method, URI: r.RequestURI, Host: r.Host, Headers: r.Header})
		}
	})
}

const gib = 1 << 30

type pattern struct{}

func (pattern) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = byte(i)
	}
	return len(p), nil
}

func addrPort(url string) netip.AddrPort {
	_, address, _ := strings.Cut(url, "://")
	return netip.MustParseAddrPort(address)
}

func backendCluster(t *testing.T, name string) ir.Cluster {
	t.Helper()
	s := httptest.NewServer(backendHandler(name))
	t.Cleanup(s.Close)
	return ir.Cluster{Name: name, Endpoints: []netip.AddrPort{addrPort(s.URL)}}
}

// client sends the SNI sni to the Envoy port, whatever the URL names.
func client(ca *testCA, port int32, sni string, h2 bool) *http.Client {
	pool := x509.NewCertPool()
	pool.AddCert(ca.cert)
	return &http.Client{
		Timeout:       2 * time.Minute,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{
			ForceAttemptHTTP2: h2,
			TLSClientConfig:   &tls.Config{RootCAs: pool, ServerName: sni},
			DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, network, fmt.Sprintf("127.0.0.1:%d", port))
			},
		},
	}
}

type answer struct {
	status int
	header http.Header
	echo   echo
}

func do(t *testing.T, c *http.Client, method, url string, header http.Header) answer {
	t.Helper()
	req, err := http.NewRequest(method, url, nil)
	require.NoError(t, err)
	for k, v := range header {
		if k == "Host" {
			req.Host = v[0]
			continue
		}
		req.Header[k] = v
	}
	res, err := c.Do(req)
	require.NoError(t, err)
	defer res.Body.Close()
	out := answer{status: res.StatusCode, header: res.Header}
	body, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	_ = json.Unmarshal(body, &out.echo)
	return out
}

func TestEnvoy(t *testing.T) {
	e := startEnvoy(t)
	ca := newTestCA(t)
	gw := types.NamespacedName{Namespace: "infra", Name: "public"}
	plain, secure := freePort(t), freePort(t)

	backendCA := newTestCA(t)
	backendSecret := backendCA.issue(t, "backend", "backend.test")
	pair, err := tls.X509KeyPair(backendSecret.Cert, backendSecret.Key)
	require.NoError(t, err)
	tlsBackend := httptest.NewUnstartedServer(backendHandler("tls"))
	tlsBackend.TLS = &tls.Config{Certificates: []tls.Certificate{pair}}
	tlsBackend.StartTLS()
	t.Cleanup(tlsBackend.Close)

	rewrite := func(name, prefix, value string) ir.Route {
		r := prefixRoute(name, prefix, "a")
		r.Filters.Rewrite = &ir.Rewrite{Path: &ir.PathModifier{Prefix: prefix, Value: value}}
		return r
	}
	matched := func(match ir.Match) ir.Route {
		return ir.Route{Match: match, Backends: []ir.WeightedCluster{{Cluster: "b", Weight: 1}}}
	}
	headers := prefixRoute("headers", "/headers", "a")
	headers.Filters.RequestHeaders = &ir.HeaderChanges{
		Set:    []ir.Header{{Name: "x-percent", Value: "100% %DOWNSTREAM_REMOTE_ADDRESS%"}, {Name: "Host", Value: "set.internal"}},
		Remove: []string{"x-drop", "host"},
	}
	headers.Filters.ResponseHeaders = &ir.HeaderChanges{Set: []ir.Header{{Name: "x-out", Value: "yes"}}}
	cors := prefixRoute("cors", "/cors", "a")
	cors.Filters.CORS = &ir.CORS{
		AllowOrigins: []string{"https://*.example.com"}, AllowMethods: []string{"PUT", "GET"},
		AllowHeaders: []string{"x-a"}, AllowCredentials: true, MaxAge: time.Minute,
	}
	partial := prefixRoute("partial", "/partial", "a")
	partial.Backends = []ir.WeightedCluster{{Cluster: "a", Weight: 1}, {Cluster: "gone", Weight: 1}}
	routes := []ir.Route{
		matched(ir.Match{PathExact: "/exact"}),
		matched(ir.Match{PathRegex: "/api/v[0-9]+/users/[a-z0-9-]{1,64}/keys/[A-Za-z0-9]{1,128}"}),
		matched(ir.Match{PathPrefix: "/match", Method: "DELETE"}),
		matched(ir.Match{PathPrefix: "/match", Headers: []ir.ValueMatch{{Name: "x-env", Value: "canary"}}}),
		matched(ir.Match{PathPrefix: "/match", QueryParams: []ir.ValueMatch{{Name: "v", Value: "[0-9]+", Regex: true}}}),
		rewrite("to-root", "/strip", "/"),
		rewrite("to-other", "/old", "/new/"),
		headers, cors, partial,
		prefixRoute("tls", "/tls-good", "tls-good"),
		prefixRoute("tls", "/tls-bad", "tls-bad"),
		prefixRoute("none", "/no-endpoints", "empty"),
		prefixRoute("all", "/", "a"),
	}
	// Envoy takes every class that the check lets through, and gets none of the others.
	for i, name := range classNames {
		routes = append(routes, matched(ir.Match{PathRegex: fmt.Sprintf(`/class/%d/\p{%s}`, i, name)}))
	}
	routes = append(routes, matched(ir.Match{PathRegex: `/\p{Letter}+`}), matched(ir.Match{PathRegex: `/\p{Garay}+`}))

	cfg := ir.Config{
		Listeners: []ir.Listener{
			{Gateway: gw, Port: 80, Bind: plain, Hosts: []ir.VirtualHost{{Routes: []ir.Route{
				{Match: ir.Match{PathPrefix: "/prefix"}, Filters: ir.Filters{Redirect: &ir.Redirect{
					Scheme: "https", Status: 301, Path: &ir.PathModifier{Prefix: "/prefix", Value: "/other"},
				}}},
				{Match: ir.Match{PathPrefix: "/"}, Filters: ir.Filters{Redirect: &ir.Redirect{Scheme: "https", Status: 301}}},
			}}}},
			{Gateway: gw, Port: 443, Bind: secure, TLS: true, Hosts: []ir.VirtualHost{
				{Hostname: "app.example.com", SecretNames: []string{"app", "app-second"}, Routes: routes},
				{Hostname: "*.wild.example.com", SecretNames: []string{"wild"}, Routes: []ir.Route{prefixRoute("w", "/", "b")}},
				{Hostname: "own.wild.example.com", SecretNames: []string{"own"}, Routes: []ir.Route{prefixRoute("o", "/", "a")}},
			}},
		},
		Clusters: []ir.Cluster{
			backendCluster(t, "a"),
			backendCluster(t, "b"),
			{Name: "empty"},
			{Name: "tls-good", Endpoints: []netip.AddrPort{addrPort(tlsBackend.URL)}, TLS: &ir.UpstreamTLS{ServerName: "backend.test", CA: backendCA.PEM}},
			{Name: "tls-bad", Endpoints: []netip.AddrPort{addrPort(tlsBackend.URL)}, TLS: &ir.UpstreamTLS{ServerName: "other.test", CA: backendCA.PEM}},
		},
		Secrets: []ir.Secret{
			ca.issue(t, "app", "app.example.com"), ca.issue(t, "app-second", "second.example.com"),
			ca.issue(t, "wild", "*.wild.example.com"), ca.issue(t, "own", "own.wild.example.com"),
			ca.issue(t, "unused", "unused.example.com"),
		},
	}
	e.apply(cfg)

	app := client(ca, secure, "app.example.com", true)
	get := func(path string) answer {
		t.Helper()
		return do(t, app, "GET", "https://app.example.com"+path, nil)
	}
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		res, err := app.Get("https://app.example.com/")
		if assert.NoError(c, err) {
			res.Body.Close()
			assert.Equal(c, 200, res.StatusCode)
		}
	}, 30*time.Second, 200*time.Millisecond)

	t.Run("certificate by SNI", func(t *testing.T) {
		for sni, name := range map[string]string{"app.example.com": "app", "x.wild.example.com": "wild", "own.wild.example.com": "own"} {
			pool := x509.NewCertPool()
			pool.AddCert(ca.cert)
			conn, err := tls.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", secure), &tls.Config{RootCAs: pool, ServerName: sni})
			require.NoError(t, err, sni)
			require.Equal(t, name, conn.ConnectionState().PeerCertificates[0].Subject.CommonName, sni)
			conn.Close()
		}
		_, err := tls.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", secure), &tls.Config{InsecureSkipVerify: true, ServerName: "unknown.test"})
		require.Error(t, err)
	})

	t.Run("TLS 1.1 is refused", func(t *testing.T) {
		_, err := tls.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", secure), &tls.Config{
			InsecureSkipVerify: true, ServerName: "app.example.com", MinVersion: tls.VersionTLS10, MaxVersion: tls.VersionTLS11,
		})
		require.Error(t, err)
	})

	t.Run("host of another certificate", func(t *testing.T) {
		require.Equal(t, 200, get("/").status)
		res := get("/")
		require.Equal(t, "app.example.com", res.echo.Host)
		require.Equal(t, 404, do(t, app, "GET", "https://app.example.com/", http.Header{"Host": {"unknown.test"}}).status)
		require.Equal(t, 404, do(t, app, "GET", "https://app.example.com/", http.Header{"Host": {"own.wild.example.com"}}).status)
		wild := client(ca, secure, "x.wild.example.com", true)
		require.Equal(t, "b", do(t, wild, "GET", "https://x.wild.example.com/", nil).echo.Name)
		require.Equal(t, "b", do(t, wild, "GET", "https://x.wild.example.com/", http.Header{"Host": {"y.wild.example.com:8443"}}).echo.Name)
		require.Equal(t, 421, do(t, wild, "GET", "https://x.wild.example.com/", http.Header{"Host": {"own.wild.example.com"}}).status)
	})

	t.Run("matches", func(t *testing.T) {
		require.Equal(t, "b", get("/exact").echo.Name)
		require.Equal(t, "a", get("/exact/more").echo.Name)
		require.Equal(t, "b", get("/api/v2/users/a-b/keys/K1").echo.Name)
		require.Equal(t, "a", get("/api/v2/users/a-b/keys/").echo.Name)
		require.Equal(t, "a", get("/match").echo.Name)
		require.Equal(t, "a", get("/matched?v=1").echo.Name)
		require.Equal(t, "b", get("/match/x?v=12").echo.Name)
		require.Equal(t, "b", do(t, app, "DELETE", "https://app.example.com/match", nil).echo.Name)
		require.Equal(t, "b", do(t, app, "GET", "https://app.example.com/match", http.Header{"X-Env": {"canary"}}).echo.Name)
	})

	t.Run("the path reaches the backend as sent", func(t *testing.T) {
		for _, path := range []string{"/bucket/a%2Fb", "/bucket//key", "/bucket/./../key", "/bucket/%61dmin?x=%2F"} {
			require.Equal(t, path, get(path).echo.URI)
		}
	})

	t.Run("rewrites", func(t *testing.T) {
		for path, want := range map[string]string{
			"/strip": "/", "/strip/": "/", "/strip/a/b?q=1": "/a/b?q=1",
			"/old": "/new", "/old/a": "/new/a",
		} {
			require.Equal(t, want, get(path).echo.URI, path)
		}
	})

	t.Run("redirects", func(t *testing.T) {
		c := client(ca, plain, "", false)
		for path, want := range map[string]string{
			"/a?b=1": "https://app.example.com/a?b=1", "/prefix/a": "https://app.example.com/other/a",
		} {
			res := do(t, c, "GET", "http://app.example.com"+path, nil)
			require.Equal(t, 301, res.status)
			require.Equal(t, want, res.header.Get("Location"))
		}
	})

	t.Run("headers", func(t *testing.T) {
		res := do(t, app, "GET", "https://app.example.com/headers", http.Header{"X-Drop": {"1"}})
		require.Equal(t, "100% %DOWNSTREAM_REMOTE_ADDRESS%", res.echo.Headers.Get("X-Percent"))
		require.Empty(t, res.echo.Headers.Get("X-Drop"))
		require.Equal(t, "set.internal", res.echo.Host)
		require.Equal(t, "yes", res.header.Get("X-Out"))
		require.Equal(t, "https", res.echo.Headers.Get("X-Forwarded-Proto"))
		// The last hop is the address that Envoy saw. For a loopback client that
		// is an address of its own host.
		seen := res.echo.Headers.Get("X-Forwarded-For")
		require.NotEmpty(t, seen)
		res = do(t, app, "GET", "https://app.example.com/", http.Header{"X-Forwarded-For": {"203.0.113.9"}})
		require.Equal(t, "203.0.113.9,"+seen, res.echo.Headers.Get("X-Forwarded-For"))
	})

	t.Run("underscores", func(t *testing.T) {
		h1 := client(ca, secure, "app.example.com", false)
		require.Equal(t, 400, do(t, h1, "GET", "https://app.example.com/", http.Header{"X_a": {"1"}}).status)
	})

	t.Run("CORS preflight", func(t *testing.T) {
		res := do(t, app, "OPTIONS", "https://app.example.com/cors", http.Header{
			"Origin": {"https://a.example.com"}, "Access-Control-Request-Method": {"PUT"},
		})
		require.Equal(t, 200, res.status)
		require.Equal(t, "https://a.example.com", res.header.Get("Access-Control-Allow-Origin"))
		require.Equal(t, "PUT,GET", res.header.Get("Access-Control-Allow-Methods"))
		require.Equal(t, "true", res.header.Get("Access-Control-Allow-Credentials"))
		require.Equal(t, "60", res.header.Get("Access-Control-Max-Age"))
	})

	t.Run("status of backends", func(t *testing.T) {
		require.Equal(t, 503, get("/no-endpoints").status)
		require.Equal(t, 200, get("/tls-good").status)
		require.Equal(t, 503, get("/tls-bad").status)
		seen := map[int]bool{}
		for range 50 {
			seen[get("/partial").status] = true
		}
		require.Equal(t, map[int]bool{200: true, 500: true}, seen)
	})

	t.Run("upgrades", func(t *testing.T) {
		for _, protocol := range []string{"websocket", "spdy/3.1"} {
			pool := x509.NewCertPool()
			pool.AddCert(ca.cert)
			conn, err := tls.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", secure), &tls.Config{RootCAs: pool, ServerName: "app.example.com"})
			require.NoError(t, err)
			defer conn.Close()
			require.NoError(t, conn.SetDeadline(time.Now().Add(10*time.Second)))
			fmt.Fprintf(conn, "POST /exec HTTP/1.1\r\nHost: app.example.com\r\nConnection: Upgrade\r\nUpgrade: %s\r\n\r\n", protocol)
			r := bufio.NewReader(conn)
			res, err := http.ReadResponse(r, nil)
			require.NoError(t, err)
			require.Equal(t, 101, res.StatusCode, protocol)
			_, err = conn.Write([]byte("ping\n"))
			require.NoError(t, err)
			line, err := r.ReadString('\n')
			require.NoError(t, err)
			require.Equal(t, "ping\n", line)
		}
	})

	t.Run("1 GiB up and down", func(t *testing.T) {
		sum := sha256.New()
		req, err := http.NewRequest(http.MethodPut, "https://app.example.com/upload", io.TeeReader(io.LimitReader(pattern{}, gib), sum))
		require.NoError(t, err)
		req.ContentLength = gib
		res, err := app.Do(req)
		require.NoError(t, err)
		body, err := io.ReadAll(res.Body)
		res.Body.Close()
		require.NoError(t, err)
		require.Equal(t, fmt.Sprintf("%d %x", gib, sum.Sum(nil)), string(body))

		res, err = app.Get("https://app.example.com/download")
		require.NoError(t, err)
		n, err := io.Copy(io.Discard, res.Body)
		res.Body.Close()
		require.NoError(t, err)
		require.EqualValues(t, gib, n)
	})

	// More than the 1024 that Envoy sends to a cluster by default.
	t.Run("many requests at once", func(t *testing.T) {
		c := client(ca, secure, "app.example.com", false)
		defer c.CloseIdleConnections()
		statuses := make(chan int, 1500)
		for range cap(statuses) {
			go func() {
				res, err := c.Get("https://app.example.com/?sleep=8s")
				if err != nil {
					statuses <- 0
					return
				}
				res.Body.Close()
				statuses <- res.StatusCode
			}()
		}
		seen := map[int]int{}
		for range cap(statuses) {
			seen[<-statuses]++
		}
		require.Equal(t, map[int]int{http.StatusOK: cap(statuses)}, seen)
	})

	// Longer than the 15s that Envoy gives a request by default, over a change of
	// the endpoints, of the routes and of the names of the listener.
	t.Run("a long request outlives changes", func(t *testing.T) {
		done := make(chan error, 1)
		go func() {
			res, err := app.Get("https://app.example.com/?sleep=18s")
			if err == nil {
				res.Body.Close()
				if res.StatusCode != http.StatusOK {
					err = fmt.Errorf("status %d", res.StatusCode)
				}
			}
			done <- err
		}()
		time.Sleep(2 * time.Second)
		cfg.Clusters[0].Endpoints = append(cfg.Clusters[0].Endpoints, backendCluster(t, "a").Endpoints...)
		cfg.Listeners[1].Hosts = append(cfg.Listeners[1].Hosts, ir.VirtualHost{Hostname: "more.example.com", SecretNames: []string{"app"}})
		e.apply(cfg)
		require.NoError(t, <-done)
	})

	t.Run("a new name with a certificate of its own", func(t *testing.T) {
		cfg.Secrets = append(cfg.Secrets, ca.issue(t, "new", "new.example.com"))
		cfg.Clusters = append(cfg.Clusters, backendCluster(t, "new"))
		cfg.Listeners[1].Hosts = append(cfg.Listeners[1].Hosts, ir.VirtualHost{
			Hostname: "new.example.com", SecretNames: []string{"new"}, Routes: []ir.Route{prefixRoute("n", "/", "new")},
		})
		e.apply(cfg)
		c := client(ca, secure, "new.example.com", true)
		require.EventuallyWithT(t, func(collect *assert.CollectT) {
			res, err := c.Get("https://new.example.com/")
			if assert.NoError(collect, err) {
				res.Body.Close()
				assert.Equal(collect, http.StatusOK, res.StatusCode)
			}
		}, 30*time.Second, 200*time.Millisecond)
		require.Equal(t, "new", do(t, c, "GET", "https://new.example.com/", nil).echo.Name)
	})

	e.mu.Lock()
	defer e.mu.Unlock()
	require.Empty(t, e.refused)
}
