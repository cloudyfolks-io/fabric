package translate

import (
	"errors"
	"net/netip"
	"regexp/syntax"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	gwv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/cloudyfolks-io/fabric/pkg/gateway/ir"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
)

// InvalidCluster takes the share of a rule that goes to backends which are not valid. It has no
// endpoints.
const InvalidCluster = "invalid-backend"

// compiled is an HTTPRoute without what depends on the listener.
type compiled struct {
	object *gwv1.HTTPRoute
	// routes has one entry for each match of each rule.
	routes      []ir.Route
	unsupported *netapi.Refusal // of the first rule that is refused
	allRefused  bool
	unresolved  *netapi.Refusal // of the first backend that is refused
	backends    []BackendKey
}

func (t *translation) compile(object *gwv1.HTTPRoute) *compiled {
	c := &compiled{object: object}
	rules := object.Spec.Rules
	if len(rules) == 0 {
		rules = []gwv1.HTTPRouteRule{{}}
	}
	refused := 0
	for i, rule := range rules {
		matches := rule.Matches
		if len(matches) == 0 {
			matches = []gwv1.HTTPRouteMatch{{}}
		}
		filters, err := filtersOf(rule)
		var timeouts ir.Timeouts
		if err == nil {
			timeouts, err = timeoutsOf(rule.Timeouts)
		}
		var routes []ir.Route
		for j, m := range matches {
			match, matchErr := matchOf(m)
			if matchErr != nil {
				// Without its expression nothing tells which requests are meant.
				err = matchErr
				continue
			}
			f, filterErr := atMatch(filters, match)
			if filterErr != nil {
				err = filterErr
			}
			routes = append(routes, ir.Route{
				Name:     object.Namespace + "/" + object.Name + "/" + strconv.Itoa(i) + "/" + strconv.Itoa(j),
				Match:    match,
				Filters:  f,
				Timeouts: timeouts,
			})
		}
		var backends []ir.WeightedCluster
		if err == nil && filters.Redirect == nil {
			backends = t.ruleBackends(c, rule)
		}
		for k := range routes {
			switch {
			case err != nil:
				// A route that has its match stays and fails, so that no other route takes its requests.
				routes[k].Filters, routes[k].Timeouts, routes[k].DirectStatus = ir.Filters{}, ir.Timeouts{}, 500
			case filters.Redirect == nil && !slices.ContainsFunc(backends, valid):
				routes[k].DirectStatus = 500
			default:
				routes[k].Backends = backends
			}
		}
		if err != nil {
			refused++
			if c.unsupported == nil {
				c.unsupported = asRefusal(err)
			}
		}
		c.routes = append(c.routes, routes...)
	}
	c.allRefused = refused == len(rules)
	return c
}

func valid(b ir.WeightedCluster) bool { return b.Cluster != InvalidCluster }

func unsupported(message string) error {
	return refuse(gwv1.RouteReasonUnsupportedValue, message)
}

func incompatible(message string) error {
	return refuse(gwv1.RouteReasonIncompatibleFilters, message)
}

func asRefusal(err error) *netapi.Refusal {
	if r, ok := errors.AsType[*netapi.Refusal](err); ok {
		return r
	}
	return refuse(gwv1.RouteReasonUnsupportedValue, err.Error())
}

func matchOf(m gwv1.HTTPRouteMatch) (ir.Match, error) {
	out := ir.Match{Method: string(deref(m.Method, ""))}
	kind, value := gwv1.PathMatchPathPrefix, "/"
	if m.Path != nil {
		kind, value = deref(m.Path.Type, kind), deref(m.Path.Value, value)
	}
	switch kind {
	case gwv1.PathMatchExact:
		out.PathExact = value
	case gwv1.PathMatchPathPrefix:
		if out.PathPrefix = strings.TrimRight(value, "/"); out.PathPrefix == "" {
			out.PathPrefix = "/"
		}
	case gwv1.PathMatchRegularExpression:
		if err := checkRegex(value); err != nil {
			return out, err
		}
		out.PathRegex = value
	default:
		return out, unsupported("unknown path match " + string(kind))
	}
	seen := map[string]bool{}
	for _, h := range m.Headers {
		// Only the first entry for a header counts.
		if name := strings.ToLower(string(h.Name)); !seen[name] {
			seen[name] = true
			v, err := valueMatch(string(h.Name), h.Value, string(deref(h.Type, gwv1.HeaderMatchExact)))
			if err != nil {
				return out, err
			}
			out.Headers = append(out.Headers, v)
		}
	}
	seen = map[string]bool{}
	for _, q := range m.QueryParams {
		if name := string(q.Name); !seen[name] {
			seen[name] = true
			v, err := valueMatch(name, q.Value, string(deref(q.Type, gwv1.QueryParamMatchExact)))
			if err != nil {
				return out, err
			}
			out.QueryParams = append(out.QueryParams, v)
		}
	}
	return out, nil
}

