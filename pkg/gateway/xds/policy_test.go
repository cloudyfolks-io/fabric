package xds

import (
	"net/netip"
	"testing"

	routev3 "github.com/envoyproxy/go-control-plane/envoy/config/route/v3"
	localratelimitv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/http/local_ratelimit/v3"
	rbacfilterv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/http/rbac/v3"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"k8s.io/apimachinery/pkg/types"

	"github.com/cloudyfolks-io/fabric/pkg/gateway/ir"
)

func policyRoute(p *ir.Policy) ir.Route {
	r := prefixRoute("guarded", "/", "a")
	r.Policy = p
	return r
}

func perRoute[T proto.Message](t *testing.T, r *routev3.Route, filter string, into T) T {
	t.Helper()
	config, ok := r.TypedPerFilterConfig[filter]
	require.True(t, ok, "no configuration of %s", filter)
	require.NoError(t, config.UnmarshalTo(into))
	return into
}

func TestPolicyGolden(t *testing.T) {
	golden(t, "policy", snapshot(t, ir.Config{
		Listeners: []ir.Listener{{
			Gateway: types.NamespacedName{Namespace: "infra", Name: "public"}, Port: 80, Bind: 10000,
			Hosts: []ir.VirtualHost{{Routes: []ir.Route{policyRoute(&ir.Policy{
				RequestsPerSecond: 100, Burst: 200,
				AllowedSourceCIDRs: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("2001:db8::/64")},
				DeniedPathRegexes:  []string{"^/admin"},
			})}}},
		}},
		Clusters: []ir.Cluster{{Name: "a"}},
	}))
}

func TestPolicyConfiguresOnlyWhatItAsksFor(t *testing.T) {
	limited := firstRoute(t, policyRoute(&ir.Policy{RequestsPerSecond: 5, Burst: 7}))
	require.NotContains(t, limited.TypedPerFilterConfig, rbacFilter)
	limit := perRoute(t, limited, rateLimitFilter, &localratelimitv3.LocalRateLimit{})
	require.EqualValues(t, 7, limit.Descriptors[0].TokenBucket.MaxTokens)
	require.EqualValues(t, 5, limit.Descriptors[0].TokenBucket.TokensPerFill.Value)
	require.False(t, limit.AlwaysConsumeDefaultTokenBucket.Value)

	guarded := firstRoute(t, policyRoute(&ir.Policy{DeniedPathRegexes: []string{"^/admin"}}))
	require.NotContains(t, guarded.TypedPerFilterConfig, rateLimitFilter)
	rules := perRoute(t, guarded, rbacFilter, &rbacfilterv3.RBACPerRoute{}).Rbac.Rules
	require.True(t, rules.Policies[policyName].Principals[0].GetAny())

	require.Empty(t, firstRoute(t, prefixRoute("open", "/", "a")).TypedPerFilterConfig)
}

// A policy that cannot be set answers 500, and never leaves the route open.
func TestPolicyThatCannotBeSet(t *testing.T) {
	got := firstRoute(t, policyRoute(&ir.Policy{DeniedPathRegexes: []string{"("}}))
	require.EqualValues(t, 500, got.GetDirectResponse().GetStatus())
}

func TestPathExpression(t *testing.T) {
	for _, bad := range []string{
		"(", "(a{100}){10}b{100}", ")|(?:",
		// Go takes these and Envoy refuses them.
		`\x{100}`, `\x{212a}ey`, `[^\x{100}]secret`, `[a-\x{00100}]`, `\400`, `\777`, `\\\x{100}`, `\pL`, `\PL`, `\p{Letter}`,
	} {
		_, ok := PathExpression(bad)
		require.False(t, ok, bad)
	}
	for _, good := range []string{`^/admin`, `\x41`, `\x{ff}`, `\x{000041}`, `\377`, `\\x{100}`, `\\p`, `ſ`} {
		_, ok := PathExpression(good)
		require.True(t, ok, good)
	}
}
