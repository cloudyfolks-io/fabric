// Package ir is what translate gives to xds: plain values, no Kubernetes and no Envoy types.
package ir

import (
	"net/netip"
	"time"

	"k8s.io/apimachinery/pkg/types"
)

type Config struct {
	Listeners []Listener
	Clusters  []Cluster
	Secrets   []Secret
}

type Listener struct {
	Gateway types.NamespacedName
	Port    int32 // port of the Gateway
	Bind    int32 // port in Envoy
	TLS     bool
	Hosts   []VirtualHost
}

type VirtualHost struct {
	Hostname    string // "" means any
	SecretNames []string
	Routes      []Route
}

type Route struct {
	Name         string
	Match        Match
	Filters      Filters
	Timeouts     Timeouts
	Backends     []WeightedCluster
	DirectStatus int // 0: forward
	Policy       *Policy
}

type Match struct {
	PathExact   string
	PathPrefix  string
	PathRegex   string
	Headers     []ValueMatch
	QueryParams []ValueMatch
	Method      string
}

type ValueMatch struct {
	Name  string
	Value string
	Regex bool
}

type Filters struct {
	RequestHeaders  *HeaderChanges
	ResponseHeaders *HeaderChanges
	Redirect        *Redirect
	Rewrite         *Rewrite
	CORS            *CORS
}

type Header struct{ Name, Value string }

type HeaderChanges struct {
	Set    []Header
	Add    []Header
	Remove []string
}

type Redirect struct {
	Scheme, Hostname string
	Path             *PathModifier
	Port             int32
	Status           int
}

type Rewrite struct {
	Hostname string
	Path     *PathModifier
}

// PathModifier replaces the whole path or the matched prefix.
type PathModifier struct {
	Full   bool
	Prefix string // the matched prefix, when not Full
	Value  string
}

type CORS struct {
	AllowOrigins, AllowMethods, AllowHeaders, ExposeHeaders []string
	AllowCredentials                                        bool
	MaxAge                                                  time.Duration
}

// Timeouts of a route. Zero means none.
type Timeouts struct {
	Request        time.Duration
	BackendRequest time.Duration
}

type WeightedCluster struct {
	Cluster string
	Weight  uint32
}

// Policy is what a RoutePolicy adds to a route.
type Policy struct {
	RequestsPerSecond  uint32 // 0: no limit
	Burst              uint32
	AllowedSourceCIDRs []netip.Prefix
	DeniedPathRegexes  []string
}

type Cluster struct {
	Name string
	// VPC is the router of the backends. Envoy connects to them from its own address for
	// this VPC. Empty: from its pod address.
	VPC       string
	Endpoints []netip.AddrPort
	TLS       *UpstreamTLS
}

type UpstreamTLS struct {
	ServerName string
	CA         []byte
}

type Secret struct {
	Name      string
	Cert, Key []byte
}
