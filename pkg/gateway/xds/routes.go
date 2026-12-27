package xds

import (
	"crypto/x509"
	"net/http"
	"regexp"
	"regexp/syntax"
	"slices"
	"strconv"
	"strings"
	"time"

	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	routev3 "github.com/envoyproxy/go-control-plane/envoy/config/route/v3"
	corsv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/http/cors/v3"
	matcherv3 "github.com/envoyproxy/go-control-plane/envoy/type/matcher/v3"
	"github.com/envoyproxy/go-control-plane/pkg/wellknown"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/cloudyfolks-io/fabric/pkg/gateway/ir"
)

// routeConfiguration holds the hosts of one group. A host of another group of the
// listener gets 421 when the client can send it on a connection of this group, so
// that it opens a new one. Envoy answers 404 to every other host.
func routeConfiguration(name string, l ir.Listener, g *certGroup, all []*certGroup, secrets map[string]ir.Secret) (*routev3.RouteConfiguration, error) {
	rc := &routev3.RouteConfiguration{
		Name:                     name,
		IgnorePortInHostMatching: true,
		ValidateClusters:         wrapperspb.Bool(false),
	}
	for _, host := range g.hosts {
		vh := &routev3.VirtualHost{Name: domain(host.Hostname), Domains: []string{domain(host.Hostname)}}
		for _, r := range host.Routes {
			route, err := translateRoute(l, r)
			if err != nil {
				return nil, err
			}
			if route != nil {
				vh.Routes = append(vh.Routes, route)
			}
		}
		rc.VirtualHosts = append(rc.VirtualHosts, vh)
	}

	var certs []*x509.Certificate
	if l.TLS {
		certs = leaves(g.secrets, secrets)
	}
	otherCatchAll := false
	var misdirected []string
	for _, other := range all {
		if other == g {
			continue
		}
		for _, host := range other.hosts {
			switch {
			case host.Hostname == "":
				otherCatchAll = true
			case g.takes(host.Hostname, certs):
				misdirected = append(misdirected, host.Hostname)
			}
		}
	}
	if otherCatchAll {
		misdirected = append(misdirected, "*")
	}
	slices.Sort(misdirected)
	for _, host := range misdirected {
		route := &routev3.Route{Match: &routev3.RouteMatch{PathSpecifier: &routev3.RouteMatch_Prefix{Prefix: "/"}}}
		direct(route, http.StatusMisdirectedRequest)
		rc.VirtualHosts = append(rc.VirtualHosts, &routev3.VirtualHost{Name: host, Domains: []string{host}, Routes: []*routev3.Route{route}})
	}
	return rc, nil
}

func domain(hostname string) string {
	if hostname == "" {
		return "*"
	}
	return hostname
}

// translateRoute never gives Envoy a route that it refuses: it would refuse the
// routes of everybody with it. Such a route answers 500. It is nil when its
// match holds an expression that is none or too large: nothing then tells which
// requests are meant.
func translateRoute(l ir.Listener, r ir.Route) (*routev3.Route, error) {
	match, ok := routeMatch(r.Match)
	if !ok {
		return nil, nil
	}
	route := &routev3.Route{Name: r.Name, Match: match}
	setHeaders(route, r.Filters)
	switch {
	case r.DirectStatus != 0:
		direct(route, r.DirectStatus)
	case r.Filters.Redirect != nil:
		route.Action = &routev3.Route_Redirect{Redirect: redirect(l, r.Filters.Redirect)}
	default:
		forward(route, r)
	}
	if err := setCORS(route, r.Filters.CORS); err != nil {
		return nil, err
	}
	failed := false
	if r.Policy != nil {
		failed = applyPolicy == nil || applyPolicy(route, r.Policy) != nil
	}
	if failed || route.ValidateAll() != nil {
		route = &routev3.Route{Name: r.Name, Match: match}
		direct(route, http.StatusInternalServerError)
	}
	return route, nil
}

