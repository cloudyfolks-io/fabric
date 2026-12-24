// Package rangepolicy says which ranges an object may use.
package rangepolicy

import (
	"net/netip"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
)

// Policy is what netapi.Config says about ranges.
type Policy struct {
	Reserved, Allowed []netip.Prefix
}

// Named is a range in use.
type Named struct {
	Name string
	CIDR netip.Prefix
}

// Check refuses a range that is reserved, outside of the allowed ranges, or overlaps another.
func Check(netip.Prefix, Policy, []Named) *netapi.Refusal {
	return &netapi.Refusal{Reason: netv1.ReasonNotProgrammed, Message: netapi.NotBuilt("rangepolicy.Check").Error()}
}
