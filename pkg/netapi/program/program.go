// Package program writes the NAT and load balancer rows of public objects.
//
// A row belongs to the public object that netapi.OwnerKey names. A row of the engine that
// is what an owner wants gets the key and stays: it is never deleted and added again.
package program

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/ovn-kubernetes/libovsdb/client"
	"github.com/ovn-kubernetes/libovsdb/model"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"
	"k8s.io/klog/v2"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/handoff/route"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/ovs"
	ovsclient "github.com/cloudyfolks-io/fabric/pkg/ovsdb/client"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnsb"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

// database is what the programmer needs of the client of the northbound database.
type database interface {
	List(ctx context.Context, result any) error
	GetLogicalRouterPort(string, bool) (*ovnnb.LogicalRouterPort, error)
	Create(models ...model.Model) ([]ovsdb.Operation, error)
	Where(models ...model.Model) client.ConditionalAPI
	Transact(method string, operations []ovsdb.Operation) error
}

// Monitors reads the state of the health checks from the southbound database.
type Monitors interface {
	ListServiceMonitors() ([]ovnsb.ServiceMonitor, error)
}

type programmer struct {
	db          database
	config      func() netapi.Config
	gatewayPort func(router, externalNetwork string) (string, error)
	monitors    Monitors
	// mu keeps two owners from adopting one row.
	mu sync.Mutex
}

// Option changes the Programmer.
type Option func(*programmer)

// WithGatewayPort sets how the router port that a NAT leaves by is found. It returns the
// UUID of the port, or nothing when the router needs none.
func WithGatewayPort(f func(router, externalNetwork string) (string, error)) Option {
	return func(p *programmer) { p.gatewayPort = f }
}

// WithMonitors sets where Health reads the state of the checks.
func WithMonitors(m Monitors) Option {
	return func(p *programmer) { p.monitors = m }
}

// New returns the Programmer over the northbound database.
func New(nb ovs.NbClient, config func() netapi.Config, options ...Option) netapi.Programmer {
	// The client of pkg/ovs is a database; with a mock, Apply says that there is none.
	db, _ := nb.(database)
	p := &programmer{db: db, config: config}
	for _, option := range options {
		option(p)
	}
	return p
}

// state is one reading of the rows that the programmer looks at.
type state struct {
	routers  []ovnnb.LogicalRouter
	switches []ovnnb.LogicalSwitch
	nats     map[string]ovnnb.NAT
	lbs      []ovnnb.LoadBalancer
	checks   map[string]ovnnb.LoadBalancerHealthCheck
}

func readState(ctx context.Context, db database) (*state, error) {
	s := &state{nats: map[string]ovnnb.NAT{}, checks: map[string]ovnnb.LoadBalancerHealthCheck{}}
	var nats []ovnnb.NAT
	var checks []ovnnb.LoadBalancerHealthCheck
	if err := errors.Join(
		db.List(ctx, &s.routers), db.List(ctx, &s.switches), db.List(ctx, &s.lbs),
		db.List(ctx, &nats), db.List(ctx, &checks),
	); err != nil {
		return nil, fmt.Errorf("read the northbound database: %w", err)
	}
	for _, nat := range nats {
		s.nats[nat.UUID] = nat
	}
	for _, check := range checks {
		s.checks[check.UUID] = check
	}
	return s, nil
}

func (s *state) router(name string) (*ovnnb.LogicalRouter, bool) {
	for i := range s.routers {
		if s.routers[i].Name == name {
			return &s.routers[i], true
		}
	}
	return nil, false
}

func ownerOf(externalIDs map[string]string) (netapi.Owner, bool) {
	writer, owner, err := netapi.ParseOwner(externalIDs[netapi.OwnerKey])
	return owner, err == nil && writer == netapi.WriterProgram
}

// ownedBy compares by name, as records do: an object restored from a backup has another UID.
func ownedBy(externalIDs map[string]string, o netapi.Owner) bool {
	owner, ok := ownerOf(externalIDs)
	return ok && owner.Kind == o.Kind && owner.Namespace == o.Namespace && owner.Name == o.Name
}

