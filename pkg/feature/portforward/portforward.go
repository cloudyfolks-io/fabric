// Package portforward sends single ports of an address of a router to backends.
package portforward

import (
	"net/netip"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/ovs"
)

// Rule is one forwarded port.
type Rule struct {
	Protocol         netv1.ForwardProtocol
	Port, TargetPort int32
	Backend          netip.Addr
}

// Sync makes the forwards of the owner exactly these. The load balancers named by replaces
// are removed in the same transaction.
//
//nolint:revive // the names are the contract of the stub
func Sync(_ ovs.NbClient, _ netapi.Owner, router string, external netip.Addr, rules []Rule, replaces []string) error {
	return netapi.NotBuilt("portforward.Sync")
}

// Delete removes the forwards of the owner.
func Delete(ovs.NbClient, netapi.Owner) error {
	return netapi.NotBuilt("portforward.Delete")
}
