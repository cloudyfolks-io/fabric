package edge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os/exec"
	"slices"
	"strconv"
	"strings"

	"github.com/cloudyfolks-io/fabric/pkg/handoff/ovsdb"
)

const (
	global  = "NB_Global"
	router  = "Logical_Router"
	lrp     = "Logical_Router_Port"
	ls      = "Logical_Switch"
	lsp     = "Logical_Switch_Port"
	gateway = "Gateway_Chassis"
	route   = "Logical_Router_Static_Route"
	policy  = "Logical_Router_Policy"
	acl     = "ACL"
	nat     = "NAT"
	lb      = "Load_Balancer"
	lbGroup = "Load_Balancer_Group"
	ownerID = "external_ids:fabric_handoff"
	partID  = "external_ids:fabric_handoff_part"
)

// One OVSDB transaction for a consistent read. A missing referenced row
// (including a workload port on either switch) causes verification to fail.
type query struct {
	table, columns string
	where          []ovsdb.Condition
}

// Normal ports can also appear as a fully inspected listener. Keep
// their smaller membership index separate from the complete rows.
const ordinary = "ordinary_ports"

var ordinaryPorts = query{ordinary, "_uuid,tag,tag_request,parent_name,options", equal("type", "")}

func equal(column, value string) []ovsdb.Condition {
	return []ovsdb.Condition{ovsdb.Equal(column, value)}
}

func (c Config) queries() []query {
	owned := []ovsdb.Condition{{"external_ids", "includes", []any{"map", [][]string{{strings.TrimPrefix(ownerID, "external_ids:"), c.Name}}}}}
	const (
		ports    = "_uuid,name,type,enabled,addresses,options,tag,tag_request,parent_name,external_ids"
		switches = "_uuid,name,ports,acls,load_balancer,load_balancer_group,forwarding_groups,other_config,external_ids"
	)
	queries := []query{
		{global, "_uuid,nb_cfg", nil},
		{ls, switches, nil},
		{lsp, ports, equal("type", "localnet")},
		{lsp, ports, equal("type", "router")},
		ordinaryPorts,
		{router, "_uuid,name,enabled,ports,static_routes,policies,nat,load_balancer,load_balancer_group,options,external_ids", nil},
		{lrp, "_uuid,name,enabled,networks,mac,peer,gateway_chassis,ha_chassis_group,options,external_ids", nil},
		{gateway, "_uuid,name,chassis_name,priority,options,external_ids", nil},
		{route, "_uuid,ip_prefix,nexthop,output_port,route_table,policy,bfd,options,external_ids", nil},
		{nat, "_uuid,external_ip,logical_ip,type,gateway_port,logical_port,external_mac,options,external_ids", nil},
		{lb, "_uuid,protocol,vips,external_ids", nil},
		{lbGroup, "_uuid,load_balancer", nil},
		{policy, "_uuid,priority,match,action,nexthop,nexthops,options,external_ids", owned},
		{acl, "_uuid,priority,direction,match,action,tier,options,external_ids", owned},
	}
	if c.Service != nil {
		// Only the ordinary port membership and options are known. Read the exact listener
		// records even before preparation to refuse adoption.
		for i := range c.Chassis {
			queries = append(queries, query{lsp, ports + ",port_security,dhcpv4_options,dhcpv6_options,dynamic_addresses,ha_chassis_group", equal("name", c.Service.Port(i))})
		}
	}
	return queries
}

// A map column is flattened to column:key entries. Singleton OVSDB sets
// and scalar cells share the same wire format.
type (
	row      map[string][]string
	snapshot map[string]map[string]row
)

func (r row) one(column string) string {
	if values := r[column]; len(values) == 1 {
		return values[0]
	}
	return ""
}

func (s snapshot) named(table, name string) (row, error) {
	var found row
	for _, r := range s[table] {
		if r.one("name") != name {
			continue
		}
		if found != nil {
			return nil, fmt.Errorf("duplicate %s name %q", table, name)
		}
		found = r
	}
	return found, nil
}

