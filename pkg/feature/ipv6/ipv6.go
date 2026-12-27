// Package ipv6 is what a Subnet with an IPv6 range needs.
package ipv6

import (
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
)

// ConfigureRecord sets router advertisements and DHCPv6 on the Subnet record when it has an
// IPv6 range, so that a workload gets address and route with no setting of its own.
func ConfigureRecord(*fabricv1.SubnetSpec) error {
	return netapi.NotBuilt("ipv6.ConfigureRecord")
}
