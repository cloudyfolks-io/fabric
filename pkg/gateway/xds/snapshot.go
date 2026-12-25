// Package xds turns the configuration into what Envoy reads.
package xds

import (
	"bytes"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"time"

	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	listenerv3 "github.com/envoyproxy/go-control-plane/envoy/config/listener/v3"
	routev3 "github.com/envoyproxy/go-control-plane/envoy/config/route/v3"
	corsv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/http/cors/v3"
	routerv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/http/router/v3"
	tlsinspectorv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/listener/tls_inspector/v3"
	hcmv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/network/http_connection_manager/v3"
	tlsv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/transport_sockets/tls/v3"
	"github.com/envoyproxy/go-control-plane/pkg/cache/types"
	cachev3 "github.com/envoyproxy/go-control-plane/pkg/cache/v3"
	resourcev3 "github.com/envoyproxy/go-control-plane/pkg/resource/v3"
	"github.com/envoyproxy/go-control-plane/pkg/wellknown"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/cloudyfolks-io/fabric/pkg/gateway/ir"
)

// The limits of a proxy at the edge.
const (
	bufferLimit          = 32 << 10
	streamWindow         = 64 << 10
	connectionWindow     = 1 << 20
	maxStreams           = 100
	maxRequestHeaders    = 100
	maxRequestHeadersKiB = 60
	requestHeadersWait   = time.Minute
	connectionIdle       = time.Hour
	streamIdle           = 2 * time.Hour
)

// The cipher suites of TLS 1.2. Those of TLS 1.3 cannot be chosen.
var cipherSuites = []string{
	"ECDHE-ECDSA-AES128-GCM-SHA256",
	"ECDHE-RSA-AES128-GCM-SHA256",
	"ECDHE-ECDSA-AES256-GCM-SHA384",
	"ECDHE-RSA-AES256-GCM-SHA384",
	"ECDHE-ECDSA-CHACHA20-POLY1305",
	"ECDHE-RSA-CHACHA20-POLY1305",
}

// What RoutePolicy adds is set by policy.go. A route with a policy answers 500 until then.
var (
	// policyHTTPFilters run before the router in every connection manager.
	policyHTTPFilters []*hcmv3.HttpFilter
	applyPolicy       func(*routev3.Route, *ir.Policy) error
)

// Snapshot is pure. It is what one Envoy pod reads: sources is its address for each VPC,
// which the clusters of that VPC bind to. A cluster of a VPC without a source gets no
// endpoints.
func Snapshot(cfg ir.Config, version string, sources map[string]netip.Addr) (*cachev3.Snapshot, error) {
	secrets := make(map[string]ir.Secret, len(cfg.Secrets))
	for _, s := range cfg.Secrets {
		secrets[s.Name] = s
	}

	var listeners, routes, clusters, endpoints, sds []types.Resource
	named := map[string]bool{}
	bound := map[int32]bool{}
	for _, l := range cfg.Listeners {
		if bound[l.Bind] {
			return nil, fmt.Errorf("two listeners bind port %d", l.Bind)
		}
		bound[l.Bind] = true
		listener, configs, used, err := translateListener(l, secrets)
		if err != nil {
			return nil, fmt.Errorf("listener %s/%d: %w", l.Gateway, l.Port, err)
		}
		if listener == nil {
			continue
		}
		listeners = append(listeners, listener)
		for _, name := range used {
			named[name] = true
		}
		for _, rc := range configs {
			routes = append(routes, rc)
		}
	}
	for _, c := range cfg.Clusters {
		cluster, assignment, err := translateCluster(c, sources)
		if err != nil {
			return nil, fmt.Errorf("cluster %s: %w", c.Name, err)
		}
		clusters = append(clusters, cluster)
		endpoints = append(endpoints, assignment)
	}
	// The server of an ADS answers for a type only when Envoy asks for all of its
	// resources, and Envoy asks only for the secrets that a listener names.
	for _, s := range cfg.Secrets {
		if named[s.Name] {
			sds = append(sds, translateSecret(s))
		}
	}

	for _, resources := range [][]types.Resource{listeners, routes, clusters, endpoints, sds} {
		for _, r := range resources {
			if v, ok := r.(interface{ ValidateAll() error }); ok {
				if err := v.ValidateAll(); err != nil {
					return nil, fmt.Errorf("%s: %w", cachev3.GetResourceName(r), err)
				}
			}
		}
	}

	return cachev3.NewSnapshot(version, map[resourcev3.Type][]types.Resource{
		resourcev3.ListenerType: listeners,
		resourcev3.RouteType:    routes,
		resourcev3.ClusterType:  clusters,
		resourcev3.EndpointType: endpoints,
		resourcev3.SecretType:   sds,
	})
}

// certGroup is the virtual hosts of one listener that show the same certificates.
// They share a route configuration: a client may send any of their names on one connection.
type certGroup struct {
	secrets []string
	hosts   []ir.VirtualHost
}

func (g *certGroup) catchAll() bool {
	return slices.ContainsFunc(g.hosts, func(h ir.VirtualHost) bool { return h.Hostname == "" })
}