func direct(route *routev3.Route, status int) {
	route.Action = &routev3.Route_DirectResponse{DirectResponse: &routev3.DirectResponseAction{Status: uint32(status)}} // #nosec G115 -- ValidateAll takes 200 to 599 only
}

// routeMatch is false when an expression of the match is not one.
func routeMatch(m ir.Match) (*routev3.RouteMatch, bool) {
	out := &routev3.RouteMatch{}
	prefix := strings.TrimRight(m.PathPrefix, "/")
	switch {
	case m.PathExact != "":
		out.PathSpecifier = &routev3.RouteMatch_Path{Path: m.PathExact}
	case m.PathRegex != "":
		if !validRegex(m.PathRegex) {
			return nil, false
		}
		out.PathSpecifier = &routev3.RouteMatch_SafeRegex{SafeRegex: &matcherv3.RegexMatcher{Regex: m.PathRegex}}
	case prefix == "":
		out.PathSpecifier = &routev3.RouteMatch_Prefix{Prefix: "/"}
	default:
		// The prefix is one of path elements: /a matches /a/b and not /ab.
		out.PathSpecifier = &routev3.RouteMatch_PathSeparatedPrefix{PathSeparatedPrefix: prefix}
	}
	if m.Method != "" {
		out.Headers = append(out.Headers, headerMatcher(":method", exact(m.Method)))
	}
	for _, h := range m.Headers {
		value, ok := valueMatcher(h)
		if !ok {
			return nil, false
		}
		out.Headers = append(out.Headers, headerMatcher(h.Name, value))
	}
	for _, q := range m.QueryParams {
		value, ok := valueMatcher(q)
		if !ok {
			return nil, false
		}
		out.QueryParameters = append(out.QueryParameters, &routev3.QueryParameterMatcher{
			Name:                         q.Name,
			QueryParameterMatchSpecifier: &routev3.QueryParameterMatcher_StringMatch{StringMatch: value},
		})
	}
	return out, out.ValidateAll() == nil
}

func headerMatcher(name string, value *matcherv3.StringMatcher) *routev3.HeaderMatcher {
	return &routev3.HeaderMatcher{Name: name, HeaderMatchSpecifier: &routev3.HeaderMatcher_StringMatch{StringMatch: value}}
}

func valueMatcher(m ir.ValueMatch) (*matcherv3.StringMatcher, bool) {
	if !m.Regex {
		return exact(m.Value), true
	}
	if !validRegex(m.Value) {
		return nil, false
	}
	return regex(m.Value), true
}

func exact(s string) *matcherv3.StringMatcher {
	return &matcherv3.StringMatcher{MatchPattern: &matcherv3.StringMatcher_Exact{Exact: s}}
}

func regex(s string) *matcherv3.StringMatcher {
	return &matcherv3.StringMatcher{MatchPattern: &matcherv3.StringMatcher_SafeRegex{SafeRegex: &matcherv3.RegexMatcher{Regex: s}}}
}

// MaxProgramSize is the re2.max_program_size.error_level that the bootstrap of
// Envoy has to set: its default of 100 refuses ordinary expressions.
const MaxProgramSize = 100000

// The size of a program as Go counts it. RE2 counts bytes where Go counts
// characters and comes out many times higher, so this stays far below MaxProgramSize.
const maxRegexSize = 1000