// Owners returns every object that has rows of the programmer.
func Owners(nb ovs.NbClient) ([]netapi.Owner, error) {
	db, ok := nb.(database)
	if !ok {
		return nil, errors.New("no northbound database")
	}
	s, err := readState(context.Background(), db)
	if err != nil {
		return nil, err
	}
	found := map[netapi.Owner]bool{}
	for _, router := range s.routers {
		for _, uuid := range router.Nat {
			if owner, ok := ownerOf(s.nats[uuid].ExternalIDs); ok {
				found[owner] = true
			}
		}
	}
	for _, lb := range s.lbs {
		if owner, ok := ownerOf(lb.ExternalIDs); ok {
			found[owner] = true
		}
	}
	return slices.SortedFunc(maps.Keys(found), func(a, b netapi.Owner) int {
		return strings.Compare(a.Value(netapi.WriterProgram), b.Value(netapi.WriterProgram))
	}), nil
}

// change collects the one transaction of an owner.
type change struct {
	db    database
	ops   []ovsdb.Operation
	notes []string
	err   error
}

func (c *change) add(note string, ops []ovsdb.Operation, err error) {
	c.err = errors.Join(c.err, err)
	c.ops = append(c.ops, ops...)
	c.notes = append(c.notes, note)
}

func (c *change) create(note string, row model.Model) {
	ops, err := c.db.Create(row)
	c.add(note, ops, err)
}

func (c *change) update(note string, row model.Model, fields ...any) {
	ops, err := c.db.Where(row).Update(row, fields...)
	c.add(note, ops, err)
}

func (c *change) delete(note string, row model.Model) {
	ops, err := c.db.Where(row).Delete()
	c.add(note, ops, err)
}

func (c *change) mutate(note string, row model.Model, field any, mutator ovsdb.Mutator, value any) {
	ops, err := c.db.Where(row).Mutate(row, model.Mutation{Field: field, Mutator: mutator, Value: value})
	c.add(note, ops, err)
}

func (p *programmer) Apply(ctx context.Context, o netapi.Owner, nats []netapi.NAT, lbs []netapi.LB) error {
	return p.apply(ctx, o, netapi.NATPlan{Wanted: nats, DryRun: p.config().DryRun}, lbs)
}

func (p *programmer) ApplyNATs(ctx context.Context, o netapi.Owner, plan netapi.NATPlan) error {
	var expected string
	switch o.Kind {
	case "InternetGateway":
		expected = ovnnb.NATTypeSNAT
	case "ElasticIP":
		expected = ovnnb.NATTypeDNATAndSNAT
	default:
		return fmt.Errorf("invalid NAT owner %s", o.Value(netapi.WriterProgram))
	}
	for _, row := range plan.Legacy {
		if row.Type != expected || row.Router == "" || row.ExternalIP == "" || row.LogicalIP == "" {
			return fmt.Errorf("invalid legacy NAT for %s", o.Value(netapi.WriterProgram))
		}
	}
	return p.apply(ctx, o, plan, nil)
}

