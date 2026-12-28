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
)

// Only add a VLAN to the exact operator-labelled port and bridge just
// inspected. A change to either port in between invalidates the transaction.
type uplink struct {
	nic, bridge, dc, transit string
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

// Check the edge and all required VPC redirect bindings in one SB snapshot.
// A port may reside on a different gateway, but must have a healthy tunnel
// to this chassis. Count a majority of reachable candidates, never a lone
// partition which still happens to have old flows.
func (c Config) eligible(ctx context.Context, sb, local string) error {
	if !slices.Contains(c.Edge.Chassis, local) {
		return errors.New("unlisted gateway chassis")
	}
	ports := []string{c.Edge.Name + "-dc"}
	for _, b := range c.Edge.Bindings {
		if !slices.Contains(ports, b.Port) {
			ports = append(ports, b.Port)
		}
	}
	ports = append(ports, c.RequiredPorts...)
	args := []string{"--db=" + sb, "--timeout=2"}
	if strings.HasPrefix(sb, "ssl:") {
		args = append(args, "-p", "/var/run/tls/key", "-c", "/var/run/tls/cert", "-C", "/var/run/tls/cacert")
	}
	base := slices.Clone(args)
	args = append(args, "--format=json")
	for _, ch := range c.Edge.Chassis {
		args = append(args, "--", "--columns=_uuid", "find", "Chassis", "name="+strconv.Quote(ch))
	}
	for _, p := range ports {
		args = append(args, "--", "--columns=chassis", "find", "Port_Binding", "type=chassisredirect", "logical_port="+strconv.Quote("cr-"+p))
	}
	data, err := command(ctx, "ovn-sbctl", args...)
	if err != nil {
		return err
	}
	owner, bound, err := c.bindings(data, ports)
	if err != nil {
		return err
	}
	if owner[bound[0]] != local {
		return errStandby
	}
	peers, err := command(ctx, "ovn-sbctl", append(base, "--format=json", "--columns=chassis_name,ip", "find", "Encap", "type=geneve")...)
	if err != nil {
		return err
	}
	links, err := ovs(ctx, "--format=json", "--columns=options,bfd_status", "find", "Interface", "type=geneve")
	if err != nil {
		return err
	}
	return c.connected(local, owner, bound, peers, links)
}

// A departed standby may have no Chassis row. It cannot count toward
// quorum even if a stale Geneve tunnel still reports forwarding.
func (c Config) bindings(data string, ports []string) (map[string]string, []string, error) {
	d := json.NewDecoder(strings.NewReader(data))
	next := func(column string) (string, error) {
		var table struct {
			Headings []string
			Data     [][][2]string
		}
		if err := d.Decode(&table); err != nil {
			return "", err
		}
		if len(table.Headings) != 1 || table.Headings[0] != column {
			return "", errors.New("unexpected southbound columns")
		}
		if len(table.Data) == 0 {
			return "", nil
		}
		if len(table.Data) != 1 || len(table.Data[0]) != 1 || table.Data[0][0][0] != "uuid" || table.Data[0][0][1] == "" {
			return "", errors.New("invalid or ambiguous southbound row")
		}
		return table.Data[0][0][1], nil
	}
	owner := map[string]string{}
	for _, ch := range c.Edge.Chassis {
		id, err := next("_uuid")
		if err != nil {
			return nil, nil, err
		}
		if id != "" {
			if owner[id] != "" {
				return nil, nil, errors.New("duplicate chassis UUID")
			}
			owner[id] = ch
		}
	}
	bound := make([]string, len(ports))
	for i, p := range ports {
		id, err := next("chassis")
		if err != nil || owner[id] == "" {
			return nil, nil, fmt.Errorf("missing or ambiguous gateway binding for %s", p)
		}
		bound[i] = id
	}
	if _, err := d.Token(); !errors.Is(err, io.EOF) {
		return nil, nil, errors.New("trailing southbound data")
	}
	return owner, bound, nil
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

func (c Config) connected(local string, owner map[string]string, bound []string, peers, links string) error {
	var encap struct{ Data [][2]string }
	var tunnels struct{ Data [][2]stringMap }
	if err := json.Unmarshal([]byte(peers), &encap); err != nil {
		return err
	}
	if err := json.Unmarshal([]byte(links), &tunnels); err != nil {
		return err
	}
	byIP := map[string]string{}
	for _, p := range encap.Data {
		if byIP[p[1]] != "" && byIP[p[1]] != p[0] {
			return errors.New("ambiguous Geneve endpoint")
		}
		byIP[p[1]] = p[0]
	}
	up := map[string]bool{local: true}
	present := make(map[string]bool, len(owner))
	for _, ch := range owner {
		present[ch] = true
	}
	for _, t := range tunnels.Data {
		ch := byIP[t[0]["remote_ip"]]
		if present[ch] && t[1]["forwarding"] == "true" && t[1]["state"] == "up" {
			up[ch] = true
		}
	}
	if len(up)*2 <= len(c.Edge.Chassis) {
		return errors.New("no BFD majority for handoff")
	}
	for _, id := range bound {
		if !up[owner[id]] {
			return errors.New("missing or unreachable gateway binding")
		}
	}
	return nil
}
