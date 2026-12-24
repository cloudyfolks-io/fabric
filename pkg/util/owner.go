package util

// NetworkOwnerKey is the external_ids key of every OVN row that a public object causes.
// Only the writer named in its value changes or removes such a row.
const NetworkOwnerKey = "network.cloudyfolks.io/owner"

// Annotations of the bandwidth that applies to an interface, which the controller writes
// and the daemon enforces.
const (
	EffectiveIngressRateAnnotationTemplate = "%s.cloudyfolks.io/effective_ingress_rate"
	EffectiveEgressRateAnnotationTemplate  = "%s.cloudyfolks.io/effective_egress_rate"
)
