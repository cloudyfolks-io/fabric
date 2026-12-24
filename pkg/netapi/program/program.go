// Package program writes the NAT and load balancer rows of public objects.
package program

import (
	"context"

	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/ovs"
)

type programmer struct{}

// New returns the Programmer over the northbound database.
func New(ovs.NbClient, func() netapi.Config) netapi.Programmer {
	return programmer{}
}

func (programmer) Apply(context.Context, netapi.Owner, []netapi.NAT, []netapi.LB) error {
	return netapi.NotBuilt("netapi/program")
}

func (programmer) Remove(context.Context, netapi.Owner) error {
	return netapi.NotBuilt("netapi/program")
}

func (programmer) Health(context.Context, netapi.Owner) (map[string]netapi.HealthCount, error) {
	return nil, netapi.NotBuilt("netapi/program")
}