func valueMatch(name, value, kind string) (ir.ValueMatch, error) {
	out := ir.ValueMatch{Name: name, Value: value}
	switch kind {
	case "Exact":
		return out, nil
	case "RegularExpression":
		out.Regex = true
		return out, checkRegex(value)
	}
	return out, unsupported("unknown match type " + kind)
}

const (
	// maxInstructions bounds the program of an expression as Go counts it. It keeps one
	// expression cheap to compile and to run.
	maxInstructions = 1000
	// maxProgramSize bounds the program as RE2 counts it, which the bootstrap of Envoy limits
	// with re2.max_program_size.error_level.
	maxProgramSize = 50000
)

// checkRegex keeps what Envoy does not take out of the configuration.
func checkRegex(expression string) error {
	parsed, err := syntax.Parse(expression, syntax.Perl)
	if err != nil {
		return unsupported(err.Error())
	}
	if unicodeEscape(expression) {
		return unsupported("Envoy matches bytes: \\p, \\P and escapes above \\xFF are not supported")
	}
	program, err := syntax.Compile(parsed.Simplify())
	if err != nil {
		return unsupported(err.Error())
	}
	if len(program.Inst) > maxInstructions || programSize(program) > maxProgramSize {
		return unsupported("the regular expression is too large")
	}
	return nil
}

// unicodeEscape finds what Go reads and Envoy refuses: it reads bytes, so it has no character
// above 0xFF, and it knows less names of Unicode classes. The expression is one that Go takes.
func unicodeEscape(expression string) bool {
	for i := 0; i+1 < len(expression); i++ {
		if expression[i] != '\\' {
			continue
		}
		i++
		digits, base := "", 8
		switch c := expression[i]; {
		case c == 'p' || c == 'P':
			return true
		case c == 'x' && strings.HasPrefix(expression[i+1:], "{"):
			digits, _, _ = strings.Cut(expression[i+2:], "}")
			base = 16
		case c >= '0' && c <= '7':
			end := i + 1
			for end < len(expression) && end < i+3 && expression[end] >= '0' && expression[end] <= '7' {
				end++
			}
			digits = expression[i:end]
		}
		if digits != "" {
			if _, err := strconv.ParseUint(digits, base, 8); err != nil {
				return true
			}
		}
	}
	return false
}

// programSize is more than RE2 counts for the program: a class costs RE2 about an instruction
// for each byte of the characters that bound its ranges, where Go has one instruction.
func programSize(program *syntax.Prog) int {
	size := 0
	for _, instruction := range program.Inst {
		switch instruction.Op {
		case syntax.InstRune, syntax.InstRune1:
			bytes := 0
			for _, r := range instruction.Rune {
				bytes += max(utf8.RuneLen(r), 1)
			}
			if len(instruction.Rune) > 1 {
				bytes *= 2
			}
			size += bytes
		case syntax.InstRuneAny, syntax.InstRuneAnyNotNL:
			size += 4
		default:
			size++
		}
	}
	return size
}

func filtersOf(rule gwv1.HTTPRouteRule) (ir.Filters, error) {
	var out ir.Filters
	for _, b := range rule.BackendRefs {
		if len(b.Filters) > 0 {
			return out, unsupported("filters of a backendRef are not supported")
		}
	}
	seen := map[gwv1.HTTPRouteFilterType]bool{}
	for _, f := range rule.Filters {
		if seen[f.Type] {
			return out, incompatible("the filter " + string(f.Type) + " is repeated")
		}
		seen[f.Type] = true
		var err error
		switch {
		case f.Type == gwv1.HTTPRouteFilterRequestHeaderModifier && f.RequestHeaderModifier != nil:
			out.RequestHeaders, err = headerChanges(f.RequestHeaderModifier)
		case f.Type == gwv1.HTTPRouteFilterResponseHeaderModifier && f.ResponseHeaderModifier != nil:
			out.ResponseHeaders, err = headerChanges(f.ResponseHeaderModifier)
		case f.Type == gwv1.HTTPRouteFilterRequestRedirect && f.RequestRedirect != nil:
			out.Redirect = redirectOf(f.RequestRedirect)
		case f.Type == gwv1.HTTPRouteFilterURLRewrite && f.URLRewrite != nil:
			out.Rewrite = &ir.Rewrite{Hostname: string(deref(f.URLRewrite.Hostname, "")), Path: pathModifier(f.URLRewrite.Path)}
		case f.Type == gwv1.HTTPRouteFilterCORS && f.CORS != nil:
			out.CORS = corsOf(f.CORS)
		default:
			err = unsupported("the filter " + string(f.Type) + " is not supported")
		}
		if err != nil {
			return ir.Filters{}, err
		}
	}
	if slices.ContainsFunc(filterStrings(out), func(v string) bool { return strings.ContainsAny(v, "\r\n\x00") }) {
		return ir.Filters{}, unsupported("a filter value holds a line break or a NUL")
	}
	if out.Redirect != nil && (out.Rewrite != nil || len(rule.BackendRefs) > 0) {
		return ir.Filters{}, incompatible("a redirect takes no rewrite and no backends")
	}
	return out, nil
}

