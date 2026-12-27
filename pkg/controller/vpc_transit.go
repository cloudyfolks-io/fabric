package controller

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/ovn-kubernetes/libovsdb/client"
	"github.com/ovn-kubernetes/libovsdb/model"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"
	"k8s.io/apimachinery/pkg/util/sets"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	ovsclient "github.com/cloudyfolks-io/fabric/pkg/ovsdb/client"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

type vpcPolicyPlan struct {
	remove, add []*fabricv1.PolicyRoute
	newDrops    []string // matches
	staleDrops  []string // UUIDs
	conflicts   []string // UUIDs of our non-drop rows with a desired drop's match
	transit     *vpcTransitSnapshot
}

// Keep the exact rows used for the diff. The monitor can change between
// cache reads or disconnect before a prepared transaction reaches OVN.
type vpcTransitSnapshot struct {
	router   *ovnnb.LogicalRouter
	policies []*ovnnb.LogicalRouterPolicy
	ports    []ovnnb.LogicalRouterPort
	routes   []*ovnnb.LogicalRouterStaticRoute
	pending  map[string]string // local peer port -> requested networks
	obsolete []string
}

// Use the attached rows on every retry. A crash can leave both generations of
// drops on the router, even if neither the spec nor status has changed since.
func (c *Controller) planVpcPolicies(vpc *fabricv1.Vpc) (vpcPolicyPlan, error) {
	var plan vpcPolicyPlan
	if vpc.Name == c.config.ClusterRouter {
		// NetworkPeering never writes the cluster VPC. Its other writers
		// rely on the VPC controller diffing only the previous spec.
		last, _ := c.vpcLastPoliciesMap.Load(vpc.Name)
		plan.remove, plan.add = diffPolicyRouteWithExisted(reversePolicies(last), vpc.Spec.PolicyRoutes)
		if len(vpc.Spec.VpcPeerings)+len(vpc.Status.VpcPeerings) == 0 {
			return plan, nil
		}
	}

	policies, err := c.OVNNbClient.ListLogicalRouterPolicies(vpc.Name, -1, nil, true)
	if err != nil {
		return plan, fmt.Errorf("list policies of VPC %s: %w", vpc.Name, err)
	}
	if vpc.Name == c.config.ClusterRouter {
		plan.transit, err = c.snapshotVpcTransit(vpc, policies)
		return plan, err
	}

	// Keep transit out of the ordinary priority/match deletes. Such a delete
	// would also detach another writer's policy with the same match.
	found := map[string]bool{}
	var target []*fabricv1.PolicyRoute
	for _, p := range vpc.Spec.PolicyRoutes {
		if p.Priority == netapi.RouterPolicyPriorityPeeringTransit && p.Action == fabricv1.PolicyRouteActionDrop {
			found[p.Match] = false
		} else {
			target = append(target, p)
		}
	}
	for _, p := range target {
		if _, drop := found[p.Match]; drop && p.Priority == netapi.RouterPolicyPriorityPeeringTransit {
			return plan, fmt.Errorf("VPC %s has conflicting actions for transit match %q", vpc.Name, p.Match)
		}
	}
	var ordinary []*ovnnb.LogicalRouterPolicy
	for _, p := range policies {
		if p.Priority != netapi.RouterPolicyPriorityPeeringTransit {
			ordinary = append(ordinary, p)
			continue
		}
		seen, wanted := found[p.Match]
		if otherVpcPolicyOwner(p.ExternalIDs) || p.ExternalIDs["vendor"] != util.VendorTag || p.Chain != nil {
			if wanted && p.Chain == nil && p.Action != ovnnb.LogicalRouterPolicyActionDrop {
				return plan, fmt.Errorf("transit drop %q on VPC %s conflicts with another writer's policy", p.Match, vpc.Name)
			}
			continue
		}
		switch {
		case p.Action != ovnnb.LogicalRouterPolicyActionDrop:
			if wanted {
				plan.conflicts = append(plan.conflicts, p.UUID)
			} else {
				ordinary = append(ordinary, p)
			}
		case !wanted || seen:
			plan.staleDrops = append(plan.staleDrops, p.UUID)
		default:
			found[p.Match] = true
		}
	}
	for match, exists := range found {
		if !exists {
			plan.newDrops = append(plan.newDrops, match)
		}
	}
	slices.Sort(plan.newDrops)
	plan.remove, plan.add = diffPolicyRouteWithLogical(ordinary, target)
	if len(found)+len(plan.staleDrops)+len(vpc.Spec.VpcPeerings)+len(vpc.Status.VpcPeerings) != 0 {
		plan.transit, err = c.snapshotVpcTransit(vpc, policies)
	}
	return plan, err
}

