package edge

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	"github.com/cloudyfolks-io/fabric/pkg/handoff/claims"
	"github.com/cloudyfolks-io/fabric/pkg/handoff/ovsdb"
)

// Advertisement is a single unambiguous BGP path. Chassis identifies the
// peer, not the gateway currently hosting the edge itself.
type Advertisement struct {
	NextHop, Chassis string
	// Service is set only by the independent Service election verifier.
	// Its next hop identifies a speaker, never a forwarding destination.
	Service bool
	// Frontend is independently read from the Service API for this round.
	Frontend *claims.Owner
}

// Snapshot contains a consistent northbound read and its validated graph.
type Snapshot struct {
	cfg          Config
	state        snapshot
	sw           row
	plan         plan
	serviceOwner string
	// The only revision a later Check may accept.
	expected string
	// The projection of the last successful Sync, from evidence that its
	// caller had just read. Nil before.
	synced *projection
	// The sequence number that follows the write of that Sync, if it wrote.
	advanced int64
	version  ovsdb.Version
}

// project intersects BGP, live chassisredirect bindings, the CGNAT transit
// and authoritative NB ownership. Withdraw rejected paths independently so a
// tenant being reconciled cannot block other VPCs or leave stale access open.
func (v *Snapshot) project(routes map[string]Advertisement, owners map[string]string) []binding {
	s, c := v.state, v.cfg
	byHop := map[string]binding{}
	hops, macs, routers := map[string]int{}, map[string]int{}, map[string]int{}
	for _, r := range s[router] {
		for _, id := range r["ports"] {
			port := s[lrp][id]
			name := port.one("name")
			peer := v.plan.peers[name]
			if peer == "" {
				continue
			}
			mac := port.one("mac")
			macs[strings.ToLower(mac)]++
			routers[r.one("name")]++
			for _, network := range port["networks"] {
				p, err := netip.ParsePrefix(network)
				if err != nil {
					continue
				}
				hop := p.Addr().String()
				hops[hop]++
				byHop[hop] = binding{NextHop: hop, Port: name, Peer: peer, Router: r.one("name"), MAC: mac}
			}
		}
	}
	natted := map[string]bool{}
	for _, n := range s[nat] {
		natted[n.one("external_ip")] = true
	}
	listeners := map[string]bool{}
	for _, balancer := range s[lb] {
		for key := range balancer {
			if vip, ok := strings.CutPrefix(key, "vips:"); ok {
				ip, _, _ := strings.Cut(vip, ":")
				listeners[ip] = true
			}
		}
	}
	var active []binding
	for _, ip := range slices.Sorted(maps.Keys(routes)) {
		ad := routes[ip]
		if ad.Service || c.Service != nil && ip == c.Service.IP {
			continue
		}
		b, ok := byHop[ad.NextHop]
		if !ok || hops[b.NextHop] != 1 || macs[b.MAC] != 1 || routers[b.Router] != 1 ||
			!slices.Contains(c.Chassis, ad.Chassis) || owners[b.Port] != ad.Chassis {
			continue
		}
		b.IP, b.LoadBalancer = ip, !natted[ip]
		b.PortForward = natted[ip] && listeners[ip]
		if c.validateBindings([]binding{b}) == nil && c.checkBinding(s, b, ad.Frontend) == nil {
			active = append(active, b)
		}
	}
	return active
}

func (v *Snapshot) barrier() (int64, error) {
	if len(v.state[global]) == 1 {
		for _, r := range v.state[global] {
			if cfg, err := strconv.ParseInt(r.one("nb_cfg"), 10, 64); err == nil && cfg > 0 {
				return cfg, nil
			}
		}
	}
	return 0, errors.New("missing or invalid NB_Global.nb_cfg barrier")
}

func writerID(writer string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(writer)))
}

// ErrProjectionChanged signals a concurrent withdrawal or new route.
var ErrProjectionChanged = errors.New("tenant ownership or advertised routes changed after synchronization")