// filterStrings are the free text of the filters that goes to Envoy.
func filterStrings(f ir.Filters) []string {
	var out []string
	for _, h := range []*ir.HeaderChanges{f.RequestHeaders, f.ResponseHeaders} {
		if h == nil {
			continue
		}
		out = append(out, h.Remove...)
		for _, header := range slices.Concat(h.Set, h.Add) {
			out = append(out, header.Name, header.Value)
		}
	}
	if r := f.Redirect; r != nil && r.Path != nil {
		out = append(out, r.Path.Value)
	}
	if r := f.Rewrite; r != nil && r.Path != nil {
		out = append(out, r.Path.Value)
	}
	if c := f.CORS; c != nil {
		out = slices.Concat(out, c.AllowOrigins, c.AllowMethods, c.AllowHeaders, c.ExposeHeaders)
	}
	return out
}

func headerChanges(f *gwv1.HTTPHeaderFilter) (*ir.HeaderChanges, error) {
	out := &ir.HeaderChanges{Remove: f.Remove}
	names := slices.Clone(f.Remove)
	list := func(headers []gwv1.HTTPHeader) []ir.Header {
		var l []ir.Header
		for _, h := range headers {
			names = append(names, string(h.Name))
			l = append(l, ir.Header{Name: string(h.Name), Value: h.Value})
		}
		return l
	}
	out.Set, out.Add = list(f.Set), list(f.Add)
	// Envoy refuses the whole configuration for these.
	if slices.Contains(f.Remove, "") {
		return nil, unsupported("a removed header has no name")
	}
	if slices.ContainsFunc(names, func(n string) bool { return strings.EqualFold(n, "host") || strings.HasPrefix(n, ":") }) {
		return nil, unsupported("the Host header is changed with URLRewrite")
	}
	return out, nil
}

func pathModifier(p *gwv1.HTTPPathModifier) *ir.PathModifier {
	if p == nil {
		return nil
	}
	if p.Type == gwv1.FullPathHTTPPathModifier {
		return &ir.PathModifier{Full: true, Value: deref(p.ReplaceFullPath, "")}
	}
	return &ir.PathModifier{Value: deref(p.ReplacePrefixMatch, "")}
}

func redirectOf(f *gwv1.HTTPRequestRedirectFilter) *ir.Redirect {
	return &ir.Redirect{
		Scheme:   deref(f.Scheme, ""),
		Hostname: string(deref(f.Hostname, "")),
		Path:     pathModifier(f.Path),
		Port:     deref(f.Port, 0),
		Status:   deref(f.StatusCode, 302),
	}
}

// atMatch puts the matched prefix into the path modifiers.
func atMatch(f ir.Filters, m ir.Match) (ir.Filters, error) {
	at := func(p *ir.PathModifier) (*ir.PathModifier, error) {
		if p == nil || p.Full {
			return p, nil
		}
		if m.PathPrefix == "" {
			return nil, unsupported("ReplacePrefixMatch needs a PathPrefix match")
		}
		out := *p
		out.Prefix = m.PathPrefix
		return &out, nil
	}
	var err error
	if f.Redirect != nil {
		r := *f.Redirect
		if r.Path, err = at(r.Path); err != nil {
			return f, err
		}
		f.Redirect = &r
	}
	if f.Rewrite != nil {
		r := *f.Rewrite
		if r.Path, err = at(r.Path); err != nil {
			return f, err
		}
		f.Rewrite = &r
	}
	return f, nil
}

// atListener fills the scheme and the port of a redirect: Envoy listens on other ports than the
// Gateway, so it cannot know them.
func atListener(r ir.Route, l *listener) ir.Route {
	if r.Filters.Redirect == nil {
		return r
	}
	redirect := *r.Filters.Redirect
	if redirect.Port == 0 {
		switch redirect.Scheme {
		case "http":
			redirect.Port = 80
		case "https":
			redirect.Port = 443
		default:
			redirect.Port = l.Port
		}
	}
	if redirect.Scheme == "" {
		redirect.Scheme = strings.ToLower(string(l.Protocol))
	}
	r.Filters.Redirect = &redirect
	return r
}

