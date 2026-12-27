package xds

// The test of this file needs ENVOY_IMAGE, as those of envoy_test.go.

import (
	"context"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/types"

	"github.com/cloudyfolks-io/fabric/pkg/gateway/ir"
)

// from sends requests from a source address to the Envoy port.
func from(source string, port int32) *http.Client {
	to := "127.0.0.1"
	if netip.MustParseAddr(source).Is6() {
		to = "::1"
	}
	dialer := &net.Dialer{LocalAddr: &net.TCPAddr{IP: net.ParseIP(source)}}
	return &http.Client{
		Timeout: 10 * time.Second,
		Transport: &http.Transport{DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, network, net.JoinHostPort(to, strconv.Itoa(int(port))))
		}},
	}
}

// An expression for the administration API of an object store, in every encoding of its name.
const deniedAdmin = `(?i)^/+(?:\.{1,2}/+)*(?:a|%61|%41)(?:d|%64|%44)(?:m|%6d|%4d)(?:i|%69|%49)(?:n|%6e|%4e)(?:$|/|%2f)`

func TestEnvoyRoutePolicy(t *testing.T) {
	e := startEnvoy(t)
	port := freePort(t)

	route := func(prefix string, p *ir.Policy) ir.Route {
		r := prefixRoute(prefix, prefix, "a")
		r.Policy = p
		return r
	}
	slow := &ir.Policy{RequestsPerSecond: 1, Burst: 3}
	redirect := route("/moved", &ir.Policy{AllowedSourceCIDRs: []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")}})
	redirect.Backends = nil
	redirect.Filters.Redirect = &ir.Redirect{Hostname: "other.test", Status: 302}
	e.apply(ir.Config{
		Listeners: []ir.Listener{{
			Gateway: types.NamespacedName{Namespace: "infra", Name: "public"}, Port: 80, Bind: port,
			Hosts: []ir.VirtualHost{{Routes: []ir.Route{
				route("/slow", slow),
				route("/slow-too", slow),
				route("/fast", &ir.Policy{RequestsPerSecond: 5, Burst: 2}),
				route("/internal", &ir.Policy{AllowedSourceCIDRs: []netip.Prefix{
					netip.MustParsePrefix("127.0.0.2/32"), netip.MustParsePrefix("::1/128"),
				}}),
				redirect,
				route("/s3", &ir.Policy{DeniedPathRegexes: []string{"^/s3/secret", "key$"}}),
				route("/", &ir.Policy{DeniedPathRegexes: []string{deniedAdmin}}),
			}}},
		}},
		Clusters: []ir.Cluster{backendCluster(t, "a")},
	})

	one, two := from("127.0.0.1", port), from("127.0.0.2", port)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		res, err := one.Get("http://app.test/")
		if assert.NoError(c, err) {
			res.Body.Close()
			assert.Equal(c, 200, res.StatusCode)
		}
	}, 30*time.Second, 200*time.Millisecond)
	status := func(c *http.Client, path string, header http.Header) int {
		t.Helper()
		return do(t, c, "GET", "http://app.test"+path, header).status
	}
	burst := func(c *http.Client, path string, n int) []int {
		t.Helper()
		var out []int
		for range n {
			out = append(out, status(c, path, nil))
		}
		return out
	}

	t.Run("429 after the burst, each source for itself", func(t *testing.T) {
		require.Equal(t, []int{200, 200, 200, 429}, burst(one, "/slow", 4))
		require.Equal(t, []int{200, 200, 200, 429}, burst(two, "/slow", 4))
		require.Equal(t, 429, status(one, "/slow", http.Header{"X-Forwarded-For": {"203.0.113.9"}}))
		require.Equal(t, 200, status(one, "/slow-too", nil))
		require.Equal(t, 200, status(one, "/", nil))
	})

	t.Run("the bucket fills at the rate, not once a second", func(t *testing.T) {
		require.Equal(t, []int{200, 200, 429}, burst(one, "/fast", 3))
		time.Sleep(300 * time.Millisecond)
		require.Equal(t, 200, status(one, "/fast", nil))
	})

	t.Run("sources", func(t *testing.T) {
		require.Equal(t, 200, status(two, "/internal", nil))
		require.Equal(t, 200, status(from("::1", port), "/internal", nil))
		require.Equal(t, 403, status(one, "/internal", nil))
		require.Equal(t, 403, status(one, "/internal", http.Header{"X-Forwarded-For": {"127.0.0.2"}}))
	})

	t.Run("a route without a backend keeps its policy", func(t *testing.T) {
		require.Equal(t, 403, status(two, "/moved", nil))
	})

	t.Run("denied paths", func(t *testing.T) {
		for _, path := range []string{
			"/admin", "/admin/user?uid=x", "/ADMIN", "/%61dmin", "/%61%64%6D%69%6E/user", "/adm%69n", "/admin%2Fuser",
			"//admin", "/./admin", "/s3/secret", "/s3/secret/more", "/s3/a/key",
		} {
			assert.Equal(t, 403, status(one, path, nil), path)
		}
		for _, path := range []string{"/administrator", "/bucket/admin", "/s3/a?name=key", "/s3/keys"} {
			assert.Equal(t, 200, status(one, path, nil), path)
		}
	})

	e.mu.Lock()
	defer e.mu.Unlock()
	require.Empty(t, e.refused)
}