// The Unicode classes that the RE2 of Envoy knows. Go takes more names: long and
// lower case ones, and the scripts of a newer Unicode.
var classNames = strings.Fields(`
	Any C Cc Cf Co Cs L Ll Lm Lo Lt Lu M Mc Me Mn N Nd Nl No P Pc Pd Pe Pf Pi Po Ps S Sc Sk
	Sm So Z Zl Zp Zs Adlam Ahom Anatolian_Hieroglyphs Arabic Armenian Avestan Balinese Bamum
	Bassa_Vah Batak Bengali Bhaiksuki Bopomofo Brahmi Braille Buginese Buhid
	Canadian_Aboriginal Carian Caucasian_Albanian Chakma Cham Cherokee Chorasmian Common
	Coptic Cuneiform Cypriot Cypro_Minoan Cyrillic Deseret Devanagari Dives_Akuru Dogra
	Duployan Egyptian_Hieroglyphs Elbasan Elymaic Ethiopic Georgian Glagolitic Gothic
	Grantha Greek Gujarati Gunjala_Gondi Gurmukhi Han Hangul Hanifi_Rohingya Hanunoo Hatran
	Hebrew Hiragana Imperial_Aramaic Inherited Inscriptional_Pahlavi Inscriptional_Parthian
	Javanese Kaithi Kannada Katakana Kawi Kayah_Li Kharoshthi Khitan_Small_Script Khmer
	Khojki Khudawadi Lao Latin Lepcha Limbu Linear_A Linear_B Lisu Lycian Lydian Mahajani
	Makasar Malayalam Mandaic Manichaean Marchen Masaram_Gondi Medefaidrin Meetei_Mayek
	Mende_Kikakui Meroitic_Cursive Meroitic_Hieroglyphs Miao Modi Mongolian Mro Multani
	Myanmar Nabataean Nag_Mundari Nandinagari New_Tai_Lue Newa Nko Nushu
	Nyiakeng_Puachue_Hmong Ogham Ol_Chiki Old_Hungarian Old_Italic Old_North_Arabian
	Old_Permic Old_Persian Old_Sogdian Old_South_Arabian Old_Turkic Old_Uyghur Oriya Osage
	Osmanya Pahawh_Hmong Palmyrene Pau_Cin_Hau Phags_Pa Phoenician Psalter_Pahlavi Rejang
	Runic Samaritan Saurashtra Sharada Shavian Siddham SignWriting Sinhala Sogdian
	Sora_Sompeng Soyombo Sundanese Syloti_Nagri Syriac Tagalog Tagbanwa Tai_Le Tai_Tham
	Tai_Viet Takri Tamil Tangsa Tangut Telugu Thaana Thai Tibetan Tifinagh Tirhuta Toto
	Ugaritic Vai Vithkuqi Wancho Warang_Citi Yezidi Yi Zanabazar_Square
`)

