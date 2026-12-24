package ovs

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// The script cleans the host it runs on, so the test reads it and does not run it.
func TestUninstallRemovesTunnelInterfaces(t *testing.T) {
	_, filename, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("failed to get current filename")
	}
	content, err := os.ReadFile(filepath.Join(filepath.Dir(filename), "..", "..", "dist", "images", "uninstall.sh"))
	if err != nil {
		t.Fatal(err)
	}
	script := string(content)
	if strings.Contains(script, "ovn-encap-type") {
		t.Error("ovn-controller acts on a changed tunnel type only while it reaches the SB database")
	}
	last := -1
	for _, step := range []string{
		"/usr/share/ovn/scripts/ovn-ctl stop_controller\n",
		"ovs-vsctl --timeout=30 --if-exists del-br br-int\n",
		"/usr/share/openvswitch/scripts/ovs-ctl stop\n",
		"ovs-dpctl del-dp ovs-system\n",
	} {
		at := strings.Index(script, step)
		if at <= last {
			t.Fatalf("%q is missing or comes too early", strings.TrimSpace(step))
		}
		last = at
	}
}