func (r row) read(column string, cell any) error {
	switch v := cell.(type) {
	case string:
		r[column] = append(r[column], v)
	case bool, json.Number:
		r[column] = append(r[column], fmt.Sprint(v))
	case []any:
		if len(v) != 2 {
			return errors.New("bad OVSDB datum")
		}
		if v[0] == "uuid" {
			if id, ok := v[1].(string); ok {
				r[column] = append(r[column], id)
				return nil
			}
			return errors.New("invalid OVSDB UUID")
		}
		items, ok := v[1].([]any)
		if !ok || (v[0] != "set" && v[0] != "map") {
			return errors.New("invalid OVSDB set or map")
		}
		for _, item := range items {
			key := column
			if v[0] == "map" {
				entry, ok := item.([]any)
				if !ok || len(entry) != 2 {
					return errors.New("invalid OVSDB map entry")
				}
				key, item = fmt.Sprintf("%s:%s", column, entry[0]), entry[1]
			}
			if err := r.read(key, item); err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("unexpected OVSDB datum %T", cell)
	}
	return nil
}

func decode(queries []query, results [][]ovsdb.Row) (snapshot, error) {
	if len(results) != len(queries) {
		return nil, errors.New("incomplete northbound read")
	}
	out := snapshot{}
	for i, q := range queries {
		if out[q.table] == nil {
			out[q.table] = map[string]row{}
		}
		columns := strings.Split(q.columns, ",")
		for _, data := range results[i] {
			if len(data) != len(columns) {
				return nil, fmt.Errorf("wrong columns for %s", q.table)
			}
			item := row{}
			for _, column := range columns {
				value, ok := data[column]
				if !ok {
					return nil, fmt.Errorf("missing column %s in %s", column, q.table)
				}
				if err := item.read(column, value); err != nil {
					return nil, fmt.Errorf("read %s: %w", q.table, err)
				}
			}
			id := item.one("_uuid")
			if id == "" || out[q.table][id] != nil {
				return nil, fmt.Errorf("missing or duplicate UUID in %s", q.table)
			}
			out[q.table][id] = item
		}
	}
	return out, nil
}

// patience is in seconds. A round has its own deadline. Maintenance has none and
// waits with the link closed, while every hypervisor of a large region may
// recompute all its flows more than once. Giving up there leaves the interlock
// behind although the write succeeded.
func patience(ctx context.Context) string {
	if _, ok := ctx.Deadline(); ok {
		return "8"
	}
	return "60"
}

func nb(ctx context.Context, db string, args ...string) ([]byte, error) {
	if db == "" {
		return nil, errors.New("an explicit OVN northbound address is required")
	}
	// Write to the leader of the preceding read at once.
	base := []string{"--timeout=" + patience(ctx), "--no-shuffle-remotes", "--db=" + ovsdb.Ordered(db)}
	if strings.HasPrefix(db, "ssl:") {
		base = append(base, "-p", "/var/run/tls/key", "-c", "/var/run/tls/cert", "-C", "/var/run/tls/cacert")
	}
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, "ovn-nbctl", append(base, args...)...) // #nosec G204 -- no shell, explicit executable and validated identifiers.
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("ovn-nbctl: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

func (c Config) read(ctx context.Context, db string) (snapshot, error) {
	s, _, err := c.readSince(ctx, db, ovsdb.Version{})
	return s, err
}

// A nil snapshot without an error means that nothing changed since then.
func (c Config) readSince(ctx context.Context, db string, last ovsdb.Version) (snapshot, ovsdb.Version, error) {
	if err := c.Validate(); err != nil {
		return nil, last, err
	}
	queries := c.queries()
	selects := make([]ovsdb.Select, len(queries))
	for i, q := range queries {
		table := q.table
		if table == ordinary {
			table = lsp
		}
		selects[i] = ovsdb.Select{Table: table, Columns: strings.Split(q.columns, ","), Where: q.where}
	}
	results, version, err := ovsdb.ReadSince(ctx, db, ovsdb.Northbound, last, selects...)
	if err != nil || results == nil {
		return nil, version, err
	}
	s, err := decode(queries, results)
	return s, version, err
}

func assignments(r row) []string {
	fields := make([]string, 0, len(r))
	for _, col := range slices.Sorted(maps.Keys(r)) {
		vals := slices.Clone(r[col])
		switch col {
		case "priority", "tag", "tag_request", "ports", "static_routes", "policies", "gateway_chassis", "acls":
			// Integers and UUID references are passed as OVSDB atoms.
		default:
			for i, value := range vals {
				vals[i] = strconv.Quote(value)
			}
		}
		fields = append(fields, col+"="+strings.Join(vals, ","))
	}
	return fields
}
