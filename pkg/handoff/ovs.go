package handoff

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"
)

// Only add a VLAN to the exact operator-labelled port and bridge just
// inspected. A change to either port in between invalidates the transaction.
type uplink struct {
	nic, bridge, dc, transit, control string
}

func command(ctx context.Context, tool string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, tool, args...)
	out, err := cmd.Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return "", fmt.Errorf("%s: %w: %.400s", tool, err, exit.Stderr)
		}
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func ovs(ctx context.Context, args ...string) (string, error) {
	return command(ctx, "ovs-vsctl", append([]string{"--timeout=2"}, args...)...)
}

func (u uplink) close(ctx context.Context) error {
	// OVS interprets an empty trunks set as ALL VLANs. Never turn a
	// one-element set into an empty set while closing a port.
	_, err := ovs(ctx, "--", "wait-until", "Port", u.nic, "external_ids:fabric-handoff-dc="+u.dc,
		"--", "add", "Port", u.nic, "trunks", "0", "--", "remove", "Port", u.nic, "trunks", u.dc)
	return err
}

func trunks(raw string) ([]string, error) {
	var tags []int
	if !strings.HasPrefix(raw, "[") {
		raw = "[" + raw + "]"
	}
	if err := json.Unmarshal([]byte(raw), &tags); err != nil || !slices.Contains(tags, 0) {
		return nil, errors.New("missing explicit trunk set with VLAN 0")
	}
	var out []string
	for _, tag := range tags {
		out = append(out, strconv.Itoa(tag))
	}
	return out, nil
}

type portState struct {
	chassis string
	tagged  bool
	guard   []string
}

func (u uplink) state(ctx context.Context) (portState, error) {
	link, err := net.InterfaceByName(u.nic)
	if err != nil {
		return portState{}, err
	}
	if link.Flags&(net.FlagUp|net.FlagRunning) != net.FlagUp|net.FlagRunning {
		return portState{}, errors.New("provider uplink down")
	}
	data, err := ovs(ctx, "port-to-br", u.nic,
		"--", "get", "Open_vSwitch", ".", "external_ids:system-id", "external_ids:ovn-bridge-mappings", "other_config",
		"--", "get", "Bridge", u.bridge, "ports", "datapath_type", "flood_vlans",
		"--", "get", "Port", u.nic, "trunks", "vlan_mode", "tag", "external_ids:fabric-handoff-dc", "_uuid",
		"--", "get", "Port", u.bridge, "trunks", "vlan_mode", "tag", "_uuid")
	if err != nil {
		return portState{}, err
	}
	return u.parse(data)
}

func (u uplink) parse(data string) (portState, error) {
	lines := strings.Split(data, "\n")
	if len(lines) != 16 {
		return portState{}, fmt.Errorf("unexpected provider state (%d fields)", len(lines))
	}
	for i, s := range lines {
		lines[i] = strings.Trim(s, "\"")
	}
	if lines[0] != u.bridge || !slices.Contains(strings.Split(lines[2], ","), strings.TrimPrefix(u.bridge, "br-")+":"+u.bridge) ||
		strings.Contains(strings.ReplaceAll(lines[3], "\"", ""), "hw-offload=true") ||
		(lines[5] != "" && lines[5] != "system") || strings.Trim(lines[6], "[]") != u.transit ||
		lines[8] != "trunk" || lines[9] != "[]" || lines[10] != u.dc || lines[13] != "trunk" || lines[14] != "[]" ||
		!strings.Contains(lines[4], lines[11]) || !strings.Contains(lines[4], lines[15]) {
		return portState{}, errors.New("unsafe provider mapping, offload, VLAN mode, or bridge membership")
	}
	physical, err := trunks(lines[7])
	if err != nil {
		return portState{}, err
	}
	local, err := trunks(lines[12])
	if err != nil {
		return portState{}, err
	}
	if !slices.Contains(physical, u.transit) || slices.Contains(local, u.transit) || slices.Contains(local, u.dc) {
		return portState{}, errors.New("missing transit trunk or exposed host LOCAL port")
	}
	if !slices.Contains(physical, u.control) || !slices.Contains(local, u.control) {
		return portState{}, errors.New("missing BGP control VLAN")
	}
	for _, v := range physical {
		if v != u.dc && v != u.transit && !slices.Contains(local, v) {
			return portState{}, errors.New("unexpected physical trunk")
		}
	}
	guard := []string{"wait-until", "Bridge", u.bridge, "ports=" + strings.ReplaceAll(strings.Trim(lines[4], "[]"), " ", ""), "flood_vlans=" + u.transit,
		"--", "wait-until", "Port", lines[15], "trunks=" + strings.Join(local, ","), "vlan_mode=trunk", "tag=[]",
		"--", "wait-until", "Port", lines[11], "trunks=" + strings.Join(physical, ","), "vlan_mode=trunk", "tag=[]", "external_ids:fabric-handoff-dc=" + u.dc,
		"--", "add", "Port", lines[11], "trunks", u.dc}
	return portState{chassis: lines[1], tagged: slices.Contains(physical, u.dc), guard: guard}, nil
}

