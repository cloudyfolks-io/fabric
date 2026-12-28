package edge

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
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
	for _, b := range c.Bindings {
		if err := c.checkBinding(s, b); err != nil {
			return plan{}, nil, false, err
		}
	}
	return c.inspectGraph(s, sw, c.build(wire, peers))
}

// inspectWithdrawal checks ownership independently from tenant readiness.
// The old ACL matches must be reconstructed from their original peer names.
// A missing attachment is acceptable only if no handoff parts remain.
func (c Config) inspectWithdrawal(s snapshot) (row, bool, error) {
	sw, err := s.named(ls, c.TransitSwitch)
	if err != nil {
		return nil, false, err
	}
	port, err := s.named(lsp, c.TransitSwitch+"-"+c.Name)
	if err != nil {
		return nil, false, err
	}
	wire := port.one(wireKey)
	peers := make(map[string]string)
	if port != nil {
		if !identifier.MatchString(wire) || sw == nil || sw.one(ownerID) != "" {
			return nil, false, errors.New("cannot establish ownership of transit attachment")
		}
		for i, b := range c.Bindings {
			peer := port.one(peerKey + strconv.Itoa(i))
			if !identifier.MatchString(peer) {
				return nil, false, fmt.Errorf("missing original transit peer for %s", b.Port)
			}
			peers[b.Port] = peer
		}
	}
	_, _, installed, err := c.inspectGraph(s, sw, c.build(wire, peers))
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
		if parent.one("name") == c.Name {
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
		if parent.one("name") == c.dc() {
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

// Verify is read-only. Callers must withhold renewal on every error.
func (c Config) Verify(ctx context.Context, db string) error {
	s, err := c.read(ctx, db)
	if err != nil {
		return err
	}
	_, _, installed, err := c.inspect(s)
	if err != nil {
		return err
	}
	if !installed {
		return errors.New("edge has not been prepared")
	}
	return nil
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
		lr, _ := s.named(router, c.Name)
		dc, _ := s.named(ls, c.dc())
		port, _ := s.named(lsp, c.TransitSwitch+"-"+c.Name)
		args = append(args, guard(ls, sw, "ports", "acls")...)
		args = append(args, guard(router, lr, ownerID, "ports", "static_routes", "policies", "nat")...)
		args = append(args, guard(ls, dc, ownerID, "ports", "acls")...)
		args = append(args, "--", "remove", ls, sw.one("_uuid"), "ports", port.one("_uuid"),
			"--", "remove", ls, sw.one("_uuid"), "acls", strings.Join(sw["acls"], ","),
			"--", "destroy", ls, dc.one("_uuid"),
			"--", "destroy", router, lr.one("_uuid"))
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
