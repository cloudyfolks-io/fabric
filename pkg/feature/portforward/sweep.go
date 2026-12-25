package portforward

import (
	"context"
	"errors"
	"fmt"

	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/ovs"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
)

func init() { netapi.RegisterSweeper(netapi.WriterPortForward, Sweep) }

// Sweep removes the forwards of the owners that are gone: they would stay open.
func Sweep(_ context.Context, nb ovs.NbClient, gone func(netapi.Owner) bool) error {
	db, ok := nb.(database)
	if !ok {
		return fmt.Errorf("port forwards need a northbound client with transactions, got %T", nb)
	}
	lbs, err := db.ListLoadBalancers(func(*ovnnb.LoadBalancer) bool { return true })
	if err != nil {
		return err
	}
	owners := map[netapi.Owner]bool{}
	for _, lb := range lbs {
		if writer, owner, err := netapi.ParseOwner(lb.ExternalIDs[netapi.OwnerKey]); err == nil && writer == netapi.WriterPortForward {
			owners[owner] = true
		}
	}
	var failed []error
	for owner := range owners {
		if gone(owner) {
			failed = append(failed, Delete(nb, owner))
		}
	}
	return errors.Join(failed...)
}