// takes tells whether a client can ask on a connection of the group for a host of another group.
func (g *certGroup) takes(host string, leaves []*x509.Certificate) bool {
	if g.catchAll() {
		return true
	}
	for _, own := range g.hosts {
		if suffix, ok := strings.CutPrefix(own.Hostname, "*"); ok && strings.HasSuffix(host, suffix) {
			return true
		}
	}
	return slices.ContainsFunc(leaves, func(c *x509.Certificate) bool { return c.VerifyHostname(host) == nil })
}

func groupByCertificate(l ir.Listener, secrets map[string]ir.Secret) ([]*certGroup, error) {
	byKey := map[string]*certGroup{}
	seen := map[string]bool{}
	for _, host := range l.Hosts {
		if seen[host.Hostname] {
			return nil, fmt.Errorf("hostname %q twice", host.Hostname)
		}
		seen[host.Hostname] = true
		var names []string
		if l.TLS {
			// Without a certificate there is no handshake to serve.
			if len(host.SecretNames) == 0 {
				continue
			}
			names = slices.Sorted(slices.Values(host.SecretNames))
			for _, name := range names {
				if _, ok := secrets[name]; !ok {
					return nil, fmt.Errorf("hostname %q: unknown secret %q", host.Hostname, name)
				}
			}
		}
		key := strings.Join(names, ",")
		if byKey[key] == nil {
			byKey[key] = &certGroup{secrets: names}
		}
		byKey[key].hosts = append(byKey[key].hosts, host)
	}
	groups := make([]*certGroup, 0, len(byKey))
	for _, g := range byKey {
		slices.SortFunc(g.hosts, func(a, b ir.VirtualHost) int { return strings.Compare(a.Hostname, b.Hostname) })
		groups = append(groups, g)
	}
	slices.SortFunc(groups, func(a, b *certGroup) int { return slices.Compare(a.secrets, b.secrets) })
	return groups, nil
}

// translateListener returns the listener, its route configurations and the
// secrets that it names. The listener is nil when it has nothing to serve.
func translateListener(l ir.Listener, secrets map[string]ir.Secret) (*listenerv3.Listener, []*routev3.RouteConfiguration, []string, error) {
	name := fmt.Sprintf("%s/%d", l.Gateway, l.Port)
	groups, err := groupByCertificate(l, secrets)
	if err != nil {
		return nil, nil, nil, err
	}
	// A plain listener without hosts answers 404.
	if !l.TLS && len(groups) == 0 {
		groups = []*certGroup{{}}
	}
	if len(groups) == 0 {
		return nil, nil, nil, nil
	}

	var chains []*listenerv3.FilterChain
	var configs []*routev3.RouteConfiguration
	var used []string
	for _, g := range groups {
		rcName := name
		if l.TLS {
			rcName += "/" + strings.Join(g.secrets, ",")
		}
		rc, err := routeConfiguration(rcName, l, g, groups, secrets)
		if err != nil {
			return nil, nil, nil, err
		}
		configs = append(configs, rc)
		used = append(used, g.secrets...)

		manager, err := connectionManager(name, rcName)
		if err != nil {
			return nil, nil, nil, err
		}
		filters := []*listenerv3.Filter{{
			Name:       wellknown.HTTPConnectionManager,
			ConfigType: &listenerv3.Filter_TypedConfig{TypedConfig: manager},
		}}
		if !l.TLS {
			chains = append(chains, &listenerv3.FilterChain{Filters: filters})
			continue
		}
		socket, err := downstreamTLS(g.secrets)
		if err != nil {
			return nil, nil, nil, err
		}
		// One chain for each name: a new name then drains no connection of another.
		for _, host := range g.hosts {
			chain := &listenerv3.FilterChain{Filters: filters, TransportSocket: socket}
			if host.Hostname != "" {
				chain.FilterChainMatch = &listenerv3.FilterChainMatch{ServerNames: []string{host.Hostname}}
			}
			chains = append(chains, chain)
		}
	}

	listener := &listenerv3.Listener{
		Name: name,
		Address: &corev3.Address{Address: &corev3.Address_SocketAddress{SocketAddress: &corev3.SocketAddress{
			Address:       "::",
			Ipv4Compat:    true,
			PortSpecifier: &corev3.SocketAddress_PortValue{PortValue: uint32(l.Bind)}, // #nosec G115 -- ValidateAll refuses what is no port
		}}},
		PerConnectionBufferLimitBytes: wrapperspb.UInt32(bufferLimit),
		FilterChains:                  chains,
	}
	if l.TLS {
		inspector, err := marshal(&tlsinspectorv3.TlsInspector{})
		if err != nil {
			return nil, nil, nil, err
		}
		listener.ListenerFilters = []*listenerv3.ListenerFilter{{
			Name:       wellknown.TlsInspector,
			ConfigType: &listenerv3.ListenerFilter_TypedConfig{TypedConfig: inspector},
		}}
	}
	return listener, configs, used, nil
}

