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

// RouterPortKey marks a router port that RouterPorts attached. Its value is the external subnet.
const RouterPortKey = "fabric.cloudyfolks.io/router_port"

// TransitSwitchKey is set to "true" in the other_config of a transit switch. It tells the
// writers of load balancers to keep theirs off it.
const TransitSwitchKey = "fabric.cloudyfolks.io/transit"