func (c *Controller) snapshotVpcTransit(vpc *fabricv1.Vpc, policies []*ovnnb.LogicalRouterPolicy) (*vpcTransitSnapshot, error) {
	lr, err := c.OVNNbClient.GetLogicalRouter(vpc.Name, false)
	if err != nil {
		return nil, err
	}
	routes, err := c.OVNNbClient.ListLogicalRouterStaticRoutes(vpc.Name, nil, nil, "", nil)
	if err != nil {
		return nil, err
	}
	portIDs := sets.New(lr.Ports...)
	ports, err := c.OVNNbClient.ListLogicalRouterPorts(nil, func(port *ovnnb.LogicalRouterPort) bool {
		return portIDs.Has(port.UUID)
	})
	if err != nil {
		return nil, err
	}
	// All three lists come from independent monitor reads. Reject a partial
	// or mixed generation even if the router itself still matches on the wire.
	policyIDs, routeIDs := sets.New(lr.Policies...), sets.New(lr.StaticRoutes...)
	for _, p := range policies {
		policyIDs.Delete(p.UUID)
	}
	for _, r := range routes {
		routeIDs.Delete(r.UUID)
	}
	if len(policies) != len(lr.Policies) || len(policyIDs) != 0 ||
		len(routes) != len(lr.StaticRoutes) || len(routeIDs) != 0 || len(ports) != len(lr.Ports) {
		return nil, fmt.Errorf("inconsistent transit snapshot of VPC %s", vpc.Name)
	}
	s := &vpcTransitSnapshot{
		router: lr, policies: policies, ports: ports, routes: routes,
		pending: make(map[string]string, len(vpc.Spec.VpcPeerings)),
	}
	for _, peer := range vpc.Spec.VpcPeerings {
		s.pending[vpc.Name+"-"+peer.RemoteVpc] = peer.LocalConnectIP
	}
	for _, port := range ports {
		address, wanted := s.pending[port.Name]
		remote, ok := strings.CutPrefix(port.Name, vpc.Name+"-")
		if !ok || port.Peer == nil || *port.Peer != remote+"-"+vpc.Name {
			if wanted {
				return nil, fmt.Errorf("peer port %s has a conflicting endpoint", port.Name)
			}
			continue
		}
		if port.ExternalIDs[logicalRouterKey] != vpc.Name || port.ExternalIDs["vendor"] != util.VendorTag || netapi.Owned(port.ExternalIDs) {
			return nil, fmt.Errorf("peer port %s has conflicting ownership", port.Name)
		}
		if !wanted {
			s.obsolete = append(s.obsolete, port.Name)
		} else if sets.New(port.Networks...).Equal(sets.New(strings.Split(address, ",")...)) {
			delete(s.pending, port.Name)
		}
	}
	return s, nil
}

func (s *vpcTransitSnapshot) vendorRoutes() []*ovnnb.LogicalRouterStaticRoute {
	var routes []*ovnnb.LogicalRouterStaticRoute
	for _, r := range s.routes {
		if r.ExternalIDs["vendor"] == util.VendorTag {
			routes = append(routes, r)
		}
	}
	return routes
}

// A peer port alone can activate an existing route. Find ports made before
// a failed status write and disconnect withdrawn peers before adding any new
// ones. No policy covers traffic between a withdrawn peer and a new peer.
func (c *Controller) prepareVpcPeerings(plan *vpcPolicyPlan, routesChanging bool) error {
	s := plan.transit
	if s == nil {
		return nil
	}

	// Policy-only edits switch in one transaction. During a topology change
	// enforce the intersection of old and new permissions until every port
	// and route has converged. This also covers fallback to a default route.
	remove := plan.conflicts
	if !routesChanging && len(s.pending)+len(s.obsolete) == 0 {
		remove = append(remove, plan.staleDrops...)
		plan.staleDrops = nil
	}
	if err := c.replaceVpcTransitDrops(s, plan.newDrops, remove); err != nil {
		return err
	}
	for _, name := range s.obsolete {
		if err := c.OVNNbClient.DeleteLogicalRouterPort(name); err != nil {
			return fmt.Errorf("delete peer port %s: %w", name, err)
		}
	}
	return nil
}

// A deletion can succeed without matching a row after a monitor reconnect.
// Check the intermediate topology against OVN before a replacement can use
// a withdrawn peer or inherit a route through its old connection range.
func (c *Controller) verifyVpcWithdrawals(vpc *fabricv1.Vpc, before *vpcTransitSnapshot, target []*fabricv1.StaticRoute) error {
	current, err := c.planVpcPolicies(vpc)
	if err != nil {
		return err
	}
	s := current.transit
	if s == nil || s.router.UUID != before.router.UUID || len(s.obsolete) != 0 || !maps.Equal(s.pending, before.pending) {
		return fmt.Errorf("peer withdrawal of VPC %s has not converged", vpc.Name)
	}
	if del, _ := diffStaticRoute(s.vendorRoutes(), target); len(del) != 0 {
		return fmt.Errorf("route withdrawal of VPC %s has not converged", vpc.Name)
	}
	if len(current.newDrops)+len(current.conflicts) != 0 {
		return fmt.Errorf("transit protection of VPC %s changed during withdrawal", vpc.Name)
	}
	return c.replaceVpcTransitDrops(s, nil, nil)
}

type vpcTransitDB interface {
	Create(...model.Model) ([]ovsdb.Operation, error)
	Where(...model.Model) client.ConditionalAPI
}

