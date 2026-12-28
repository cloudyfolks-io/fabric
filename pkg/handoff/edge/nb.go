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

// One ovn-nbctl invocation for a consistent read. A missing referenced row
// (including a workload port on either switch) causes verification to fail.
type query struct {
	table, columns, condition string
}

// Normal ports can also appear as a fully inspected listener. Keep
// their smaller membership index separate from the complete rows.
const ordinary = "ordinary_ports"

var ordinaryPorts = query{lsp, "_uuid,tag,tag_request,parent_name,options", `type=""`}

func (c Config) queries() []query {
	const (
		ports    = "_uuid,name,type,enabled,addresses,options,tag,tag_request,parent_name,external_ids"
		switches = "_uuid,name,ports,acls,load_balancer,load_balancer_group,forwarding_groups,other_config,external_ids"
	)
	queries := []query{
		{global, "_uuid,nb_cfg", ""},
		{ls, switches, ""},
		{lsp, ports, "type=localnet"},
		{lsp, ports, "type=router"},
		ordinaryPorts,
		{router, "_uuid,name,enabled,ports,static_routes,policies,nat,load_balancer,load_balancer_group,options,external_ids", ""},
		{lrp, "_uuid,name,enabled,networks,mac,peer,gateway_chassis,ha_chassis_group,options,external_ids", ""},
		{gateway, "_uuid,name,chassis_name,priority,options,external_ids", ""},
		{route, "_uuid,ip_prefix,nexthop,output_port,route_table,policy,bfd,options,external_ids", ""},
		{nat, "_uuid,external_ip,logical_ip,type,gateway_port,logical_port,external_mac,options,external_ids", ""},
		{lb, "_uuid,protocol,vips,external_ids", ""},
		{lbGroup, "_uuid,load_balancer", ""},
		{policy, "_uuid,priority,match,action,nexthop,nexthops,options,external_ids", ownerID + "=" + c.Name},
		{acl, "_uuid,priority,direction,match,action,tier,options,external_ids", ownerID + "=" + c.Name},
	}
	if c.Service != nil {
		// Only the ordinary port membership and options are known. Read the exact listener
		// records even before preparation to refuse adoption.
		for i := range c.Chassis {
			queries = append(queries, query{lsp, ports + ",port_security,dhcpv4_options,dhcpv6_options,dynamic_addresses,ha_chassis_group", "name=" + c.Service.Port(i)})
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
	out := snapshot{}
	for _, q := range queries {
		var table struct {
			Headings []string `json:"headings"`
			Data     [][]any  `json:"data"`
		}
		if err := dec.Decode(&table); err != nil {
			return nil, fmt.Errorf("read %s: %w", q.table, err)
		}
		if strings.Join(table.Headings, ",") != q.columns {
			return nil, fmt.Errorf("wrong columns for %s", q.table)
		}
		key := q.table
		if q == ordinaryPorts {
			key = ordinary
		}
		if out[key] == nil {
			out[key] = map[string]row{}
		}
		for _, data := range table.Data {
			if len(data) != len(table.Headings) {
				return nil, fmt.Errorf("short row in %s", q.table)
			}
			item := row{}
			for i, value := range data {
				if err := item.read(table.Headings[i], value); err != nil {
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
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("trailing OVSDB output")
	}
	return out, nil
}

func nb(ctx context.Context, db string, args ...string) ([]byte, error) {
	if db == "" {
		return nil, errors.New("an explicit OVN northbound address is required")
	}
	base := []string{"--timeout=8", "--db=" + db}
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
	if err := c.Validate(); err != nil {
		return nil, err
	}
	queries := c.queries()
	args := []string{"--format=json"}
	for _, q := range queries {
		args = append(args, "--", "--columns="+q.columns)
		if q.condition == "" {
			args = append(args, "list", q.table)
		} else {
			args = append(args, "find", q.table, q.condition)
		}
	}
	out, err := nb(ctx, db, args...)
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
