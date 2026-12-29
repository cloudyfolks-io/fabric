package handoff

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/cloudyfolks-io/fabric/pkg/handoff/ovsdb"
)

func TestUplinkGuard(t *testing.T) {
	u := uplink{nic: "bond0", bridge: "br-public", dc: "101", transit: "31", control: "20"}
	fields := []string{
		"br-public", "gw1", "public:br-public,other:br-other", "{}", "[nic, patch, host]", "system", "31",
		"[0, 20, 31]", "trunk", "[]", "101", "nic", "[0, 20]", "trunk", "[]", "host",
	}
	parse := func(index int, replacement string) (portState, error) {
		f := append([]string(nil), fields...)
		f[index] = replacement
		return u.parse(strings.Join(f, "\n"))
	}
	closed, err := parse(5, `""`)
	require.NoError(t, err)
	require.False(t, closed.tagged)
	require.Equal(t, "gw1", closed.chassis)
	require.Contains(t, closed.guard, "external_ids:fabric-handoff-dc=101")
	require.Contains(t, closed.guard, "trunks=0,20,31")
	require.Contains(t, closed.guard, "trunks=0,20")
	open, err := parse(7, "[0, 20, 31, 101]")
	require.NoError(t, err)
	require.True(t, open.tagged)
	for _, unsafe := range []struct {
		index int
		value string
	}{
		{0, "br-other"},
		{2, "other:br-public"},
		{3, `{hw-offload="true"}`},
		{4, "[nic, patch]"},
		{5, "netdev"},
		{6, "[20, 31]"},
		{7, "[]"},
		{7, "[0, 20]"},
		{7, "[0, 20, 31, 32]"},
		{8, "native-tagged"},
		{9, "101"},
		{10, "102"},
		{12, "[]"},
		{12, "[0, 20, 31]"},
		{7, "[0, 31]"},
		{12, "[0]"},
		{12, "[0, 20, 101]"},
		{13, "access"},
		{14, "31"},
	} {
		_, err := parse(unsafe.index, unsafe.value)
		require.Errorf(t, err, "field %d=%q", unsafe.index, unsafe.value)
	}
}

func (c Config) reachable(local string, ids, ports map[string]string, peers [][2]string, links string) (map[string]string, error) {
	up, err := c.connected(local, ids, peers, links)
	if err != nil {
		return nil, err
	}
	return c.redirects(ports, up)
}

func TestGatewayConnectivity(t *testing.T) {
	var c Config
	c.Edge.Chassis = []string{"a", "b", "c"}
	c.Edge.Name = "edge"
	ids := map[string]string{"a": "A", "b": "B", "c": "C", "unlisted": "X"}
	ports := map[string]string{"cr-edge-dc": "A", "cr-live": "B", "cr-down": "C", "cr-missing": "", "cr-rogue": "X"}
	peers := [][2]string{{"b", "192.0.2.2"}, {"c", "192.0.2.3"}, {"unlisted", "192.0.2.4"}}
	links := `{"data":[[["map",[["remote_ip","192.0.2.2"]]],["map",[["state","up"],["forwarding","true"]]]]]}`
	active, err := c.reachable("a", ids, ports, peers, links)
	require.NoError(t, err)
	require.Equal(t, map[string]string{"edge-dc": "a", "live": "b"}, active)
	c.RequiredPorts = []string{"down"}
	_, err = c.reachable("a", ids, ports, peers, links)
	require.ErrorContains(t, err, "down")
	c.RequiredPorts = nil
	// Healthy standbys can observe the existing owner for a later
	// lease-protected promotion, even when Geneve remains healthy.
	standby, err := c.reachable("b", ids, ports, [][2]string{{"a", "192.0.2.2"}}, links)
	require.NoError(t, err)
	require.Equal(t, "a", standby["edge-dc"])
	for _, bad := range []string{
		`{"data":[]}`,
		strings.ReplaceAll(links, "true", "false"),
		strings.ReplaceAll(links, "up", "down"),
		strings.ReplaceAll(links, "192.0.2.2", "192.0.2.4"),
		strings.ReplaceAll(links, `"map"`, `"set"`),
	} {
		_, err = c.reachable("a", ids, ports, peers, bad)
		require.Error(t, err)
	}
	_, err = c.reachable("a", ids, ports, append(peers, [2]string{"c", "192.0.2.2"}), links)
	require.ErrorContains(t, err, "ambiguous")
	ids["c"] = "B"
	_, err = c.reachable("a", ids, ports, peers, links)
	require.ErrorContains(t, err, "duplicate")
	delete(ids, "c")
	_, err = c.reachable("a", ids, ports, peers, links)
	require.NoError(t, err)
	delete(ids, "b")
	_, err = c.reachable("a", ids, ports, peers, links)
	require.ErrorContains(t, err, "majority")
}

func TestRedirectReferences(t *testing.T) {
	const input = `[{"rows":[{"logical_port":"cr-live","chassis":["uuid","B"]},{"logical_port":"cr-absent","chassis":["set",[]]}]}]`
	read := func(s string) (map[string]string, error) {
		rows, err := ovsdb.Parse([]byte(s), 1)
		require.NoError(t, err)
		return references(rows[0], "logical_port", "chassis")
	}
	r, err := read(input)
	require.NoError(t, err)
	require.Equal(t, map[string]string{"cr-live": "B", "cr-absent": ""}, r)
	for _, bad := range []string{
		strings.Replace(input, "logical_port", "wrong", 1),
		strings.Replace(input, "cr-live", "cr-absent", 1),
		strings.Replace(input, `"B"`, `""`, 1),
		strings.Replace(input, `"set",[]`, `"set",[["uuid","C"],["uuid","A"]]`, 1),
		strings.Replace(input, `"uuid"`, `"bogus"`, 1),
	} {
		_, err = read(bad)
		require.Error(t, err)
	}
}