func (p *programmer) apply(ctx context.Context, o netapi.Owner, plan netapi.NATPlan, lbs []netapi.LB) error {
	if p.db == nil {
		return errors.New("no northbound database")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	s, err := readState(ctx, p.db)
	if err != nil {
		return err
	}
	c := &change{db: p.db}
	if err := p.planNATs(c, s, o, plan.Wanted, plan.Legacy); err != nil {
		return err
	}
	if err := planLBs(c, s, o, lbs); err != nil {
		return err
	}
	if c.err != nil {
		return fmt.Errorf("plan the rows of %s: %w", o.Value(netapi.WriterProgram), c.err)
	}
	if len(c.ops) == 0 {
		return nil
	}
	if plan.DryRun {
		for _, note := range c.notes {
			klog.Infof("dry run: %s: would %s", o.Value(netapi.WriterProgram), note)
		}
		return nil
	}
	klog.V(3).Infof("%s: %s", o.Value(netapi.WriterProgram), strings.Join(c.notes, ", "))
	if err := p.db.Transact("netapi-program", c.ops); err != nil {
		return fmt.Errorf("write the rows of %s: %w", o.Value(netapi.WriterProgram), err)
	}
	return nil
}

func (p *programmer) Remove(ctx context.Context, o netapi.Owner) error {
	return p.Apply(ctx, o, nil, nil)
}

// canonical writes an address or a range in one form; a single address has no length.
func canonical(value string) string {
	if prefix, err := netip.ParsePrefix(value); err == nil {
		if prefix.IsSingleIP() {
			return prefix.Addr().String()
		}
		return prefix.Masked().String()
	}
	if address, err := netip.ParseAddr(value); err == nil {
		return address.String()
	}
	return value
}

func conflict(format string, args ...any) error {
	return &netapi.Refusal{Reason: netv1.ReasonAddressInUse, Message: fmt.Sprintf(format, args...)}
}

// The converter accepts plain SNATs and stateful floating IPs. The latter
// may use the default or explicitly set stateless=false. The engine gave
// a VIP a logical port without a MAC.
func engineNAT(row ovnnb.NAT) bool {
	if len(row.ExternalIDs) != 0 || row.Match != "" || row.Priority != 0 ||
		row.AllowedExtIPs != nil || row.ExemptedExtIPs != nil || row.ExternalPortRange != "" {
		return false
	}
	switch row.Type {
	case ovnnb.NATTypeSNAT:
		// canonical masks host bits, but the converter never accepts such a source.
		if prefix, err := netip.ParsePrefix(row.LogicalIP); err == nil && prefix != prefix.Masked() {
			return false
		}
		return len(row.Options) == 0 && row.LogicalPort == nil && row.ExternalMAC == nil
	case ovnnb.NATTypeDNATAndSNAT:
		if len(row.Options) != 0 && (len(row.Options) != 1 || row.Options["stateless"] != "false") {
			return false
		}
		if row.LogicalPort == nil {
			return row.ExternalMAC == nil
		}
		if *row.LogicalPort == "" {
			return false
		}
		if row.ExternalMAC == nil {
			return true
		}
		mac, err := net.ParseMAC(*row.ExternalMAC)
		return err == nil && len(mac) == 6
	default:
		return false
	}
}

// Check both a saved tuple and an exact match found without conversion
// evidence. Updating a row shared by two routers would change both.
func (s *state) checkAdoption(router *ovnnb.LogicalRouter, row ovnnb.NAT) error {
	if !engineNAT(row) || row.GatewayPort != nil && !slices.Contains(router.Ports, *row.GatewayPort) {
		return conflict("%s NAT %s of %s for %s on router %s does not match an engine rule", row.Type, row.UUID, row.ExternalIP, row.LogicalIP, router.Name)
	}
	for _, other := range s.routers {
		if other.UUID != router.UUID && slices.Contains(other.Nat, row.UUID) {
			return conflict("NAT %s is attached to both %s and %s", row.UUID, router.Name, other.Name)
		}
	}
	return nil
}

// A floating IP can be retargeted only from our own row or the saved
// translation. Scan the whole router so a second match cannot be hidden
// by the order of its NAT references.
func findNAT(s *state, router *ovnnb.LogicalRouter, o netapi.Owner, want netapi.NAT, wanted []netapi.NAT, legacy, taken map[string]bool) (*ovnnb.NAT, error) {
	var match *ovnnb.NAT
	for _, uuid := range router.Nat {
		row, ok := s.nats[uuid]
		if !ok {
			return nil, fmt.Errorf("router %s references missing NAT %s", router.Name, uuid)
		}
		if taken[uuid] || row.Type != want.Type || canonical(row.ExternalIP) != canonical(want.ExternalIP) {
			continue
		}
		mine := ownedBy(row.ExternalIDs, o) || legacy[uuid]
		if canonical(row.LogicalIP) != canonical(want.LogicalIP) {
			if want.Type != ovnnb.NATTypeDNATAndSNAT {
				continue
			}
			if !mine || slices.ContainsFunc(wanted, func(n netapi.NAT) bool {
				return n.Router == router.Name && n.Type == row.Type && canonical(n.LogicalIP) == canonical(row.LogicalIP)
			}) {
				return nil, conflict("%s on router %s already leads to %s", want.ExternalIP, router.Name, row.LogicalIP)
			}
		} else if !mine {
			if netapi.Owned(row.ExternalIDs) {
				return nil, conflict("NAT of %s for %s on router %s belongs to %s", want.ExternalIP, want.LogicalIP, router.Name, row.ExternalIDs[netapi.OwnerKey])
			}
			if err := s.checkAdoption(router, row); err != nil {
				return nil, err
			}
		}
		if match != nil {
			return nil, conflict("multiple %s rows for %s on router %s match %s", want.Type, want.ExternalIP, router.Name, want.LogicalIP)
		}
		match = &row
	}
	return match, nil
}

func (p *programmer) natGatewayPort(router *ovnnb.LogicalRouter, owner netapi.Owner, external string) (string, error) {
	// RouterPorts creates a gateway's own router directly in OVN. It has no Vpc
	// record, and its external leg can be a transit network outside the NAT pool.
	if router.ExternalIDs[netapi.OwnerKey] == owner.Value(netapi.WriterRouterPorts) {
		port, err := p.db.GetLogicalRouterPort(router.Name+"-"+external, false)
		if err != nil {
			return "", err
		}
		if !slices.Contains(router.Ports, port.UUID) {
			return "", fmt.Errorf("port %s is not attached to router %s", port.Name, router.Name)
		}
		return port.UUID, nil
	}
	handoff := route.IsTransit(external)
	if p.gatewayPort == nil {
		if handoff {
			return "", fmt.Errorf("handoff router %s requires a gateway port resolver", router.Name)
		}
		return "", nil
	}
	id, err := p.gatewayPort(router.Name, external)
	if err == nil && handoff {
		port, err := p.db.GetLogicalRouterPort(router.Name+"-"+external, false)
		if err != nil {
			return "", err
		}
		if id == "" || id != port.UUID || !slices.Contains(router.Ports, id) {
			return "", fmt.Errorf("missing handoff gateway port on %s", router.Name)
		}
	}
	return id, err
}

// Resolve each saved tuple even on withdrawal. Silently skipping a policy
// rule or choosing one of two matches would let the caller release an
// address while its old translation could still be active.
func (s *state) legacyNATs(legacy []netapi.NAT) (map[string]bool, error) {
	rows := map[string]bool{}
	for _, old := range legacy {
		router, ok := s.router(old.Router)
		if !ok {
			continue
		}
		found := false
		for _, uuid := range router.Nat {
			row, ok := s.nats[uuid]
			if !ok {
				return nil, fmt.Errorf("router %s references missing NAT %s", router.Name, uuid)
			}
			if row.Type != old.Type || canonical(row.ExternalIP) != canonical(old.ExternalIP) || canonical(row.LogicalIP) != canonical(old.LogicalIP) {
				continue
			}
			if found {
				return nil, conflict("multiple %s rows of %s for %s on router %s", old.Type, old.ExternalIP, old.LogicalIP, old.Router)
			}
			found = true
			if netapi.Owned(row.ExternalIDs) {
				if _, _, err := netapi.ParseOwner(row.ExternalIDs[netapi.OwnerKey]); err != nil {
					return nil, conflict("NAT %s on router %s has an invalid owner", uuid, old.Router)
				}
				continue
			}
			// ovn-nbctl writes the stateful default explicitly. Normalize
			// only this copy of an exact converted SNAT tuple. Without saved
			// evidence an unowned SNAT must still match the engine's empty
			// options, and any additional option still prevents adoption.
			if row.Type == ovnnb.NATTypeSNAT && len(row.Options) == 1 && row.Options["stateless"] == "false" {
				row.Options = nil
			}
			if err := s.checkAdoption(router, row); err != nil {
				return nil, err
			}
			rows[uuid] = true
		}
	}
	return rows, nil
}

func (p *programmer) planNATs(c *change, s *state, o netapi.Owner, wanted, legacy []netapi.NAT) error {
	oldRows, err := s.legacyNATs(legacy)
	if err != nil {
		return err
	}
	taken := map[string]bool{}
	seen := map[netapi.NAT]bool{}
	for _, want := range wanted {
		if seen[want] {
			continue
		}
		seen[want] = true
		router, ok := s.router(want.Router)
		if !ok {
			return fmt.Errorf("no logical router %s", want.Router)
		}
		gatewayPort, err := p.natGatewayPort(router, o, want.ExternalNetwork)
		if err != nil {
			return fmt.Errorf("gateway port of router %s to %s: %w", want.Router, want.ExternalNetwork, err)
		}
		row, err := findNAT(s, router, o, want, wanted, oldRows, taken)
		if err != nil {
			return err
		}
		note := fmt.Sprintf("%s NAT of %s for %s on router %s", want.Type, want.ExternalIP, want.LogicalIP, want.Router)
		if row == nil {
			row = &ovnnb.NAT{
				UUID: ovsclient.NamedUUID(), Type: want.Type, ExternalIP: want.ExternalIP, LogicalIP: want.LogicalIP,
				ExternalIDs: o.ExternalIDs(netapi.WriterProgram),
			}
			if want.LogicalPort != "" {
				row.LogicalPort, row.ExternalMAC = &want.LogicalPort, &want.LogicalMAC
			}
			if gatewayPort != "" {
				row.GatewayPort = &gatewayPort
			}
			c.create("add "+note, row)
			c.mutate("attach "+note, router, &router.Nat, ovsdb.MutateOperationInsert, []string{row.UUID})
			continue
		}
		taken[row.UUID] = true
		updateNAT(c, *row, o, want, gatewayPort, note)
	}

	for i := range s.routers {
		router := &s.routers[i]
		for _, uuid := range router.Nat {
			if row, ok := s.nats[uuid]; ok && !taken[uuid] && (ownedBy(row.ExternalIDs, o) || oldRows[uuid]) {
				c.mutate(fmt.Sprintf("remove %s NAT of %s for %s from router %s", row.Type, row.ExternalIP, row.LogicalIP, router.Name),
					router, &router.Nat, ovsdb.MutateOperationDelete, []string{uuid})
			}
		}
	}
	return nil
}

func updateNAT(c *change, row ovnnb.NAT, o netapi.Owner, want netapi.NAT, gatewayPort, note string) {
	var fields []any
	if ids := withOwner(row.ExternalIDs, o); !maps.Equal(ids, row.ExternalIDs) {
		row.ExternalIDs = ids
		fields = append(fields, &row.ExternalIDs)
	}
	if canonical(row.LogicalIP) != canonical(want.LogicalIP) {
		row.LogicalIP = want.LogicalIP
		fields = append(fields, &row.LogicalIP)
	}
	if want.Type == ovnnb.NATTypeDNATAndSNAT {
		var port, mac *string
		if want.LogicalPort != "" {
			port, mac = &want.LogicalPort, &want.LogicalMAC
		}
		if !equalString(row.LogicalPort, port) {
			row.LogicalPort = port
			fields = append(fields, &row.LogicalPort)
		}
		if !equalString(row.ExternalMAC, mac) {
			row.ExternalMAC = mac
			fields = append(fields, &row.ExternalMAC)
		}
	}
	if route.IsTransit(want.ExternalNetwork) && row.Options["stateless"] == "true" {
		row.Options = maps.Clone(row.Options)
		delete(row.Options, "stateless")
		fields = append(fields, &row.Options)
	}
	// A router that does not need a gateway port yet keeps the one of the row.
	if gatewayPort != "" && !equalString(row.GatewayPort, &gatewayPort) {
		row.GatewayPort = &gatewayPort
		fields = append(fields, &row.GatewayPort)
	}
	if len(fields) != 0 {
		c.update("change "+note, &row, fields...)
	}
}

func equalString(a, b *string) bool {
	return a == b || a != nil && b != nil && *a == *b
}

func withOwner(externalIDs map[string]string, o netapi.Owner) map[string]string {
	ids := maps.Clone(externalIDs)
	if ids == nil {
		ids = map[string]string{}
	}
	ids[netapi.OwnerKey] = o.Value(netapi.WriterProgram)
	return ids
}

// serviceLoadBalancer is the name of a load balancer that the engine keeps for the Services
// of a router.
var serviceLoadBalancer = regexp.MustCompile(`-(tcp|udp|sctp)(-sess|-session)?-load(balancer)?$`)

func ofServices(lb ovnnb.LoadBalancer) bool {
	if serviceLoadBalancer.MatchString(lb.Name) {
		return true
	}
	return slices.ContainsFunc(slices.Collect(maps.Keys(lb.ExternalIDs)), func(key string) bool {
		return strings.HasPrefix(key, ovs.LoadBalancerVipOwnerKeyPrefix)
	})
}

// attached says whether the row serves the router of the wanted LB, or without one a switch.
func attached(s *state, uuid string, want netapi.LB) bool {
	if want.Router != "" {
		router, ok := s.router(want.Router)
		return ok && slices.Contains(router.LoadBalancer, uuid)
	}
	return slices.ContainsFunc(s.switches, func(ls ovnnb.LogicalSwitch) bool {
		return slices.Contains(want.Switches, ls.Name) && slices.Contains(ls.LoadBalancer, uuid)
	})
}

// findLB returns the row that serves the frontend of the wanted LB: an own one, or a row of
// the engine that has only this address and no Service.
func findLB(s *state, o netapi.Owner, want netapi.LB, protocol string, taken map[string]bool) (*ovnnb.LoadBalancer, error) {
	var adopt *ovnnb.LoadBalancer
	var other error
	for i := range s.lbs {
		row := s.lbs[i]
		if _, ok := row.Vips[want.VIP]; !ok || taken[row.UUID] || row.Protocol == nil || *row.Protocol != protocol {
			continue
		}
		switch {
		case ownedBy(row.ExternalIDs, o):
			return &row, nil
		case netapi.Owned(row.ExternalIDs):
			if attached(s, row.UUID, want) {
				other = conflict("%s/%s belongs to %s", want.VIP, want.Protocol, row.ExternalIDs[netapi.OwnerKey])
			}
		case len(row.Vips) == 1 && !ofServices(row) && attached(s, row.UUID, want):
			adopt = &row
		}
	}
	if other != nil {
		return nil, other
	}
	return adopt, nil
}

func planLBs(c *change, s *state, o netapi.Owner, wanted []netapi.LB) error {
	taken := map[string]bool{}
	seen := map[string]bool{}
	for _, want := range wanted {
		protocol := strings.ToLower(want.Protocol)
		if seen[want.VIP+"/"+protocol] {
			return fmt.Errorf("%s/%s is wanted twice", want.VIP, want.Protocol)
		}
		seen[want.VIP+"/"+protocol] = true

		row, err := findLB(s, o, want, protocol, taken)
		if err != nil {
			return err
		}
		note := fmt.Sprintf("load balancer %s/%s", want.VIP, want.Protocol)
		created := row == nil
		if created {
			row = &ovnnb.LoadBalancer{
				UUID:        ovsclient.NamedUUID(),
				Name:        strings.Join([]string{"netapi", o.Kind, o.Namespace, o.Name, protocol, want.VIP}, "/"),
				Protocol:    &protocol,
				ExternalIDs: map[string]string{"vendor": util.VendorTag},
			}
		} else {
			taken[row.UUID] = true
		}
		if err := planLB(c, s, o, want, *row, created, note); err != nil {
			return err
		}
	}

	for i := range s.lbs {
		row := &s.lbs[i]
		if taken[row.UUID] || !ownedBy(row.ExternalIDs, o) {
			continue
		}
		if err := planAttachments(c, s, row.UUID, netapi.LB{}, "load balancer "+row.Name); err != nil {
			return err
		}
		c.delete("delete load balancer "+row.Name, row)
	}
	return nil
}

func backendsOf(want netapi.LB) string {
	backends := make([]string, 0, len(want.Backends))
	for _, b := range want.Backends {
		backends = append(backends, net.JoinHostPort(b.Address, strconv.Itoa(int(b.Port))))
	}
	slices.Sort(backends)
	return strings.Join(slices.Compact(backends), ",")
}

func sameBackends(a, b string) bool {
	split := func(s string) []string {
		parts := strings.Split(s, ",")
		slices.Sort(parts)
		return parts
	}
	return slices.Equal(split(a), split(b))
}

func bracket(address string) string {
	if strings.Contains(address, ":") {
		return "[" + address + "]"
	}
	return address
}

// mappingsOf tells OVN from which port and address it checks each backend.
func mappingsOf(want netapi.LB) map[string]string {
	mappings := map[string]string{}
	if want.Check == nil {
		return mappings
	}
	for _, b := range want.Backends {
		if source := want.Check.SourceIP[b.Address]; source != "" && b.LogicalPort != "" {
			mappings[bracket(b.Address)] = b.LogicalPort + ":" + bracket(source)
		}
	}
	return mappings
}

// optionsOf sets the options that the programmer manages and keeps every other.
func optionsOf(current map[string]string, want netapi.LB, protocol string) map[string]string {
	options := maps.Clone(current)
	if options == nil {
		options = map[string]string{}
	}
	delete(options, "affinity_timeout")
	delete(options, "ct_flush")
	switch {
	case want.ClientIPAffinity:
		options["affinity_timeout"] = strconv.Itoa(util.DefaultServiceSessionStickinessTimeout)
	case protocol == ovnnb.LoadBalancerProtocolUDP:
		options["ct_flush"] = "true"
	}
	return options
}

func planLB(c *change, s *state, o netapi.Owner, want netapi.LB, row ovnnb.LoadBalancer, created bool, note string) error {
	var fields []any
	if ids := withOwner(row.ExternalIDs, o); !maps.Equal(ids, row.ExternalIDs) {
		row.ExternalIDs = ids
		fields = append(fields, &row.ExternalIDs)
	}
	if backends := backendsOf(want); created || !sameBackends(row.Vips[want.VIP], backends) {
		row.Vips = map[string]string{want.VIP: backends}
		fields = append(fields, &row.Vips)
	}
	if options := optionsOf(row.Options, want, strings.ToLower(want.Protocol)); !maps.Equal(options, row.Options) {
		row.Options = options
		fields = append(fields, &row.Options)
	}
	var selection []ovnnb.LoadBalancerSelectionFields
	if want.ClientIPAffinity {
		selection = []ovnnb.LoadBalancerSelectionFields{ovnnb.LoadBalancerSelectionFieldsIPSrc, ovnnb.LoadBalancerSelectionFieldsIpv6Src}
	}
	if !slices.Equal(slices.Sorted(slices.Values(selection)), slices.Sorted(slices.Values(row.SelectionFields))) {
		row.SelectionFields = selection
		fields = append(fields, &row.SelectionFields)
	}
	if mappings := mappingsOf(want); !maps.Equal(mappings, row.IPPortMappings) {
		row.IPPortMappings = mappings
		fields = append(fields, &row.IPPortMappings)
	}
	if checks := planCheck(c, s, o, want, row, note); !slices.Equal(checks, row.HealthCheck) {
		row.HealthCheck = checks
		fields = append(fields, &row.HealthCheck)
	}

	switch {
	case created:
		c.create("add "+note, &row)
	case len(fields) != 0:
		c.update("change "+note, &row, fields...)
	}
	return planAttachments(c, s, row.UUID, want, note)
}

// planCheck returns the health checks that the row has to hold.
func planCheck(c *change, s *state, o netapi.Owner, want netapi.LB, row ovnnb.LoadBalancer, note string) []string {
	if want.Check == nil {
		return nil
	}
	options := map[string]string{
		"interval":      strconv.Itoa(int(want.Check.Interval)),
		"timeout":       strconv.Itoa(int(want.Check.Timeout)),
		"success_count": strconv.Itoa(int(want.Check.Success)),
		"failure_count": strconv.Itoa(int(want.Check.Failure)),
	}
	for _, uuid := range row.HealthCheck {
		check, ok := s.checks[uuid]
		if !ok || check.Vip != want.VIP {
			continue
		}
		var fields []any
		if ids := withOwner(check.ExternalIDs, o); !maps.Equal(ids, check.ExternalIDs) {
			check.ExternalIDs = ids
			fields = append(fields, &check.ExternalIDs)
		}
		merged := maps.Clone(check.Options)
		if merged == nil {
			merged = map[string]string{}
		}
		maps.Copy(merged, options)
		if !maps.Equal(merged, check.Options) {
			check.Options = merged
			fields = append(fields, &check.Options)
		}
		if len(fields) != 0 {
			c.update("change the health check of "+note, &check, fields...)
		}
		return []string{uuid}
	}
	check := &ovnnb.LoadBalancerHealthCheck{
		UUID: ovsclient.NamedUUID(), Vip: want.VIP, Options: options, ExternalIDs: o.ExternalIDs(netapi.WriterProgram),
	}
	c.create("add the health check of "+note, check)
	return []string{check.UUID}
}

// planAttachments puts the row on the router and the switches of want, and on nothing else.
func planAttachments(c *change, s *state, uuid string, want netapi.LB, note string) error {
	if want.Router != "" {
		if _, ok := s.router(want.Router); !ok {
			return fmt.Errorf("no logical router %s", want.Router)
		}
	}
	for _, name := range want.Switches {
		if !slices.ContainsFunc(s.switches, func(ls ovnnb.LogicalSwitch) bool { return ls.Name == name }) {
			return fmt.Errorf("no logical switch %s", name)
		}
	}
	for i := range s.routers {
		router := &s.routers[i]
		if mutator, ok := attachment(router.LoadBalancer, uuid, router.Name == want.Router); ok {
			c.mutate(fmt.Sprintf("%s %s on router %s", mutator, note, router.Name), router, &router.LoadBalancer, mutator, []string{uuid})
		}
	}
	for i := range s.switches {
		ls := &s.switches[i]
		if mutator, ok := attachment(ls.LoadBalancer, uuid, slices.Contains(want.Switches, ls.Name)); ok {
			c.mutate(fmt.Sprintf("%s %s on switch %s", mutator, note, ls.Name), ls, &ls.LoadBalancer, mutator, []string{uuid})
		}
	}
	return nil
}

func attachment(current []string, uuid string, want bool) (ovsdb.Mutator, bool) {
	switch {
	case want == slices.Contains(current, uuid):
		return "", false
	case want:
		return ovsdb.MutateOperationInsert, true
	default:
		return ovsdb.MutateOperationDelete, true
	}
}

func (p *programmer) Health(ctx context.Context, o netapi.Owner) (map[string]netapi.HealthCount, error) {
	if p.db == nil {
		return nil, errors.New("no northbound database")
	}
	s, err := readState(ctx, p.db)
	if err != nil {
		return nil, err
	}
	var monitors []ovnsb.ServiceMonitor
	if p.monitors != nil {
		if monitors, err = p.monitors.ListServiceMonitors(); err != nil {
			return nil, fmt.Errorf("read the service monitors: %w", err)
		}
	}
	counts := map[string]netapi.HealthCount{}
	for _, row := range s.lbs {
		if !ownedBy(row.ExternalIDs, o) || row.Protocol == nil {
			continue
		}
		for vip, backends := range row.Vips {
			count := netapi.HealthCount{}
			for backend := range strings.SplitSeq(backends, ",") {
				if backend == "" {
					continue
				}
				count.Total++
				if healthy(row, backend, monitors) {
					count.Healthy++
				}
			}
			counts[vip+"/"+strings.ToUpper(*row.Protocol)] = count
		}
	}
	return counts, nil
}

// healthy says whether OVN sends to the backend. It does so to every backend that no check
// covers.
func healthy(row ovnnb.LoadBalancer, backend string, monitors []ovnsb.ServiceMonitor) bool {
	address, port, err := net.SplitHostPort(backend)
	if err != nil {
		return false
	}
	mapping, checked := row.IPPortMappings[bracket(address)]
	if !checked || len(row.HealthCheck) == 0 {
		return true
	}
	logicalPort, _, _ := strings.Cut(mapping, ":")
	return slices.ContainsFunc(monitors, func(m ovnsb.ServiceMonitor) bool {
		return canonical(m.IP) == canonical(address) && strconv.Itoa(m.Port) == port && m.LogicalPort == logicalPort &&
			m.Protocol != nil && *m.Protocol == *row.Protocol &&
			m.Status != nil && *m.Status == ovnsb.ServiceMonitorStatusOnline
	})
}