// Check the complete read set in OVN, including metadata that can change
// without changing a row's UUID. Explicit fields include empty reference
// sets. Use UUID-only selectors so a reconnect cannot rebind a name.
func (s *vpcTransitSnapshot) guards(db vpcTransitDB) ([]ovsdb.Operation, error) {
	var ops []ovsdb.Operation
	wait := func(id string, row model.Model, fields ...any) error {
		check, err := db.Where(row).Wait(ovsdb.WaitConditionEqual, new(0), row, fields...)
		if err != nil {
			return err
		}
		if id == "" || len(check) != 1 {
			return fmt.Errorf("ambiguous transit guard for %T %q", row, id)
		}
		// Where can fall back to another index if the monitor has already
		// replaced the row. Bind to the identity used to make this plan.
		check[0].Where = []ovsdb.Condition{ovsdb.NewCondition("_uuid", ovsdb.ConditionEqual, ovsdb.UUID{GoUUID: id})}
		ops = append(ops, check...)
		return nil
	}
	lr := s.router
	if err := wait(lr.UUID, lr, &lr.Name, &lr.Policies, &lr.Ports, &lr.StaticRoutes); err != nil {
		return nil, err
	}
	for _, p := range s.policies {
		if err := wait(p.UUID, p,
			&p.Priority, &p.Match, &p.Action, &p.Chain, &p.ExternalIDs, &p.Nexthop, &p.Nexthops); err != nil {
			return nil, err
		}
	}
	missing := sets.KeySet(s.pending)
	for i := range s.ports {
		p := &s.ports[i]
		missing.Delete(p.Name)
		if err := wait(p.UUID, p, &p.Name, &p.Peer, &p.Networks, &p.ExternalIDs); err != nil {
			return nil, err
		}
	}
	// CreatePeerRouterPort updates by name. A same-named port on a
	// different router must never count as a new peer on this one.
	for name := range missing {
		ops = append(ops, ovsdb.Operation{
			Op: ovsdb.OperationWait, Table: ovnnb.LogicalRouterPortTable, Timeout: new(0),
			Where:   []ovsdb.Condition{ovsdb.NewCondition("name", ovsdb.ConditionEqual, name)},
			Columns: []string{"name"}, Until: string(ovsdb.WaitConditionNotEqual), Rows: []ovsdb.Row{{"name": name}},
		})
	}
	for _, r := range s.routes {
		if err := wait(r.UUID, r,
			&r.RouteTable, &r.Policy, &r.IPPrefix, &r.Nexthop, &r.BFD, &r.ExternalIDs); err != nil {
			return nil, err
		}
	}
	return ops, nil
}

// Even if every desired drop looked installed, validate the snapshot before
// activating a peer or route. OVN may have committed an earlier withdrawal
// whose reply and monitor update were both lost.
func (c *Controller) replaceVpcTransitDrops(s *vpcTransitSnapshot, add, remove []string) error {
	lr := s.router
	db, ok := c.OVNNbClient.(vpcTransitDB)
	if !ok {
		return fmt.Errorf("VPC %s transit drops require a transactional northbound client", lr.Name)
	}
	ops, err := s.guards(db)
	if err != nil {
		return err
	}
	if len(add)+len(remove) == 0 {
		if err := c.OVNNbClient.Transact("vpc-transit-check", ops); err != nil {
			return fmt.Errorf("verify transit snapshot of VPC %s: %w", lr.Name, err)
		}
		return nil
	}
	var mutations []model.Mutation
	if len(add) != 0 {
		rows := make([]model.Model, 0, len(add))
		ids := make([]string, 0, len(add))
		for _, match := range add {
			id := ovsclient.NamedUUID()
			ids = append(ids, id)
			rows = append(rows, &ovnnb.LogicalRouterPolicy{
				UUID: id, Priority: netapi.RouterPolicyPriorityPeeringTransit,
				Match: match, Action: ovnnb.LogicalRouterPolicyActionDrop,
				ExternalIDs: map[string]string{"vendor": util.VendorTag},
			})
		}
		create, err := db.Create(rows...)
		if err != nil {
			return err
		}
		ops = append(ops, create...)
		mutations = append(mutations, model.Mutation{Field: &lr.Policies, Mutator: ovsdb.MutateOperationInsert, Value: ids})
	}
	if len(remove) != 0 {
		mutations = append(mutations, model.Mutation{Field: &lr.Policies, Mutator: ovsdb.MutateOperationDelete, Value: remove})
	}
	update, err := db.Where(lr).Mutate(lr, mutations...)
	if err != nil {
		return err
	}
	if len(update) != 1 {
		return fmt.Errorf("ambiguous transit update for VPC %s", lr.Name)
	}
	update[0].Where = ops[0].Where // same router as the first wait
	if err := c.OVNNbClient.Transact("vpc-transit-drops", append(ops, update...)); err != nil {
		return fmt.Errorf("replace transit drops of VPC %s: %w", lr.Name, err)
	}
	return nil
}
