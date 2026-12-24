// Package gateway is the platform gateway: the Gateway API served by Envoy.
package gateway

const (
	// ControllerName is the controllerName of the GatewayClass that Fabric serves.
	ControllerName = "gateway.network.cloudyfolks.io/controller"
	// Namespace is where Envoy runs.
	Namespace = "fabric-gateway"
	// EnvoyAppLabel is the app.kubernetes.io/name of the Envoy pods.
	EnvoyAppLabel = "fabric-envoy"
	// ManagedByLabel on a Service names its Gateway as "<namespace>.<name>".
	ManagedByLabel = "gateway.network.cloudyfolks.io/gateway"
	// LBClassAnnotation in spec.infrastructure.annotations of a Gateway is the class of its Service.
	LBClassAnnotation = "gateway.network.cloudyfolks.io/load-balancer-class"
)
