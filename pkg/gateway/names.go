// Package gateway is the platform gateway: the Gateway API served by Envoy.
package gateway

import (
	"crypto/sha256"
	"encoding/hex"

	"k8s.io/apimachinery/pkg/util/validation"
)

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

// ServiceLabelValue is the value of ManagedByLabel for a Gateway. A namespace has no dot, so
// "<namespace>.<name>" names one Gateway. A value that is too long for a label ends in a hash.
func ServiceLabelValue(namespace, name string) string {
	value := namespace + "." + name
	if len(value) <= validation.LabelValueMaxLength {
		return value
	}
	sum := sha256.Sum256([]byte(value))
	return value[:validation.LabelValueMaxLength-9] + "-" + hex.EncodeToString(sum[:4])
}