// Check needs a fresh NB snapshot started after Sync, including on a no-op.
// Compare it with newly observed BGP and SB ownership before granting any
// permit. This is also the only verification of the revision Sync wrote.
//
// ErrProjectionChanged with a sequence number means that the graph is exactly
// what Sync established, and only the tenants or routes have changed since the
// evidence for it. Then a permit that ends within its full length from BEFORE
// that evidence still outlasts no withdrawal by more than that length, like one
// from just before a change. There is no service owner if its part changed.
func (v *Snapshot) Check(current *Snapshot, writer string, routes map[string]Advertisement, owners map[string]string) (int64, error) {
	v.serviceOwner = ""
	if writer == "" {
		return 0, errors.New("missing lease writer identity")
	}
	if v.expected == "" || current.plan.revision != v.expected {
		return 0, errors.New("handoff revision changed before verification")
	}
	preferred := v.plan.preferred
	if v.synced != nil {
		preferred = v.synced.preferred
	}
	if current.plan.writer != writerID(writer) || current.plan.preferred != preferred {
		return 0, errors.New("edge writer or gateway preference changed after synchronization")
	}
	sameService := current.plan.service == current.projectService(routes, owners)
	if sameService && slices.Equal(current.plan.bindings, current.project(routes, owners)) {
		return v.confirm(current)
	}
	if v.synced == nil || current.plan.service != v.synced.service || !slices.Equal(current.plan.bindings, v.synced.bindings) {
		return 0, ErrProjectionChanged
	}
	seq, err := v.confirm(current)
	if err != nil {
		return 0, err
	}
	if !sameService {
		v.serviceOwner = ""
	}
	return seq, ErrProjectionChanged
}

// Promote changes OVN's preferred DC chassis under a new lease tenure.
// A successful write grants no forwarding permission. Wait for the new SB
// binding and a separately verified synchronization before opening the wire.
func (v *Snapshot) Promote(ctx context.Context, db, writer, local string) error {
	v.serviceOwner = ""
	if writer == "" || !slices.Contains(v.cfg.Chassis, local) {
		return errors.New("promotion requires a lease writer and a configured gateway")
	}
	next := v.plan.projection
	// Promotion grants no service rights. A fresh election, SB binding
	// and a separate Sync must first agree on the new DC chassis.
	next.service = serviceBinding{}
	next.preferred, next.writer, next.revision = local, writerID(writer), rand.Text()
	return v.write(ctx, db, "--wait=sb", next)
}

// Sync may be called only after acquiring or renewing the lease. A new
// tenure must use a fresh writer nonce even if the same chassis takes over.
// A promotion always changes the revision, including when routes agree.
// Success alone grants nothing, only a Check of a later snapshot does. The
// databases still compute the flows of a write when it returns. The sequence
// number from Check covers it, and a permit must wait for a chassis to reach it.
func (v *Snapshot) Sync(ctx context.Context, db, writer string, routes map[string]Advertisement, owners map[string]string) error {
	v.serviceOwner = ""
	if writer == "" {
		return errors.New("missing lease writer identity")
	}
	next := projection{
		writer: writerID(writer), preferred: v.plan.preferred,
		bindings: v.project(routes, owners),
		service:  v.projectService(routes, owners),
	}
	// OVN moves the edge off a dead chassis by itself, and would move it back
	// as soon as that one returns. That closes the link for another full
	// reservation, so prefer the chassis that has the edge now.
	if holder := owners[v.cfg.Name+"-dc"]; slices.Contains(v.cfg.Chassis, holder) {
		next.preferred = holder
	}
	v.synced = nil
	if v.plan.writer == next.writer && v.plan.preferred == next.preferred && v.plan.service == next.service && slices.Equal(v.plan.bindings, next.bindings) {
		v.synced = &next
		return nil
	}
	next.revision = rand.Text()
	err := v.write(ctx, db, "--wait=none", next)
	if err == nil {
		v.advanced, err = ovsdb.Advance(ctx, db)
	}
	if err != nil {
		v.expected = ""
		return err
	}
	v.synced = &next
	return nil
}

