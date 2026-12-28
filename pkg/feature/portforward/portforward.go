// Package portforward sends single ports of an address of a router to backends.
//
// Each owner has at most one load balancer per protocol. It holds the ports of every address
// family of the owner. Ordinary forwards also reach the internal switches for
// hairpin traffic. A routed handoff advertises the VIP on the router alone.
package portforward

import (
	"fmt"
	"maps"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	"github.com/ovn-kubernetes/libovsdb/client"
	"github.com/ovn-kubernetes/libovsdb/model"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/ovs"
	ovsclient "github.com/cloudyfolks-io/fabric/pkg/ovsdb/client"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

// Rule is one forwarded port.
type Rule struct {
	Protocol         netv1.ForwardProtocol
	Port, TargetPort int32
	Backend          netip.Addr
}

// database is what one transaction over several rows needs beyond ovs.NbClient.
type database interface {
	ovs.NbClient
	Create(...model.Model) ([]ovsdb.Operation, error)
	Where(...model.Model) client.ConditionalAPI
}

var protocols = []ovnnb.LoadBalancerProtocol{ovnnb.LoadBalancerProtocolTCP, ovnnb.LoadBalancerProtocolUDP, ovnnb.LoadBalancerProtocolSCTP}

// Sync makes the forwards of the owner for the address family of external exactly these.
//
// The load balancers named by replaces are removed in the same transaction. The first of each
// protocol stays as the row of the owner, so that its connections are not cut, and the ports
// of the other address family move with it until the call for that family.
func Sync(nb ovs.NbClient, owner netapi.Owner, router string, external netip.Addr, rules []Rule, replaces []string) error {
	return syncForwards(nb, owner, router, external, rules, replaces, false)
}

// SyncRouted keeps the VIP exclusively on the verified gateway router. The
// same transaction also removes any previous internal switch attachments.
func SyncRouted(nb ovs.NbClient, owner netapi.Owner, router string, external netip.Addr, rules []Rule, replaces []string) error {
	return syncForwards(nb, owner, router, external, rules, replaces, true)
}

func syncForwards(nb ovs.NbClient, owner netapi.Owner, router string, external netip.Addr, rules []Rule, replaces []string, routerOnly bool) error {
	db, ok := nb.(database)
	if !ok {
		return fmt.Errorf("port forwards need a northbound client with transactions, got %T", nb)
	}
	wanted, err := vips(external, rules)
	if err != nil {
		return err
	}
	target, err := db.GetLogicalRouter(router, false)
	if err != nil {
		return err
	}
	all, err := db.ListLoadBalancers(nil)
	if err != nil {
		return err
	}
	slices.SortFunc(all, func(a, b ovnnb.LoadBalancer) int { return strings.Compare(a.Name, b.Name) })

	var own, replaced []ovnnb.LoadBalancer
	for _, lb := range all {
		switch {
		case isOwn(lb, owner):
			own = append(own, lb)
		case slices.Contains(replaces, lb.Name):
			if netapi.Owned(lb.ExternalIDs) {
				return fmt.Errorf("load balancer %s belongs to %s and cannot be replaced", lb.Name, lb.ExternalIDs[netapi.OwnerKey])
			}
			replaced = append(replaced, lb)
		}
	}
	old := append(own, replaced...)
	if err := checkFree(all, old, target, wanted); err != nil {
		return err
	}

	var ops []ovsdb.Operation
	attach, detach := []string{}, []string{}
	for _, protocol := range protocols {
		want := maps.Clone(wanted[protocol])
		if want == nil {
			want = map[string]string{}
		}
		var rows []ovnnb.LoadBalancer
		for _, lb := range old {
			if protocolOf(lb) != protocol {
				continue
			}
			rows = append(rows, lb)
			for vip, backends := range lb.Vips {
				if _, set := want[vip]; !set && !sameFamily(vip, external) {
					want[vip] = backends
				}
			}
		}

		if len(want) != 0 {
			row, op, err := write(db, owner, protocol, rows, want)
			if err != nil {
				return err
			}
			ops = append(ops, op...)
			attach = append(attach, row)
			if len(rows) != 0 {
				rows = rows[1:]
			}
		}
		for _, lb := range rows {
			op, err := db.Where(&lb).Delete()
			if err != nil {
				return fmt.Errorf("delete load balancer %s: %w", lb.Name, err)
			}
			ops = append(ops, op...)
			detach = append(detach, lb.UUID)
		}
	}

	var switches map[string]bool
	if !routerOnly {
		switches, err = internalSwitches(db, target)
		if err != nil {
			return err
		}
	}
	wireOps, err := wire(db, target.Name, switches, attach, detach)
	if err != nil {
		return err
	}
	return db.Transact("port-forward-sync", append(ops, wireOps...))
}

// Delete removes the forwards of the owner.
func Delete(nb ovs.NbClient, owner netapi.Owner) error {
	db, ok := nb.(database)
	if !ok {
		return fmt.Errorf("port forwards need a northbound client with transactions, got %T", nb)
	}
	own, err := db.ListLoadBalancers(func(lb *ovnnb.LoadBalancer) bool { return isOwn(*lb, owner) })
	if err != nil {
		return err
	}
	var ops []ovsdb.Operation
	detach := []string{}
	for _, lb := range own {
		op, err := db.Where(&lb).Delete()
		if err != nil {
			return fmt.Errorf("delete load balancer %s: %w", lb.Name, err)
		}
		ops = append(ops, op...)
		detach = append(detach, lb.UUID)
	}
	wireOps, err := wire(db, "", nil, nil, detach)
	if err != nil {
		return err
	}
	return db.Transact("port-forward-delete", append(ops, wireOps...))
}

// vips returns the wanted VIPs and backends by protocol.
func vips(external netip.Addr, rules []Rule) (map[ovnnb.LoadBalancerProtocol]map[string]string, error) {
	out := map[ovnnb.LoadBalancerProtocol]map[string]string{}
	for _, r := range rules {
		if !r.Backend.IsValid() || r.Backend.Is4() != external.Is4() {
			return nil, fmt.Errorf("port %d: backend %s is not of the address family of %s", r.Port, r.Backend, external)
		}
		protocol := strings.ToLower(string(r.Protocol))
		if protocol == "" {
			protocol = ovnnb.LoadBalancerProtocolTCP
		}
		targetPort := r.TargetPort
		if targetPort == 0 {
			targetPort = r.Port
		}
		if out[protocol] == nil {
			out[protocol] = map[string]string{}
		}
		out[protocol][endpoint(external, r.Port)] = endpoint(r.Backend, targetPort)
	}
	return out, nil
}

func endpoint(address netip.Addr, port int32) string {
	return net.JoinHostPort(address.String(), strconv.Itoa(int(port)))
}

func sameFamily(vip string, address netip.Addr) bool {
	parsed, err := netip.ParseAddrPort(vip)
	return err == nil && parsed.Addr().Is4() == address.Is4()
}

// isOwn does not compare the UID: a recreated object adopts its rows.
func isOwn(lb ovnnb.LoadBalancer, owner netapi.Owner) bool {
	writer, o, err := netapi.ParseOwner(lb.ExternalIDs[netapi.OwnerKey])
	return err == nil && writer == netapi.WriterPortForward &&
		o.Kind == owner.Kind && o.Namespace == owner.Namespace && o.Name == owner.Name
}

func protocolOf(lb ovnnb.LoadBalancer) ovnnb.LoadBalancerProtocol {
	if lb.Protocol == nil {
		return ovnnb.LoadBalancerProtocolTCP
	}
	return *lb.Protocol
}

// checkFree refuses a port that another load balancer of the router already serves.
func checkFree(all, old []ovnnb.LoadBalancer, router *ovnnb.LogicalRouter, wanted map[ovnnb.LoadBalancerProtocol]map[string]string) error {
	for _, lb := range all {
		if !slices.Contains(router.LoadBalancer, lb.UUID) ||
			slices.ContainsFunc(old, func(o ovnnb.LoadBalancer) bool { return o.UUID == lb.UUID }) {
			continue
		}
		for vip := range wanted[protocolOf(lb)] {
			if _, used := lb.Vips[vip]; used {
				return &netapi.Refusal{
					Reason:  netv1.ReasonAddressInUse,
					Message: fmt.Sprintf("%s/%s is served by load balancer %s", vip, strings.ToUpper(protocolOf(lb)), lb.Name),
				}
			}
		}
	}
	return nil
}

// write makes the first of the rows, or a new one, the row of the owner for this protocol.
func write(db database, owner netapi.Owner, protocol ovnnb.LoadBalancerProtocol, rows []ovnnb.LoadBalancer, want map[string]string) (string, []ovsdb.Operation, error) {
	lb := ovnnb.LoadBalancer{UUID: ovsclient.NamedUUID(), Protocol: &protocol}
	if len(rows) != 0 {
		lb = rows[0]
	}
	before := lb

	lb.Name = strings.Join([]string{netapi.WriterPortForward, owner.Namespace, owner.Name, protocol}, "/")
	lb.Vips = want
	lb.ExternalIDs = merged(before.ExternalIDs, owner.ExternalIDs(netapi.WriterPortForward))
	lb.ExternalIDs["vendor"] = util.VendorTag
	// OVN then drops the connections of a port that is removed or gets another backend.
	lb.Options = merged(before.Options, map[string]string{"ct_flush": "true"})

	if len(rows) == 0 {
		ops, err := db.Create(&lb)
		if err != nil {
			return "", nil, fmt.Errorf("create load balancer %s: %w", lb.Name, err)
		}
		return lb.UUID, ops, nil
	}
	if lb.Name == before.Name && maps.Equal(lb.Vips, before.Vips) &&
		maps.Equal(lb.ExternalIDs, before.ExternalIDs) && maps.Equal(lb.Options, before.Options) {
		return lb.UUID, nil, nil
	}
	ops, err := db.Where(&lb).Update(&lb, &lb.Name, &lb.Vips, &lb.ExternalIDs, &lb.Options)
	if err != nil {
		return "", nil, fmt.Errorf("update load balancer %s: %w", lb.Name, err)
	}
	return lb.UUID, ops, nil
}

func merged(base, over map[string]string) map[string]string {
	out := map[string]string{}
	maps.Copy(out, base)
	maps.Copy(out, over)
	return out
}

// internalSwitches returns the names of the switches that have router ports of this router only,
// and that lead to no physical network and to no gateway chassis. A switch that routers share
// would give the forwards of one router to the ports of the others.
func internalSwitches(db database, router *ovnnb.LogicalRouter) (map[string]bool, error) {
	ports, err := db.ListLogicalRouterPorts(nil, func(p *ovnnb.LogicalRouterPort) bool {
		return slices.Contains(router.Ports, p.UUID) && len(p.GatewayChassis) == 0 && p.HaChassisGroup == nil
	})
	if err != nil {
		return nil, err
	}
	patched := map[string]bool{}
	for _, p := range ports {
		patched[p.Name] = true
	}
	lsps, err := db.ListLogicalSwitchPorts(false, nil, func(p *ovnnb.LogicalSwitchPort) bool {
		return p.Type == "localnet" || p.Type == "router"
	})
	if err != nil {
		return nil, err
	}
	switches, err := db.ListLogicalSwitch(false, nil)
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, ls := range switches {
		// The gateway takes no load balancer of a Network, also while only one is on it.
		if ls.OtherConfig[util.TransitSwitchKey] == "true" {
			continue
		}
		routed, outside := false, false
		for _, p := range lsps {
			if !slices.Contains(ls.Ports, p.UUID) {
				continue
			}
			if p.Type == "router" && patched[p.Options["router-port"]] {
				routed = true
			} else {
				outside = true
			}
		}
		if routed && !outside {
			out[ls.Name] = true
		}
	}
	return out, nil
}

// wire puts the attached load balancers on the router and on the switches, and on no other.
// It takes the detached ones off everything.
func wire(db database, router string, switches map[string]bool, attach, detach []string) ([]ovsdb.Operation, error) {
	routers, err := db.ListLogicalRouter(false, nil)
	if err != nil {
		return nil, err
	}
	allSwitches, err := db.ListLogicalSwitch(false, nil)
	if err != nil {
		return nil, err
	}
	var ops []ovsdb.Operation
	mutate := func(row model.Model, field *[]string, has []string, wanted bool) error {
		var add, remove []string
		for _, uuid := range attach {
			switch on := slices.Contains(has, uuid); {
			case wanted && !on:
				add = append(add, uuid)
			case !wanted && on:
				remove = append(remove, uuid)
			}
		}
		for _, uuid := range detach {
			if slices.Contains(has, uuid) {
				remove = append(remove, uuid)
			}
		}
		var mutations []model.Mutation
		if len(remove) != 0 {
			mutations = append(mutations, model.Mutation{Field: field, Mutator: ovsdb.MutateOperationDelete, Value: remove})
		}
		if len(add) != 0 {
			mutations = append(mutations, model.Mutation{Field: field, Mutator: ovsdb.MutateOperationInsert, Value: add})
		}
		if len(mutations) == 0 {
			return nil
		}
		op, err := db.Where(row).Mutate(row, mutations...)
		if err != nil {
			return fmt.Errorf("set load balancers: %w", err)
		}
		ops = append(ops, op...)
		return nil
	}
	for _, r := range routers {
		if err := mutate(&r, &r.LoadBalancer, r.LoadBalancer, r.Name == router); err != nil {
			return nil, err
		}
	}
	for _, ls := range allSwitches {
		if err := mutate(&ls, &ls.LoadBalancer, ls.LoadBalancer, switches[ls.Name]); err != nil {
			return nil, err
		}
	}
	return ops, nil
}
