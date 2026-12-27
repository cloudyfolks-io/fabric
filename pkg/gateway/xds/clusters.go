package xds

import (
	"net/netip"
	"slices"
	"time"

	clusterv3 "github.com/envoyproxy/go-control-plane/envoy/config/cluster/v3"
	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	endpointv3 "github.com/envoyproxy/go-control-plane/envoy/config/endpoint/v3"
	tlsv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/transport_sockets/tls/v3"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/cloudyfolks-io/fabric/pkg/gateway/ir"
)

const (
	connectTimeout = 10 * time.Second
	// The connections and requests to one cluster at a time. The default of Envoy
	// is 1024, which watches, websockets and uploads use up.
	upstreamLimit = 100000
	// The CA certificates of the Envoy image.
	systemCAs = "/etc/ssl/certs/ca-certificates.crt"
)

// translateCluster keeps the addresses apart from the cluster: Envoy then moves
// to new addresses without closing the connections to those that stay.
func translateCluster(c ir.Cluster, sources map[string]netip.Addr) (*clusterv3.Cluster, *endpointv3.ClusterLoadAssignment, error) {
	cluster := &clusterv3.Cluster{
		Name:                          c.Name,
		ClusterDiscoveryType:          &clusterv3.Cluster_Type{Type: clusterv3.Cluster_EDS},
		EdsClusterConfig:              &clusterv3.Cluster_EdsClusterConfig{EdsConfig: ads()},
		ConnectTimeout:                durationpb.New(connectTimeout),
		PerConnectionBufferLimitBytes: wrapperspb.UInt32(bufferLimit),
		CircuitBreakers: &clusterv3.CircuitBreakers{Thresholds: []*clusterv3.CircuitBreakers_Thresholds{{
			MaxConnections:     wrapperspb.UInt32(upstreamLimit),
			MaxPendingRequests: wrapperspb.UInt32(upstreamLimit),
			MaxRequests:        wrapperspb.UInt32(upstreamLimit),
		}}},
	}
	if c.TLS != nil {
		socket, err := upstreamTLS(c.TLS)
		if err != nil {
			return nil, nil, err
		}
		cluster.TransportSocket = socket
	}

	endpoints := c.Endpoints
	if c.VPC != "" {
		// Without its address for the VPC, Envoy would reach another VPC that has the
		// same ranges.
		if source, ok := sources[c.VPC]; ok {
			cluster.UpstreamBindConfig = &corev3.BindConfig{SourceAddress: &corev3.SocketAddress{
				Address:       source.String(),
				PortSpecifier: &corev3.SocketAddress_PortValue{PortValue: 0},
			}}
		} else {
			endpoints = nil
		}
	}

	addresses := slices.SortedFunc(slices.Values(endpoints), netip.AddrPort.Compare)
	locality := &endpointv3.LocalityLbEndpoints{}
	for _, a := range addresses {
		locality.LbEndpoints = append(locality.LbEndpoints, &endpointv3.LbEndpoint{
			HostIdentifier: &endpointv3.LbEndpoint_Endpoint{Endpoint: &endpointv3.Endpoint{
				Address: &corev3.Address{Address: &corev3.Address_SocketAddress{SocketAddress: &corev3.SocketAddress{
					Address:       a.Addr().String(),
					PortSpecifier: &corev3.SocketAddress_PortValue{PortValue: uint32(a.Port())},
				}}},
			}},
		})
	}
	assignment := &endpointv3.ClusterLoadAssignment{ClusterName: c.Name}
	if len(addresses) > 0 {
		assignment.Endpoints = []*endpointv3.LocalityLbEndpoints{locality}
	}
	return cluster, assignment, nil
}

// upstreamTLS verifies the certificate of the backend. An empty CA is that of the system.
func upstreamTLS(t *ir.UpstreamTLS) (*corev3.TransportSocket, error) {
	ca := &corev3.DataSource{Specifier: &corev3.DataSource_Filename{Filename: systemCAs}}
	if len(t.CA) > 0 {
		ca = inline(t.CA)
	}
	return transportSocket(&tlsv3.UpstreamTlsContext{
		Sni: t.ServerName,
		CommonTlsContext: &tlsv3.CommonTlsContext{ValidationContextType: &tlsv3.CommonTlsContext_ValidationContext{
			ValidationContext: &tlsv3.CertificateValidationContext{
				TrustedCa: ca,
				MatchTypedSubjectAltNames: []*tlsv3.SubjectAltNameMatcher{{
					SanType: tlsv3.SubjectAltNameMatcher_DNS,
					Matcher: exact(t.ServerName),
				}},
			},
		}},
	})
}
