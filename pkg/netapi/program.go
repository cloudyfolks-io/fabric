package netapi

import "context"

// NAT is one NAT row of a router.
type NAT struct {
	Router          string
	Type            string // snat or dnat_and_snat
	ExternalIP      string
	LogicalIP       string
	LogicalMAC      string // with LogicalPort: distributed
	LogicalPort     string
	ExternalNetwork string
}

// NATPlan keeps the controller's dry-run decision and its exact conversion
// evidence together with the desired rows for one OVN transaction.
type NATPlan struct {
	Wanted []NAT
	Legacy []NAT
	DryRun bool
}

// LB is one address of a load balancer.
type LB struct {
	Router           string
	Switches         []string
	VIP              string // address:port
	Protocol         string // TCP, UDP or SCTP
	Backends         []Backend
	ClientIPAffinity bool
	Check            *Check
}

// Backend is one target of an LB.
type Backend struct {
	Address     string
	Port        int32
	LogicalPort string
}

// Check is the health check of an LB. SourceIP is keyed by the backend address.
type Check struct {
	Interval, Timeout, Success, Failure int32
	SourceIP                            map[string]string
}

// HealthCount counts the backends of one address.
type HealthCount struct {
	Healthy, Total int32
}

// Programmer writes the NAT and load balancer rows of public objects.
type Programmer interface {
	// Apply makes the rows of the owner exactly these.
	Apply(ctx context.Context, o Owner, nats []NAT, lbs []LB) error
	// ApplyNATs reconciles an InternetGateway or ElasticIP, including any
	// unowned legacy translations that the converter identified.
	ApplyNATs(ctx context.Context, o Owner, plan NATPlan) error
	Remove(ctx context.Context, o Owner) error
	// Health is keyed by "vip/protocol".
	Health(ctx context.Context, o Owner) (map[string]HealthCount, error)
}
