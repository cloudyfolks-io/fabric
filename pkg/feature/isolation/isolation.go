// Package isolation closes a logical switch between its ports and to other subnets.
package isolation

import (
	"net/netip"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/ovs"
)

// Sync makes the ACLs of the switch those of an isolated Subnet with these exceptions.
func Sync(_ ovs.NbClient, _ netapi.Owner, logicalSwitch string, gateways []netip.Addr, _ netv1.IsolationExceptions) error {
	return netapi.NotBuilt("isolation.Sync")
}

// Delete removes the ACLs that Sync made.
func Delete(_ ovs.NbClient, _ netapi.Owner, logicalSwitch string) error {
	return netapi.NotBuilt("isolation.Delete")
}
