package xds

import (
	"errors"
	"regexp"
	"slices"
	"time"

	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	rbacv3 "github.com/envoyproxy/go-control-plane/envoy/config/rbac/v3"
	routev3 "github.com/envoyproxy/go-control-plane/envoy/config/route/v3"
	ratelimitv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/common/ratelimit/v3"
	localratelimitv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/http/local_ratelimit/v3"
	rbacfilterv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/http/rbac/v3"
	hcmv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/network/http_connection_manager/v3"
	matcherv3 "github.com/envoyproxy/go-control-plane/envoy/type/matcher/v3"
	typev3 "github.com/envoyproxy/go-control-plane/envoy/type/v3"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/cloudyfolks-io/fabric/pkg/gateway/ir"
)

const (
	rbacFilter      = "envoy.filters.http.rbac"
	rateLimitFilter = "envoy.filters.http.local_ratelimit"
	policyName      = "route_policy"
	// The sources that a limit remembers. The one that was quiet longest gives way, and
	// starts again with a full bucket.
	maxSources = 10000
)

// The filters are in every connection manager and do nothing until a route configures them.
// Sources that are refused consume no token.
func init() {
	for _, f := range []struct {
		name   string
		config proto.Message
	}{
		{rbacFilter, &rbacfilterv3.RBAC{}},
		{rateLimitFilter, &localratelimitv3.LocalRateLimit{StatPrefix: policyName}},
	} {
		config, err := marshal(f.config)
		if err != nil {
			panic(err)
		}
		policyHTTPFilters = append(policyHTTPFilters, &hcmv3.HttpFilter{Name: f.name, ConfigType: &hcmv3.HttpFilter_TypedConfig{TypedConfig: config}})
	}
	applyPolicy = routePolicy
}

// PathExpression returns the expression that matches a whole path when some part of the path
// matches expression, which is what Envoy is given. It is false when expression is none, too
// large, or one that Envoy does not read.
func PathExpression(expression string) (string, bool) {
	search := "(?s).*(?:" + expression + ").*"
	return search, validRegex(expression) && validRegex(search) && !refusedByEnvoy(expression)
}

// Every escape of an expression, so that an escaped backslash starts none.
var escapes = regexp.MustCompile(`(?s)\\(?:x\{0*[1-9a-fA-F][0-9a-fA-F]{2,}\}|[4-7][0-7]{2}|.)`)

// refusedByEnvoy finds what Go reads and Envoy refuses: it reads bytes, so it has no
// character above 0xFF, and it knows less names of Unicode classes. One such expression
// makes Envoy refuse all routes of the listener.
func refusedByEnvoy(expression string) bool {
	return slices.ContainsFunc(escapes.FindAllString(expression, -1), func(e string) bool {
		return len(e) > 2 || e == `\p` || e == `\P`
	})
}

func routePolicy(route *routev3.Route, p *ir.Policy) error {
	configs := map[string]proto.Message{}
	if len(p.AllowedSourceCIDRs) > 0 || len(p.DeniedPathRegexes) > 0 {
		access, err := accessControl(p)
		if err != nil {
			return err
		}
		configs[rbacFilter] = access
	}
	if p.RequestsPerSecond > 0 {
		configs[rateLimitFilter] = rateLimit(p)
	}
	for name, config := range configs {
		packed, err := marshal(config)
		if err != nil {
			return err
		}
		if route.TypedPerFilterConfig == nil {
			route.TypedPerFilterConfig = map[string]*anypb.Any{}
		}
		route.TypedPerFilterConfig[name] = packed
	}
	return nil
}

// accessControl lets through who is of an allowed source and asks for a path that is not
// denied. The source is the address that Envoy sees, never one of a header.
func accessControl(p *ir.Policy) (*rbacfilterv3.RBACPerRoute, error) {
	permission := &rbacv3.Permission{Rule: &rbacv3.Permission_Any{Any: true}}
	if len(p.DeniedPathRegexes) > 0 {
		denied := &rbacv3.Permission_Set{}
		for _, expression := range p.DeniedPathRegexes {
			search, ok := PathExpression(expression)
			if !ok {
				return nil, errors.New("a denied path expression is none or too large")
			}
			denied.Rules = append(denied.Rules, &rbacv3.Permission{Rule: &rbacv3.Permission_UrlPath{UrlPath: &matcherv3.PathMatcher{
				Rule: &matcherv3.PathMatcher_Path{Path: regex(search)},
			}}})
		}
		permission = &rbacv3.Permission{Rule: &rbacv3.Permission_NotRule{NotRule: &rbacv3.Permission{Rule: &rbacv3.Permission_OrRules{OrRules: denied}}}}
	}
	var principals []*rbacv3.Principal
	for _, prefix := range p.AllowedSourceCIDRs {
		principals = append(principals, &rbacv3.Principal{Identifier: &rbacv3.Principal_DirectRemoteIp{DirectRemoteIp: &corev3.CidrRange{
			AddressPrefix: prefix.Addr().String(),
			PrefixLen:     wrapperspb.UInt32(uint32(prefix.Bits())), // #nosec G115 -- 0 to 128
		}}})
	}
	if len(principals) == 0 {
		principals = []*rbacv3.Principal{{Identifier: &rbacv3.Principal_Any{Any: true}}}
	}
	return &rbacfilterv3.RBACPerRoute{Rbac: &rbacfilterv3.RBAC{Rules: &rbacv3.RBAC{
		Action:   rbacv3.RBAC_ALLOW,
		Policies: map[string]*rbacv3.Policy{policyName: {Permissions: []*rbacv3.Permission{permission}, Principals: principals}},
	}}}, nil
}

// rateLimit gives each source address a bucket of its own: an entry of a descriptor without a
// value stands for every value of it.
func rateLimit(p *ir.Policy) *localratelimitv3.LocalRateLimit {
	bucket := &typev3.TokenBucket{
		MaxTokens:     p.Burst,
		TokensPerFill: wrapperspb.UInt32(p.RequestsPerSecond),
		FillInterval:  durationpb.New(time.Second),
	}
	always := &corev3.RuntimeFractionalPercent{DefaultValue: &typev3.FractionalPercent{
		Numerator:   100,
		Denominator: typev3.FractionalPercent_HUNDRED,
	}}
	return &localratelimitv3.LocalRateLimit{
		StatPrefix:     policyName,
		TokenBucket:    bucket,
		FilterEnabled:  always,
		FilterEnforced: always,
		// The bucket above is one for everybody, and takes only what has no source address.
		AlwaysConsumeDefaultTokenBucket: wrapperspb.Bool(false),
		MaxDynamicDescriptors:           wrapperspb.UInt32(maxSources),
		Descriptors: []*ratelimitv3.LocalRateLimitDescriptor{{
			Entries:     []*ratelimitv3.RateLimitDescriptor_Entry{{Key: "remote_address"}},
			TokenBucket: bucket,
		}},
		RateLimits: []*routev3.RateLimit{{Actions: []*routev3.RateLimit_Action{{
			ActionSpecifier: &routev3.RateLimit_Action_RemoteAddress_{RemoteAddress: &routev3.RateLimit_Action_RemoteAddress{}},
		}}}},
	}
}