// knownClasses tells whether RE2 knows every class of an expression that Go parsed.
func knownClasses(s string) bool {
	for {
		_, escape, found := strings.Cut(s, `\`)
		if !found || escape == "" {
			return true
		}
		s = escape[1:]
		switch escape[0] {
		case 'Q': // literal text
			_, s, _ = strings.Cut(s, `\E`)
		case 'p', 'P':
			var name string
			if braced, ok := strings.CutPrefix(s, "{"); ok {
				name, s, _ = strings.Cut(braced, "}")
			} else {
				name, s = s[:1], s[1:]
			}
			if !slices.Contains(classNames, strings.TrimPrefix(name, "^")) {
				return false
			}
		}
	}
}

// Go reads nearly the syntax of RE2, which Envoy reads.
func validRegex(s string) bool {
	parsed, err := syntax.Parse(s, syntax.Perl)
	if err != nil || !knownClasses(s) {
		return false
	}
	program, err := syntax.Compile(parsed.Simplify())
	return err == nil && len(program.Inst) <= maxRegexSize
}

func setHeaders(route *routev3.Route, f ir.Filters) {
	if h := f.RequestHeaders; h != nil {
		route.RequestHeadersToAdd = headerOptions(h)
		route.RequestHeadersToRemove = removable(h.Remove)
	}
	if h := f.ResponseHeaders; h != nil {
		route.ResponseHeadersToAdd = headerOptions(h)
		route.ResponseHeadersToRemove = removable(h.Remove)
	}
}

// Envoy takes no change of Host and of a pseudo header as a header change.
func fixedHeader(name string) bool {
	return strings.HasPrefix(name, ":") || strings.EqualFold(name, "host")
}

func removable(names []string) []string {
	return slices.DeleteFunc(slices.Clone(names), fixedHeader)
}

func headerOptions(h *ir.HeaderChanges) []*corev3.HeaderValueOption {
	var out []*corev3.HeaderValueOption
	add := func(headers []ir.Header, action corev3.HeaderValueOption_HeaderAppendAction) {
		for _, header := range headers {
			if fixedHeader(header.Name) {
				continue
			}
			out = append(out, &corev3.HeaderValueOption{
				// Envoy reads "%...%" in a value as a variable.
				Header:       &corev3.HeaderValue{Key: header.Name, Value: strings.ReplaceAll(header.Value, "%", "%%")},
				AppendAction: action,
			})
		}
	}
	add(h.Set, corev3.HeaderValueOption_OVERWRITE_IF_EXISTS_OR_ADD)
	add(h.Add, corev3.HeaderValueOption_APPEND_IF_EXISTS_OR_ADD)
	return out
}

// hostHeader is the Host that the header changes set.
func hostHeader(h *ir.HeaderChanges) string {
	if h == nil {
		return ""
	}
	for _, header := range slices.Concat(h.Set, h.Add) {
		if strings.EqualFold(header.Name, "host") {
			return header.Value
		}
	}
	return ""
}

func forward(route *routev3.Route, r ir.Route) {
	var backends []ir.WeightedCluster
	for _, b := range r.Backends {
		if b.Weight > 0 {
			backends = append(backends, b)
		}
	}
	if len(backends) == 0 {
		direct(route, http.StatusInternalServerError)
		return
	}
	// Without retries the time for the backend is the time for the request.
	timeout := r.Timeouts.Request
	if t := r.Timeouts.BackendRequest; t > 0 && (timeout == 0 || t < timeout) {
		timeout = t
	}
	action := &routev3.RouteAction{
		// Envoy ends a request after 15s when the route does not say otherwise.
		Timeout: durationpb.New(timeout),
		// A backend that does not exist is a cluster that is not published.
		ClusterNotFoundResponseCode: routev3.RouteAction_INTERNAL_SERVER_ERROR,
	}
	if len(backends) == 1 {
		action.ClusterSpecifier = &routev3.RouteAction_Cluster{Cluster: backends[0].Cluster}
	} else {
		weighted := &routev3.WeightedCluster{}
		for _, b := range backends {
			weighted.Clusters = append(weighted.Clusters, &routev3.WeightedCluster_ClusterWeight{Name: b.Cluster, Weight: wrapperspb.UInt32(b.Weight)})
		}
		action.ClusterSpecifier = &routev3.RouteAction_WeightedClusters{WeightedClusters: weighted}
	}
	host := hostHeader(r.Filters.RequestHeaders)
	if w := r.Filters.Rewrite; w != nil {
		if w.Hostname != "" {
			host = w.Hostname
		}
		if w.Path != nil {
			action.PrefixRewrite, action.RegexRewrite = rewritePath(w.Path)
		}
	}
	if host != "" {
		action.HostRewriteSpecifier = &routev3.RouteAction_HostRewriteLiteral{HostRewriteLiteral: host}
	}
	route.Action = &routev3.Route_Route{Route: action}
}

// rewritePath returns a prefix rewrite or a regular expression rewrite. A prefix
// rewrite alone would make "//x" of /a/x when /a becomes /.
func rewritePath(p *ir.PathModifier) (string, *matcherv3.RegexMatchAndSubstitute) {
	substitute := func(pattern, value string) *matcherv3.RegexMatchAndSubstitute {
		return &matcherv3.RegexMatchAndSubstitute{
			Pattern:      &matcherv3.RegexMatcher{Regex: pattern},
			Substitution: strings.ReplaceAll(value, `\`, `\\`),
		}
	}
	if p.Full {
		return "", substitute("^.*$", p.Value)
	}
	prefix, value := strings.TrimRight(p.Prefix, "/"), strings.TrimRight(p.Value, "/")
	switch {
	case prefix == "":
		return "", substitute("^/", value+"/")
	case value == "":
		return "", substitute("^"+regexp.QuoteMeta(prefix)+"/*", "/")
	default:
		return value, nil
	}
}

func redirect(l ir.Listener, r *ir.Redirect) *routev3.RedirectAction {
	out := &routev3.RedirectAction{HostRedirect: r.Hostname}
	current := "http"
	if l.TLS {
		current = "https"
	}
	scheme, port := current, r.Port
	if r.Scheme != "" {
		scheme = r.Scheme
		out.SchemeRewriteSpecifier = &routev3.RedirectAction_SchemeRedirect{SchemeRedirect: r.Scheme}
		if port == 0 {
			port = defaultPort(scheme)
		}
	}
	if port == 0 {
		port = l.Port
	}
	// Envoy keeps the port of the Host header unless told otherwise. A client of a
	// listener on a default port sends none.
	if port != defaultPort(scheme) || (l.Port != 80 && l.Port != 443) {
		out.PortRedirect = uint32(port) // #nosec G115 -- ValidateAll refuses what is no port
	}
	if p := r.Path; p != nil {
		if p.Full {
			out.PathRewriteSpecifier = &routev3.RedirectAction_PathRedirect{PathRedirect: p.Value}
		} else if prefix, expression := rewritePath(p); expression != nil {
			out.PathRewriteSpecifier = &routev3.RedirectAction_RegexRewrite{RegexRewrite: expression}
		} else {
			out.PathRewriteSpecifier = &routev3.RedirectAction_PrefixRewrite{PrefixRewrite: prefix}
		}
	}
	switch r.Status {
	case http.StatusMovedPermanently:
		out.ResponseCode = routev3.RedirectAction_MOVED_PERMANENTLY
	case http.StatusSeeOther:
		out.ResponseCode = routev3.RedirectAction_SEE_OTHER
	case http.StatusTemporaryRedirect:
		out.ResponseCode = routev3.RedirectAction_TEMPORARY_REDIRECT
	case http.StatusPermanentRedirect:
		out.ResponseCode = routev3.RedirectAction_PERMANENT_REDIRECT
	default:
		out.ResponseCode = routev3.RedirectAction_FOUND
	}
	return out
}

func defaultPort(scheme string) int32 {
	if scheme == "https" {
		return 443
	}
	return 80
}

func setCORS(route *routev3.Route, c *ir.CORS) error {
	if c == nil {
		return nil
	}
	policy := &corsv3.CorsPolicy{
		AllowMethods:     strings.Join(c.AllowMethods, ","),
		AllowHeaders:     strings.Join(c.AllowHeaders, ","),
		ExposeHeaders:    strings.Join(c.ExposeHeaders, ","),
		AllowCredentials: wrapperspb.Bool(c.AllowCredentials),
	}
	for _, origin := range c.AllowOrigins {
		if !strings.Contains(origin, "*") {
			policy.AllowOriginStringMatch = append(policy.AllowOriginStringMatch, exact(origin))
			continue
		}
		pattern := strings.ReplaceAll(regexp.QuoteMeta(origin), `\*`, ".*")
		policy.AllowOriginStringMatch = append(policy.AllowOriginStringMatch, regex(pattern))
	}
	if c.MaxAge > 0 {
		policy.MaxAge = strconv.Itoa(int(c.MaxAge / time.Second))
	}
	config, err := marshal(policy)
	if err != nil {
		return err
	}
	if route.TypedPerFilterConfig == nil {
		route.TypedPerFilterConfig = map[string]*anypb.Any{}
	}
	route.TypedPerFilterConfig[wellknown.CORS] = config
	return nil
}