func southbound(ctx context.Context, db string, args ...string) (string, error) {
	base := []string{"--db=" + db, "--timeout=2"}
	if strings.HasPrefix(db, "ssl:") {
		base = append(base, "-p", "/var/run/tls/key", "-c", "/var/run/tls/cert", "-C", "/var/run/tls/cacert")
	}
	return command(ctx, "ovn-sbctl", append(base, args...)...)
}

// Wait for the local controller's flows, including on promotion after a
// previous owner's transaction timed out. A dead standby cannot block us.
func applied(ctx context.Context, db, local string, seq int64) error {
	if seq <= 0 {
		return errors.New("missing OVN synchronization barrier")
	}
	for {
		raw, err := southbound(ctx, db, "--bare", "--columns=nb_cfg", "find", "Chassis_Private", "name="+strconv.Quote(local))
		if err != nil {
			return err
		}
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			return fmt.Errorf("invalid local chassis acknowledgement: %w", err)
		}
		if n >= seq {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("local OVN controller at %d, want %d: %w", n, seq, ctx.Err())
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// Use one SB snapshot for all redirects, including the edge itself. A
// missing or unreachable tenant port revokes just that port's publications.
func (c Config) eligible(ctx context.Context, sb, local string, listeners map[string]bool) (map[string]string, error) {
	args := []string{"--format=json",
		"--columns=name,_uuid", "list", "Chassis",
		"--", "--columns=logical_port,chassis", "find", "Port_Binding", "type=chassisredirect", "up=true",
		"--", "--columns=chassis_name,ip", "find", "Encap", "type=geneve"}
	if svc := c.Edge.Service; svc != nil {
		for i := range c.Edge.Chassis {
			args = append(args, "--", "--columns=logical_port,chassis", "find", "Port_Binding", "logical_port="+strconv.Quote(svc.Port(i)), `type=""`, "up=true")
		}
	}
	var data, links string
	g, both := errgroup.WithContext(ctx)
	g.Go(func() (err error) {
		data, err = southbound(both, sb, args...)
		return err
	})
	g.Go(func() (err error) {
		links, err = ovs(both, "--format=json", "--columns=options,bfd_status", "find", "Interface", "type=geneve")
		return err
	})
	if err := g.Wait(); err != nil {
		return nil, err
	}
	d := json.NewDecoder(strings.NewReader(data))
	ids, err := references(d, "name", "_uuid")
	if err != nil {
		return nil, err
	}
	ports, err := references(d, "logical_port", "chassis")
	if err != nil {
		return nil, err
	}
	if ids[local] == "" {
		return nil, errStandby
	}
	var peers struct{ Data [][2]string }
	if err = d.Decode(&peers); err != nil {
		return nil, err
	}
	bindings := make(map[string]string)
	if svc := c.Edge.Service; svc != nil {
		for i, chassis := range c.Edge.Chassis {
			binding, err := references(d, "logical_port", "chassis")
			if err != nil {
				return nil, err
			}
			bindings[chassis] = binding[svc.Port(i)]
		}
	}
	if _, err = d.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("trailing southbound data")
	}
	up, err := c.connected(local, ids, peers.Data, links)
	if err != nil {
		return nil, err
	}
	clear(listeners)
	for ch, id := range bindings {
		if id != "" && up[id] == ch {
			listeners[ch] = true
		}
	}
	return c.redirects(ports, up)
}

// Decode a named UUID or an empty optional reference from OVSDB JSON.
func references(d *json.Decoder, key, column string) (map[string]string, error) {
	var table struct {
		Headings []string
		Data     [][]json.RawMessage
	}
	if err := d.Decode(&table); err != nil {
		return nil, err
	}
	if !slices.Equal(table.Headings, []string{key, column}) {
		return nil, errors.New("unexpected southbound columns")
	}
	out := make(map[string]string, len(table.Data))
	for _, row := range table.Data {
		var name, kind, id string
		var ref []json.RawMessage
		if len(row) != 2 || json.Unmarshal(row[0], &name) != nil || name == "" || json.Unmarshal(row[1], &ref) != nil || len(ref) != 2 || json.Unmarshal(ref[0], &kind) != nil {
			return nil, errors.New("invalid southbound reference")
		}
		if _, ok := out[name]; ok {
			return nil, fmt.Errorf("duplicate southbound reference for %q", name)
		}
		if kind == "set" && string(ref[1]) == "[]" && column == "chassis" {
			out[name] = ""
			continue
		}
		if kind != "uuid" || json.Unmarshal(ref[1], &id) != nil || id == "" {
			return nil, fmt.Errorf("invalid southbound UUID for %q", name)
		}
		out[name] = id
	}
	return out, nil
}

// OVSDB encodes string maps as ["map", [[key, value], ...]].
type stringMap map[string]string

func (m *stringMap) UnmarshalJSON(raw []byte) error {
	var pair []json.RawMessage
	var entries [][2]string
	if json.Unmarshal(raw, &pair) != nil || len(pair) != 2 || string(pair[0]) != `"map"` || json.Unmarshal(pair[1], &entries) != nil {
		return errors.New("invalid OVSDB map")
	}
	*m = make(stringMap)
	for _, entry := range entries {
		(*m)[entry[0]] = entry[1]
	}
	return nil
}

// An absent standby cannot count towards quorum, even if a stale
// Geneve tunnel still reports a forwarding BFD session.
func (c Config) connected(local string, ids map[string]string, peers [][2]string, links string) (map[string]string, error) {
	var tunnels struct{ Data [][2]stringMap }
	if err := json.Unmarshal([]byte(links), &tunnels); err != nil {
		return nil, err
	}
	byIP := map[string]string{}
	for _, p := range peers {
		if byIP[p[1]] != "" && byIP[p[1]] != p[0] {
			return nil, errors.New("ambiguous Geneve endpoint")
		}
		byIP[p[1]] = p[0]
	}
	present := map[string]string{}
	for _, ch := range c.Edge.Chassis {
		if id := ids[ch]; id != "" {
			if present[id] != "" {
				return nil, errors.New("duplicate chassis UUID")
			}
			present[id] = ch
		}
	}
	if present[ids[local]] != local {
		return nil, errStandby
	}
	up := map[string]string{ids[local]: local}
	for _, t := range tunnels.Data {
		ch := byIP[t[0]["remote_ip"]]
		if ch != "" && present[ids[ch]] == ch && t[1]["forwarding"] == "true" && t[1]["state"] == "up" {
			up[ids[ch]] = ch
		}
	}
	if len(up)*2 <= len(c.Edge.Chassis) {
		return nil, errors.New("no BFD majority for handoff")
	}
	return up, nil
}

func (c Config) redirects(ports, up map[string]string) (map[string]string, error) {
	owners := make(map[string]string)
	for name, id := range ports {
		if port, ok := strings.CutPrefix(name, "cr-"); ok && up[id] != "" {
			owners[port] = up[id]
		}
	}
	for _, port := range c.RequiredPorts {
		if owners[port] == "" {
			return nil, fmt.Errorf("missing or unreachable required gateway binding for %s", port)
		}
	}
	return owners, nil
}