func connectionManager(statPrefix, routeConfigName string) (*anypb.Any, error) {
	cors, err := marshal(&corsv3.Cors{})
	if err != nil {
		return nil, err
	}
	router, err := marshal(&routerv3.Router{})
	if err != nil {
		return nil, err
	}
	filters := []*hcmv3.HttpFilter{{Name: wellknown.CORS, ConfigType: &hcmv3.HttpFilter_TypedConfig{TypedConfig: cors}}}
	filters = append(filters, policyHTTPFilters...)
	filters = append(filters, &hcmv3.HttpFilter{Name: wellknown.Router, ConfigType: &hcmv3.HttpFilter_TypedConfig{TypedConfig: router}})

	return marshal(&hcmv3.HttpConnectionManager{
		StatPrefix: statPrefix,
		RouteSpecifier: &hcmv3.HttpConnectionManager_Rds{Rds: &hcmv3.Rds{
			RouteConfigName: routeConfigName,
			ConfigSource:    ads(),
		}},
		HttpFilters:      filters,
		UseRemoteAddress: wrapperspb.Bool(true),
		// Object keys may hold "//", "/./" and "%2F": the path reaches the backend as sent.
		NormalizePath:                wrapperspb.Bool(false),
		MergeSlashes:                 false,
		PathWithEscapedSlashesAction: hcmv3.HttpConnectionManager_KEEP_UNCHANGED,
		StreamIdleTimeout:            durationpb.New(streamIdle),
		RequestHeadersTimeout:        durationpb.New(requestHeadersWait),
		MaxRequestHeadersKb:          wrapperspb.UInt32(maxRequestHeadersKiB),
		CommonHttpProtocolOptions: &corev3.HttpProtocolOptions{
			IdleTimeout:                  durationpb.New(connectionIdle),
			MaxHeadersCount:              wrapperspb.UInt32(maxRequestHeaders),
			HeadersWithUnderscoresAction: corev3.HttpProtocolOptions_REJECT_REQUEST,
		},
		Http2ProtocolOptions: &corev3.Http2ProtocolOptions{
			MaxConcurrentStreams:        wrapperspb.UInt32(maxStreams),
			InitialStreamWindowSize:     wrapperspb.UInt32(streamWindow),
			InitialConnectionWindowSize: wrapperspb.UInt32(connectionWindow),
		},
		UpgradeConfigs: []*hcmv3.HttpConnectionManager_UpgradeConfig{
			{UpgradeType: "websocket"},
			{UpgradeType: "spdy/3.1"},
		},
	})
}

func downstreamTLS(secretNames []string) (*corev3.TransportSocket, error) {
	configs := make([]*tlsv3.SdsSecretConfig, len(secretNames))
	for i, name := range secretNames {
		configs[i] = &tlsv3.SdsSecretConfig{Name: name, SdsConfig: ads()}
	}
	return transportSocket(&tlsv3.DownstreamTlsContext{CommonTlsContext: &tlsv3.CommonTlsContext{
		TlsParams: &tlsv3.TlsParameters{
			TlsMinimumProtocolVersion: tlsv3.TlsParameters_TLSv1_2,
			CipherSuites:              cipherSuites,
		},
		AlpnProtocols:                  []string{"h2", "http/1.1"},
		TlsCertificateSdsSecretConfigs: configs,
	}})
}

func transportSocket(m proto.Message) (*corev3.TransportSocket, error) {
	config, err := marshal(m)
	if err != nil {
		return nil, err
	}
	return &corev3.TransportSocket{
		Name:       wellknown.TransportSocketTls,
		ConfigType: &corev3.TransportSocket_TypedConfig{TypedConfig: config},
	}, nil
}

func translateSecret(s ir.Secret) *tlsv3.Secret {
	return &tlsv3.Secret{Name: s.Name, Type: &tlsv3.Secret_TlsCertificate{TlsCertificate: &tlsv3.TlsCertificate{
		CertificateChain: inline(s.Cert),
		PrivateKey:       inline(s.Key),
	}}}
}

// leaves parses the first certificate of each secret. Envoy refuses what does not parse.
func leaves(names []string, secrets map[string]ir.Secret) []*x509.Certificate {
	var out []*x509.Certificate
	for _, name := range names {
		block, _ := pem.Decode(secrets[name].Cert)
		if block == nil {
			continue
		}
		if cert, err := x509.ParseCertificate(block.Bytes); err == nil {
			out = append(out, cert)
		}
	}
	return out
}

func inline(b []byte) *corev3.DataSource {
	return &corev3.DataSource{Specifier: &corev3.DataSource_InlineBytes{InlineBytes: bytes.Clone(b)}}
}

func ads() *corev3.ConfigSource {
	return &corev3.ConfigSource{
		ResourceApiVersion:    corev3.ApiVersion_V3,
		ConfigSourceSpecifier: &corev3.ConfigSource_Ads{Ads: &corev3.AggregatedConfigSource{}},
	}
}

// marshal is deterministic, so that Envoy sees no change where there is none.
func marshal(m proto.Message) (*anypb.Any, error) {
	out := &anypb.Any{}
	if err := anypb.MarshalFrom(out, m, proto.MarshalOptions{Deterministic: true}); err != nil {
		return nil, err
	}
	return out, nil
}
