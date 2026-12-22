package daemon

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	openvswitch "github.com/digitalocean/go-openvswitch/ovs"
	"github.com/stretchr/testify/require"
)

// stubOVS puts fake ovs-vsctl and ovs-ofctl commands on PATH and returns their state directory.
func stubOVS(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for name, script := range map[string]string{
		"ovs-vsctl": `#!/bin/sh
case "$*" in
  *" find bridge "*) echo br-provider ;;
  *" eth1 ofport") cat "$STUB_DIR/underlay-ofport" ;;
  *" patch-localnet.underlay-to-br-int ofport") cat "$STUB_DIR/patch-ofport" ;;
  *) exit 1 ;;
esac
`,
		"ovs-ofctl": `#!/bin/sh
case "$*" in
  *dump-flows*) echo "NXST_FLOW reply (xid=0x4):"; cat "$STUB_DIR/flows" ;;
  *replace-flows*) cat >"$STUB_DIR/replaced" ;;
esac
`,
	} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(script), 0o755))
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	t.Setenv("STUB_DIR", dir)
	return dir
}

func setStubFile(t *testing.T, dir, name, content string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content+"\n"), 0o600))
}

func newFlowTestController() *Controller {
	c := &Controller{}
	c.ovsClient = openvswitch.New()
	c.flowCache = make(map[string]map[string]LbServiceRules)
	c.flowChan = make(chan struct{}, 1)
	return c
}

func TestUnderlayServiceFlowTracksOfports(t *testing.T) {
	dir := stubOVS(t)
	setStubFile(t, dir, "underlay-ofport", "3")
	setStubFile(t, dir, "patch-ofport", "-1")
	rule := LbServiceRules{
		IP: "172.19.0.100", Port: 80, Protocol: "TCP", DstMac: "00:00:00:01:00:01",
		UnderlayNic: "eth1", BridgeName: "br-provider", SubnetName: "underlay",
	}

	c := newFlowTestController()
	require.Error(t, c.AddOrUpdateUnderlaySubnetSvcLocalFlowCache(rule))
	require.Empty(t, c.storeFlowCache()["br-provider"])

	setStubFile(t, dir, "patch-ofport", "5")
	require.NoError(t, c.AddOrUpdateUnderlaySubnetSvcLocalFlowCache(rule))

	requirePorts := func(in, out string) {
		t.Helper()
		flows := c.storeFlowCache()["br-provider"]
		require.Len(t, flows, 1)
		require.Contains(t, flows[0], "in_port="+in+",")
		require.True(t, strings.HasSuffix(flows[0], "output:"+out), "flow = %q", flows[0])
	}
	requirePorts("3", "5")

	setStubFile(t, dir, "patch-ofport", "6")
	setStubFile(t, dir, "underlay-ofport", "4")
	requirePorts("4", "6")

	setStubFile(t, dir, "patch-ofport", "-1")
	require.Empty(t, c.storeFlowCache()["br-provider"])
}

func TestSyncFlowsOnlyWritesManagedBridges(t *testing.T) {
	dir := stubOVS(t)
	setStubFile(t, dir, "flows", " cookie=0x0, table=0, priority=0 actions=NORMAL")
	c := newFlowTestController()

	c.syncFlows()
	require.NoFileExists(t, filepath.Join(dir, "replaced"))

	// a stale managed flow still gets removed
	setStubFile(t, dir, "flows", " cookie=0x1000, table=0, priority=10000,tcp,tp_dst=80 actions=output:1\n cookie=0x0, table=0, priority=0 actions=NORMAL")
	c.syncFlows()
	replaced, err := os.ReadFile(filepath.Join(dir, "replaced"))
	require.NoError(t, err)
	require.Contains(t, string(replaced), "actions=normal")
}