// A wait-until alone checks only nbctl's local IDL. Removing a map key
// before setting its replacement makes the IDL issue a zero-timeout OVSDB
// wait on the entire original external_ids map, in the same transaction.
// On a conflict nbctl retries and the revision guard fails closed.
func revisionGuard(port row) []string {
	return append(guard(lsp, port, revisionKey), "--", "remove", lsp, port.one("_uuid"), "external_ids", strings.TrimPrefix(revisionKey, "external_ids:"))
}

func (v *Snapshot) updateArgs(next projection) []string {
	c, s := v.cfg, v.state
	attachment, _ := s.named(lsp, c.TransitSwitch+"-"+c.Name)
	args := revisionGuard(attachment)
	encoded := c.build(v.plan.wire, next)
	args = append(args, "--", "set", lsp, attachment.one("_uuid"))
	fields := row{
		revisionKey: {next.revision}, writerKey: {next.writer}, bindingsKey: encoded.attachment[bindingsKey], preferredKey: {encoded.preferred},
	}
	if c.Service != nil {
		fields[serviceKey] = encoded.attachment[serviceKey]
	}
	args = append(args, assignments(fields)...)
	if v.plan.preferred != encoded.preferred {
		for _, obj := range encoded.parts[:encoded.dynamicStart] {
			if obj.table != gateway {
				continue
			}
			current, _ := s.named(gateway, obj.fields.one("name"))
			if priority := obj.fields.one("priority"); priority != current.one("priority") {
				args = append(args, guard(gateway, current, ownerID, "priority")...)
				args = append(args, "--", "set", gateway, current.one("_uuid"), "priority="+priority)
			}
		}
	}
	if slices.Equal(v.plan.bindings, next.bindings) && v.plan.service == next.service &&
		(c.Service == nil || v.plan.preferred == encoded.preferred) {
		return args
	}

	// All children in the replaced sets are private to the edge. Replacing
	// their parent references garbage-collects the old rows atomically. Keep
	// the router, both LRPs, gateway election, switches and patch ports alive.
	proxy, _ := s.named(lsp, c.dc()+"-"+c.Name)
	args = append(args, guard(ls, v.sw, "ports", "acls")...)
	args = append(args, "--", "remove", lsp, proxy.one("_uuid"), "options", "arp_proxy")
	if value := encoded.proxy.one("options:arp_proxy"); value != "" {
		args = append(args, "--", "set", lsp, proxy.one("_uuid"), "options:arp_proxy="+strconv.Quote(value))
	}
	for _, obj := range encoded.parts[encoded.dynamicStart:] {
		if obj.table == router {
			lr, _ := s.named(router, obj.fields.one("name"))
			args = append(args, guard(router, lr, ownerID, "ports", "policies", "static_routes")...)
			args = append(args, "--", "set", router, lr.one("_uuid"))
			fields := row{partID: obj.fields[partID], "static_routes": obj.fields["static_routes"], "policies": obj.fields["policies"]}
			if chassis := obj.fields.one("options:chassis"); chassis != "" {
				fields["options:chassis"] = []string{chassis}
			}
			args = append(args, assignments(fields)...)
			continue
		}
		args = append(args, "--", "--id=@"+obj.fields.one(partID), "create", obj.table)
		args = append(args, assignments(obj.fields)...)
	}
	return append(args, "--", "remove", ls, v.sw.one("_uuid"), "acls", strings.Join(v.sw["acls"], ","),
		"--", "add", ls, v.sw.one("_uuid"), "acls", strings.Join(encoded.transitACLs, ","))
}

// Advanced is the least sequence number that covers the write of the last Sync,
// or zero without one. The number from any later Check can be older.
func (v *Snapshot) Advanced() int64 { return v.advanced }

func (v *Snapshot) write(ctx context.Context, db, wait string, next projection) error {
	v.expected = ""
	if _, err := nb(ctx, db, append([]string{wait}, v.updateArgs(next)...)...); err != nil {
		return err
	}
	v.expected = next.revision
	return nil
}
