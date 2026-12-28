package handoff

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestUplinkGuard(t *testing.T) {
	u := uplink{nic: "bond0", bridge: "br-public", dc: "101", transit: "31"}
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
		{0, "br-other"}, {2, "other:br-public"}, {3, `{hw-offload="true"}`}, {4, "[nic, patch]"},
		{5, "netdev"}, {6, "[20, 31]"}, {7, "[]"}, {7, "[0, 20]"}, {7, "[0, 20, 31, 32]"},
		{8, "native-tagged"}, {9, "101"}, {10, "102"}, {12, "[]"}, {12, "[0, 20, 31]"},
		{12, "[0, 20, 101]"}, {13, "access"}, {14, "31"},
	} {
		_, err := parse(unsafe.index, unsafe.value)
		require.Errorf(t, err, "field %d=%q", unsafe.index, unsafe.value)
	}
}

func TestGatewayConnectivity(t *testing.T) {
	var c Config
	c.Edge.Chassis = []string{"a", "b", "c"}
	owner := map[string]string{"A": "a", "B": "b", "C": "c"}
	peers := `{"data":[["b","192.0.2.2"],["c","192.0.2.3"],["unlisted","192.0.2.4"]]}`
	links := `{"data":[[["map",[["remote_ip","192.0.2.2"]]],["map",[["state","up"],["forwarding","true"]]]]]}`
	bound := []string{"A", "B"}
	require.NoError(t, c.connected("a", owner, bound, peers, links))
	require.Error(t, c.connected("a", owner, []string{"A", "C"}, peers, links))
	require.Error(t, c.connected("a", owner, []string{"A", "[]"}, peers, links))
	for _, bad := range []string{
		`{"data":[]}`,
		strings.ReplaceAll(links, "true", "false"),
		strings.ReplaceAll(links, "up", "down"),
		strings.ReplaceAll(links, "192.0.2.2", "192.0.2.4"),
		strings.ReplaceAll(links, `"map"`, `"set"`),
	} {
		require.Error(t, c.connected("a", owner, []string{"A"}, peers, bad))
	}
	ambiguous := strings.ReplaceAll(peers, "192.0.2.3", "192.0.2.2")
	require.Error(t, c.connected("a", owner, bound, ambiguous, links))
}

func TestMissingStandby(t *testing.T) {
	var c Config
	c.Edge.Chassis = []string{"a", "b", "c"}
	const snapshot = `{"headings":["_uuid"],"data":[[["uuid","A"]]]}
	{"headings":["_uuid"],"data":[[["uuid","B"]]]}
	{"headings":["_uuid"],"data":[]}
	{"headings":["chassis"],"data":[[["uuid","A"]]]}
	{"headings":["chassis"],"data":[[["uuid","B"]]]}`
	ports := []string{"edge", "vpc"}
	owners, bound, err := c.bindings(snapshot, ports)
	require.NoError(t, err)
	require.Equal(t, map[string]string{"A": "a", "B": "b"}, owners)
	require.Equal(t, []string{"A", "B"}, bound)
	peers := `{"data":[["b","192.0.2.2"],["c","192.0.2.3"]]}`
	links := `{"data":[[["map",[["remote_ip","192.0.2.2"]]],["map",[["state","up"],["forwarding","true"]]]]]}`
	require.NoError(t, c.connected("a", owners, bound, peers, links))
	require.ErrorContains(t, c.connected("a", owners, bound, peers, strings.ReplaceAll(links, "192.0.2.2", "192.0.2.3")), "majority")
	for _, bad := range []string{
		strings.Replace(snapshot, `"B"`, `"C"`, 1),
		strings.Replace(snapshot, `"B"`, `"A"`, 1),
		strings.Replace(snapshot, `[["uuid","B"]]`, `[["set",[]]]`, 1),
		strings.ReplaceAll(snapshot, `[["uuid","A"]]`, `[["uuid","A"]],[["uuid","B"]]`),
		snapshot + "{}",
	} {
		_, _, err = c.bindings(bad, ports)
		require.Error(t, err)
	}
}
