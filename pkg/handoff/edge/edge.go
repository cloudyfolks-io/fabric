package edge

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/cloudyfolks-io/fabric/pkg/handoff/ovsdb"
)

// inspect distinguishes a safe initial state from an exact, previously
// prepared handoff. Refuse adoption, partial ownership and in-place changes.
func (c Config) inspect(s snapshot) (plan, row, bool, error) {
	sw, err := s.named(ls, c.TransitSwitch)
	if err != nil {
		return plan{}, nil, false, err
	}
	wire, peers, err := c.transit(s, sw)
	if err != nil {
		return plan{}, nil, false, err
	}
	p, err := c.installedPlan(s, sw)
	if err != nil {
		return plan{}, nil, false, err
	}
	if p.wire == "" {
		p = c.build(wire, projection{revision: rand.Text(), writer: "prepare"})
	} else if wire != p.wire {
		return plan{}, nil, false, errors.New("changed transit localnet")
	}
	p.peers = peers
	return c.inspectGraph(s, sw, p)
}

// Read the original projection, including the then-current tenant patch
// names. Neither withdrawal nor replacement relies on a deleted VPC.
func (c Config) installedPlan(s snapshot, sw row) (plan, error) {
	port, err := s.named(lsp, c.TransitSwitch+"-"+c.Name)
	if err != nil {
		return plan{}, err
	}
	if port == nil {
		return c.build("", projection{}), nil
	}
	wire := port.one(wireKey)
	saved := projection{writer: port.one(writerKey), revision: port.one(revisionKey), preferred: port.one(preferredKey)}
	if c.Service != nil && (json.Unmarshal([]byte(port.one(serviceKey)), &saved.service) != nil || !saved.service.valid(c)) {
		return plan{}, errors.New("invalid or missing handoff service projection")
	}
	if sw == nil || sw.one(ownerID) != "" || !identifier.MatchString(wire) ||
		!slices.Contains(c.Chassis, saved.preferred) || !identifier.MatchString(saved.writer) || !identifier.MatchString(saved.revision) ||
		json.Unmarshal([]byte(port.one(bindingsKey)), &saved.bindings) != nil {
		return plan{}, errors.New("invalid or missing handoff projection")
	}
	if err := c.validateBindings(saved.bindings); err != nil {
		return plan{}, err
	}
	return c.build(wire, saved), nil
}

func (c Config) inspectWithdrawal(s snapshot) (row, bool, error) {
	sw, err := s.named(ls, c.TransitSwitch)
	if err != nil {
		return nil, false, err
	}
	p, err := c.installedPlan(s, sw)
	if err != nil {
		return nil, false, err
	}
	_, _, installed, err := c.inspectGraph(s, sw, p)
	return sw, installed, err
}

func (c Config) inspectGraph(s snapshot, sw row, p plan) (plan, row, bool, error) {
	installed := false
	for _, obj := range p.parts {
		name := obj.fields.one("name")
		if name == "" {
			continue
		}
		existing, err := s.named(obj.table, name)
		if err != nil {
			return plan{}, nil, false, err
		}
		if existing != nil {
			if existing.one(ownerID) != c.Name {
				return plan{}, nil, false, fmt.Errorf("foreign %s %s", obj.table, name)
			}
			installed = true
		}
	}
	if err := p.verify(c.Name, s, sw, installed); err != nil {
		return plan{}, nil, false, err
	}
	// A second reference would keep an owned child alive after teardown.
	// Refuse a partial deletion even with an otherwise intact parent.
	for _, parent := range s[router] {
		if parent.one(ownerID) == c.Name {
			continue
		}
		for column, table := range map[string]string{"ports": lrp, "static_routes": route, "policies": policy} {
			for _, id := range parent[column] {
				if s[table][id].one(ownerID) == c.Name {
					return plan{}, nil, false, fmt.Errorf("edge %s shared with router %s", table, parent.one("name"))
				}
			}
		}
	}
	for _, parent := range s[ls] {
		if parent.one(ownerID) == c.Name {
			continue
		}
		for _, id := range parent["ports"] {
			port := s[lsp][id]
			if port.one(ownerID) == c.Name && (parent.one("name") != c.TransitSwitch || port.one("name") != c.TransitSwitch+"-"+c.Name) {
				return plan{}, nil, false, fmt.Errorf("edge port shared with switch %s", parent.one("name"))
			}
		}
		if parent.one("name") != c.TransitSwitch {
			for _, id := range parent["acls"] {
				if s[acl][id].one(ownerID) == c.Name {
					return plan{}, nil, false, fmt.Errorf("edge ACL shared with switch %s", parent.one("name"))
				}
			}
		}
	}
	return p, sw, installed, nil
}

func guard(table string, record row, columns ...string) []string {
	args := []string{"--", "wait-until", table, record.one("_uuid")}
	for _, col := range columns {
		value := strings.Join(record[col], ",")
		if value == "" {
			value = "[]"
		}
		args = append(args, col+"="+value)
	}
	return args
}