func corsOf(f *gwv1.HTTPCORSFilter) *ir.CORS {
	maxAge := f.MaxAge
	if maxAge == 0 {
		maxAge = 5
	}
	return &ir.CORS{
		AllowOrigins:     stringsOf(f.AllowOrigins),
		AllowMethods:     stringsOf(f.AllowMethods),
		AllowHeaders:     stringsOf(f.AllowHeaders),
		ExposeHeaders:    stringsOf(f.ExposeHeaders),
		AllowCredentials: deref(f.AllowCredentials, false),
		MaxAge:           time.Duration(maxAge) * time.Second,
	}
}

func stringsOf[T ~string](in []T) []string {
	var out []string
	for _, v := range in {
		out = append(out, string(v))
	}
	return out
}

func timeoutsOf(t *gwv1.HTTPRouteTimeouts) (ir.Timeouts, error) {
	var out ir.Timeouts
	if t == nil {
		return out, nil
	}
	for _, f := range []struct {
		in  *gwv1.Duration
		out *time.Duration
	}{{t.Request, &out.Request}, {t.BackendRequest, &out.BackendRequest}} {
		if f.in == nil {
			continue
		}
		d, err := time.ParseDuration(string(*f.in))
		if err != nil {
			return out, unsupported(err.Error())
		}
		*f.out = d
	}
	return out, nil
}

func (t *translation) ruleBackends(c *compiled, rule gwv1.HTTPRouteRule) []ir.WeightedCluster {
	var out []ir.WeightedCluster
	var invalid uint32
	for _, ref := range rule.BackendRefs {
		weight := uint32(max(deref(ref.Weight, 1), 0)) //nolint:gosec // not negative
		key, refusal := t.backend(c.object.Namespace, ref.BackendObjectReference)
		var cluster ir.Cluster
		if refusal == nil {
			cluster, refusal = t.cluster(c, key)
		}
		switch {
		case refusal != nil:
			if c.unresolved == nil {
				c.unresolved = refusal
			}
			invalid += weight
		case weight > 0:
			t.clusters[cluster.Name] = cluster
			out = append(out, ir.WeightedCluster{Cluster: cluster.Name, Weight: weight})
		}
	}
	if invalid > 0 && len(out) > 0 {
		t.clusters[InvalidCluster] = ir.Cluster{Name: InvalidCluster}
		out = append(out, ir.WeightedCluster{Cluster: InvalidCluster, Weight: invalid})
	}
	return out
}

// backend says which port of which Service a backendRef of a route in the namespace names.
func (t *translation) backend(namespace string, ref gwv1.BackendObjectReference) (BackendKey, *netapi.Refusal) {
	if deref(ref.Group, "") != "" || deref(ref.Kind, "Service") != "Service" {
		return BackendKey{}, refuse(gwv1.RouteReasonInvalidKind, "a backend is a Service")
	}
	name := types.NamespacedName{Namespace: string(deref(ref.Namespace, gwv1.Namespace(namespace))), Name: string(ref.Name)}
	// Before the lookup: without a grant nobody learns whether the Service exists.
	if name.Namespace != namespace && !t.granted(kindHTTPRoute, namespace, "Service", name) {
		return BackendKey{}, refuse(gwv1.RouteReasonRefNotPermitted, "no ReferenceGrant allows the Service "+name.String())
	}
	i, ok := t.services[name]
	if !ok {
		return BackendKey{}, refuse(gwv1.RouteReasonBackendNotFound, "no Service "+name.String())
	}
	port := deref(ref.Port, 0)
	if !slices.ContainsFunc(t.in.Services[i].Spec.Ports, func(p corev1.ServicePort) bool {
		return p.Port == port && (p.Protocol == "" || p.Protocol == corev1.ProtocolTCP)
	}) {
		return BackendKey{}, refuse(gwv1.RouteReasonBackendNotFound, "the Service "+name.String()+" has no TCP port "+strconv.Itoa(int(port)))
	}
	return BackendKey{Namespace: name.Namespace, Service: name.Name, Port: port}, nil
}

// cluster asks the resolver. The key is wanted also when the resolver refuses it, so that it can
// make it reachable.
func (t *translation) cluster(c *compiled, key BackendKey) (ir.Cluster, *netapi.Refusal) {
	c.backends = append(c.backends, key)
	backends, refusal := t.in.Endpoints(key)
	if refusal != nil {
		return ir.Cluster{}, refusal
	}
	endpoints := slices.Clone(backends.Addresses)
	slices.SortFunc(endpoints, func(a, b netip.AddrPort) int { return a.Compare(b) })
	return ir.Cluster{Name: key.Namespace + "/" + key.Service + "/" + strconv.Itoa(int(key.Port)), VPC: backends.VPC, Endpoints: endpoints}, nil
}
