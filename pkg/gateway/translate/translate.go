// Package translate turns the objects of the Gateway API into the configuration of Envoy.
package translate

import (
	"context"
	"net/netip"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	gwv1 "sigs.k8s.io/gateway-api/apis/v1"

	gatewayv1 "github.com/cloudyfolks-io/fabric/pkg/apis/gateway/v1"
	"github.com/cloudyfolks-io/fabric/pkg/gateway/ir"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
)

// Input is the objects of the cluster that concern the gateway.
type Input struct {
	GatewayClasses     []gwv1.GatewayClass
	Gateways           []gwv1.Gateway
	ListenerSets       []gwv1.ListenerSet
	HTTPRoutes         []gwv1.HTTPRoute
	ReferenceGrants    []gwv1.ReferenceGrant
	BackendTLSPolicies []gwv1.BackendTLSPolicy
	RoutePolicies      []gatewayv1.RoutePolicy
	Namespaces         []corev1.Namespace
	Services           []corev1.Service
	Secrets            []corev1.Secret
	ConfigMaps         []corev1.ConfigMap
	// Endpoints is BackendResolver.Endpoints.
	Endpoints func(BackendKey) (Backends, *netapi.Refusal)
}

// Statuses is what the objects report, and the backends that the routes need.
type Statuses struct {
	GatewayClasses     map[string]gwv1.GatewayClassStatus
	Gateways           map[types.NamespacedName]gwv1.GatewayStatus
	ListenerSets       map[types.NamespacedName]gwv1.ListenerSetStatus
	HTTPRoutes         map[types.NamespacedName]gwv1.HTTPRouteStatus
	BackendTLSPolicies map[types.NamespacedName]gwv1.PolicyStatus
	RoutePolicies      map[types.NamespacedName]gwv1.PolicyStatus
	Backends           []BackendKey
}

// Translate is pure.
func Translate(Input) (ir.Config, Statuses, error) {
	return ir.Config{}, Statuses{}, netapi.NotBuilt("gateway/translate")
}

// BackendKey is one port of a Service.
type BackendKey struct {
	Namespace, Service string
	Port               int32
}

// Backends is where Envoy reaches one BackendKey.
type Backends struct {
	Addresses []netip.AddrPort
	// VPC is ir.Cluster.VPC of these addresses.
	VPC string
}

// BackendResolver makes the backends of routes reachable for Envoy.
type BackendResolver interface {
	// Sync makes the given backends reachable and removes all others.
	Sync(ctx context.Context, want []BackendKey) error
	// Endpoints returns the addresses that Envoy must use.
	Endpoints(k BackendKey) (Backends, *netapi.Refusal)
	// Sources returns the address that the Envoy pod of the node uses for each VPC.
	Sources(node string) map[string]netip.Addr
}
