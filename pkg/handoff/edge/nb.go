package edge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os/exec"
	"slices"
	"strconv"
	"strings"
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
// The condition is a single OVSDB clause, or empty for the whole table.
type query struct {
	table, columns, condition string
}

func where(column, function string, value any) string {
	raw, err := json.Marshal([]any{column, function, value})
	if err != nil {
		panic(err) // strings and string pairs only
	}
	return string(raw)
}

// Normal ports can also appear as a fully inspected listener. Keep
// their smaller membership index separate from the complete rows.
const ordinary = "ordinary_ports"

var ordinaryPorts = query{lsp, "_uuid,tag,tag_request,parent_name,options", `["type","==",""]`}

func (c Config) queries() []query {
	owned := where("external_ids", "includes", []any{"map", [][]string{{strings.TrimPrefix(ownerID, "external_ids:"), c.Name}}})
	const (
		ports    = "_uuid,name,type,enabled,addresses,options,tag,tag_request,parent_name,external_ids"
		switches = "_uuid,name,ports,acls,load_balancer,load_balancer_group,forwarding_groups,other_config,external_ids"
	)
	queries := []query{
		{global, "_uuid,nb_cfg", ""},
		{ls, switches, ""},
		{lsp, ports, where("type", "==", "localnet")},
		{lsp, ports, where("type", "==", "router")},
		ordinaryPorts,
		{router, "_uuid,name,enabled,ports,static_routes,policies,nat,load_balancer,load_balancer_group,options,external_ids", ""},
		{lrp, "_uuid,name,enabled,networks,mac,peer,gateway_chassis,ha_chassis_group,options,external_ids", ""},
		{gateway, "_uuid,name,chassis_name,priority,options,external_ids", ""},
		{route, "_uuid,ip_prefix,nexthop,output_port,route_table,policy,bfd,options,external_ids", ""},
		{nat, "_uuid,external_ip,logical_ip,type,gateway_port,logical_port,external_mac,options,external_ids", ""},
		{lb, "_uuid,protocol,vips,external_ids", ""},
		{lbGroup, "_uuid,load_balancer", ""},
		{policy, "_uuid,priority,match,action,nexthop,nexthops,options,external_ids", owned},
		{acl, "_uuid,priority,direction,match,action,tier,options,external_ids", owned},
	}
	if c.Service != nil {
		// Only the ordinary port membership and options are known. Read the exact listener
		// records even before preparation to refuse adoption.
		for i := range c.Chassis {
			queries = append(queries, query{lsp, ports + ",port_security,dhcpv4_options,dhcpv6_options,dynamic_addresses,ha_chassis_group", where("name", "==", c.Service.Port(i))})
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

func decode(queries []query, raw []byte) (snapshot, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var results []*struct {
		Error, Details string
		Rows           []map[string]any
	}
	if err := dec.Decode(&results); err != nil {
		return nil, fmt.Errorf("read northbound: %w", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("trailing OVSDB output")
	}
	// A failed operation is reported in its place and later ones are null.
	// A failure of the entire transaction is an extra element.
	for i, r := range results {
		if r != nil && r.Error != "" {
			return nil, fmt.Errorf("read northbound, operation %d: %s: %s", i, r.Error, r.Details)
		}
	}
	if len(results) != len(queries) {
		return nil, fmt.Errorf("expected %d northbound results, got %d", len(queries), len(results))
	}
	out := snapshot{}
	for i, q := range queries {
		if results[i] == nil || results[i].Rows == nil {
			return nil, fmt.Errorf("missing result for %s", q.table)
		}
		key := q.table
		if q == ordinaryPorts {
			key = ordinary
		}
		if out[key] == nil {
			out[key] = map[string]row{}
		}
		columns := strings.Split(q.columns, ",")
		for _, data := range results[i].Rows {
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
			if id == "" || out[key][id] != nil {
				return nil, fmt.Errorf("missing or duplicate UUID in %s", q.table)
			}
			out[key][id] = item
		}
	}
	return out, nil
}

func ovsdb(ctx context.Context, tool, db string, args ...string) ([]byte, error) {
	if db == "" {
		return nil, errors.New("an explicit OVN northbound address is required")
	}
	base := []string{"--timeout=8"}
	if strings.HasPrefix(db, "ssl:") {
		base = append(base, "-p", "/var/run/tls/key", "-c", "/var/run/tls/cert", "-C", "/var/run/tls/cacert")
	}
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, tool, append(base, args...)...) // #nosec G204 -- no shell, explicit executable and validated identifiers.
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("%s: %w: %s", tool, err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

func nb(ctx context.Context, db string, args ...string) ([]byte, error) {
	return ovsdb(ctx, "ovn-nbctl", db, append([]string{"--db=" + db}, args...)...)
}

// Send one read-only transaction to the cluster leader. ovn-nbctl first
// copies every row of these tables to a local replica and then prints it,
// which takes most of a permit in a region with hundreds of networks.
func (c Config) read(ctx context.Context, db string) (snapshot, error) {
	if err := c.Validate(); err != nil {
		return nil, err
	}
	queries := c.queries()
	type operation struct {
		Op      string            `json:"op"`
		Table   string            `json:"table"`
		Where   []json.RawMessage `json:"where"`
		Columns []string          `json:"columns"`
	}
	transaction := []any{"OVN_Northbound"}
	for _, q := range queries {
		op := operation{"select", q.table, []json.RawMessage{}, strings.Split(q.columns, ",")}
		if q.condition != "" {
			op.Where = append(op.Where, json.RawMessage(q.condition))
		}
		transaction = append(transaction, op)
	}
	raw, err := json.Marshal(transaction)
	if err != nil {
		return nil, err
	}
	out, err := ovsdb(ctx, "ovsdb-client", db, "--leader-only", "transact", db, string(raw))
	if err != nil {
		return nil, err
	}
	return decode(queries, out)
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