// Prepare writes all rows and attaches the port and ACLs in one transaction.
// Wait for a hypervisor barrier before returning, including on an idempotent retry.
func (c Config) Prepare(ctx context.Context, db string) error {
	s, err := c.read(ctx, db)
	if err != nil {
		return err
	}
	p, sw, installed, err := c.inspect(s)
	if err != nil {
		return err
	}
	if installed && (p.writer != "prepare" || p.preferred != c.Chassis[0] || len(p.bindings) > 0 || p.service.Owner != "") {
		// Maintenance also begins with a fresh, empty projection.
		current := &Snapshot{cfg: c, state: s, sw: sw, plan: p}
		if err := current.write(ctx, db, "--wait=sb", projection{writer: "prepare", revision: rand.Text(), preferred: c.Chassis[0]}); err != nil {
			return err
		}
	}
	args := []string{"--wait=hv"}
	if !installed {
		args = append(args, guard(ls, sw, "ports", "acls")...)
		for _, obj := range p.parts {
			args = append(args, "--")
			if obj.table != router && obj.table != ls {
				args = append(args, "--id=@"+obj.fields.one(partID))
			}
			args = append(args, "create", obj.table)
			args = append(args, assignments(obj.fields)...)
		}
		args = append(args, "--", "add", ls, sw.one("_uuid"), "ports", p.transitPort,
			"--", "add", ls, sw.one("_uuid"), "acls", strings.Join(p.transitACLs, ","))
	}
	args = append(args, "--", "sync")
	if _, err := nb(ctx, db, args...); err != nil {
		return err
	}
	return c.Verify(ctx, db)
}

// Snapshot reads and verifies the entire owned graph before lease acquisition.
// The immutable revision from this read fences a later Sync.
func (c Config) Snapshot(ctx context.Context, db string) (*Snapshot, error) {
	return c.Refresh(ctx, db, nil)
}

// Refresh is Snapshot for a caller with an earlier one of the same
// configuration. It asks the leader every time, but transfers and verifies
// the graph again only if any northbound row was written since.
func (c Config) Refresh(ctx context.Context, db string, last *Snapshot) (*Snapshot, error) {
	c.Chassis = slices.Clone(c.Chassis)
	c.Pools = slices.Clone(c.Pools)
	if c.Service != nil {
		svc := *c.Service
		c.Service = &svc
	}
	var since ovsdb.Version
	if last != nil {
		since = last.version
	}
	s, version, err := c.readSince(ctx, db, since)
	if err != nil {
		return nil, err
	}
	if s == nil {
		// Never share the outcome of an earlier Sync or Check.
		view := &Snapshot{cfg: last.cfg, state: last.state, sw: last.sw, plan: last.plan, expected: last.plan.revision, version: version}
		view.serviceOwner = view.verifiedServiceOwner()
		return view, nil
	}
	p, sw, installed, err := c.inspect(s)
	if err != nil {
		return nil, err
	}
	if !installed {
		return nil, errors.New("edge has not been prepared")
	}
	view := &Snapshot{cfg: c, state: s, sw: sw, plan: p, expected: p.revision, version: version}
	view.serviceOwner = view.verifiedServiceOwner()
	return view, nil
}

// Verify is read-only. A healthy graph can have zero eligible addresses.
func (c Config) Verify(ctx context.Context, db string) error {
	_, err := c.Snapshot(ctx, db)
	return err
}

// Remove requires the original configuration. Stop renewal and prove all
// trunks closed first. A failed or withdrawn VPC binding does not prevent
// withdrawal of an otherwise intact edge.
func (c Config) Remove(ctx context.Context, db string) error {
	s, err := c.read(ctx, db)
	if err != nil {
		return err
	}
	sw, installed, err := c.inspectWithdrawal(s)
	if err != nil {
		return err
	}
	args := []string{"--wait=hv"}
	if installed {
		// All children are strongly referenced from their parent. Drop only
		// the inspected UUIDs. Never delete or recreate a tenant switch.
		port, _ := s.named(lsp, c.TransitSwitch+"-"+c.Name)
		args = append(args, guard(ls, sw, "ports", "acls")...)
		args = append(args, revisionGuard(port)...)
		args = append(args, "--", "remove", ls, sw.one("_uuid"), "ports", port.one("_uuid"),
			"--", "remove", ls, sw.one("_uuid"), "acls", strings.Join(sw["acls"], ","))
		// inspectWithdrawal matched every owned root and child against the
		// exact plan and excluded references from outside the owned graph.
		for _, table := range []string{ls, router} {
			columns := []string{ownerID, "ports", "acls"}
			if table == router {
				columns = []string{ownerID, "ports", "static_routes", "policies", "nat"}
			}
			for id, parent := range s[table] {
				if parent.one(ownerID) == c.Name {
					args = append(args, guard(table, parent, columns...)...)
					args = append(args, "--", "destroy", table, id)
				}
			}
		}
	}
	args = append(args, "--", "sync")
	if _, err := nb(ctx, db, args...); err != nil {
		return err
	}
	s, err = c.read(ctx, db)
	if err != nil {
		return err
	}
	if _, stillPresent, err := c.inspectWithdrawal(s); err != nil {
		return err
	} else if stillPresent {
		return errors.New("edge still present after withdrawal")
	}
	return nil
}
