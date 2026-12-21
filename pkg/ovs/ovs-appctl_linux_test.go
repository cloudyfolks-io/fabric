package ovs

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func listenUnix(t *testing.T, path string) {
	t.Helper()
	l, err := net.Listen("unix", path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })
}

func TestUnixctlSocket(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600))
	}

	write("ovs-vswitchd.pid", "3586\n")
	listenUnix(t, filepath.Join(dir, "ovs-vswitchd.3586.ctl"))
	require.Equal(t, filepath.Join(dir, "ovs-vswitchd.3586.ctl"), unixctlSocket(dir, "ovs-vswitchd"))

	require.Equal(t, "ovsdb-server", unixctlSocket(dir, "ovsdb-server"), "no pidfile")

	write("ovn-controller.pid", "3932\n")
	require.Equal(t, "ovn-controller", unixctlSocket(dir, "ovn-controller"), "no socket")

	write("ovn-controller.3932.ctl", "")
	require.Equal(t, "ovn-controller", unixctlSocket(dir, "ovn-controller"), "not a socket")

	write("ovn-northd.pid", "garbage")
	require.Equal(t, "ovn-northd", unixctlSocket(dir, "ovn-northd"), "bad pid")

	write("ovn-ic.pid", "0")
	require.Equal(t, "ovn-ic", unixctlSocket(dir, "ovn-ic"), "zero pid")
}

// fakeAppctl puts ovs-appctl and ovn-appctl in PATH that print their name and
// arguments, so the tests see the command Appctl runs.
func fakeAppctl(t *testing.T) {
	t.Helper()
	bin := t.TempDir()
	for _, name := range []string{cmdOvsAppctl, cmdOvnAppctl} {
		script := "#!/bin/sh\necho " + name + " \"$@\"\n"
		require.NoError(t, os.WriteFile(filepath.Join(bin, name), []byte(script), 0o700)) // #nosec G306
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func setRunDirs(t *testing.T, ovsDir, ovnDir string) {
	t.Helper()
	oldOvs, oldOvn := ovsRunDir, ovnRunDir
	ovsRunDir, ovnRunDir = ovsDir, ovnDir
	t.Cleanup(func() { ovsRunDir, ovnRunDir = oldOvs, oldOvn })
}

func TestAppctlUsesControlSocket(t *testing.T) {
	fakeAppctl(t)
	ovsDir, ovnDir := t.TempDir(), t.TempDir()
	setRunDirs(t, ovsDir, ovnDir)

	require.NoError(t, os.WriteFile(filepath.Join(ovsDir, "ovs-vswitchd.pid"), []byte("3586\n"), 0o600))
	vswitchd := filepath.Join(ovsDir, "ovs-vswitchd.3586.ctl")
	listenUnix(t, vswitchd)
	require.NoError(t, os.WriteFile(filepath.Join(ovnDir, "ovn-controller.pid"), []byte("3932\n"), 0o600))
	controller := filepath.Join(ovnDir, "ovn-controller.3932.ctl")
	listenUnix(t, controller)

	tests := []struct {
		target string
		want   string
	}{
		{OvsVswitchd, "ovs-appctl -t " + vswitchd + " version"},
		{OvnController, "ovn-appctl -t " + controller + " version"},
		{OvsdbServer, "ovs-appctl -t ovsdb-server version"},
		{"/var/run/ovn/ovnnb_db.ctl", "ovn-appctl -t /var/run/ovn/ovnnb_db.ctl version"},
	}
	for _, tt := range tests {
		t.Run(tt.target, func(t *testing.T) {
			out, err := Appctl(tt.target, "version")
			require.NoError(t, err)
			require.Equal(t, tt.want, strings.TrimSpace(out))
		})
	}

	_, err := Appctl("unknown", "version")
	require.Error(t, err)
}

func TestOvnDatabaseControlContext(t *testing.T) {
	fakeAppctl(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	out, err := OvnDatabaseControlContext(ctx, "sb", "cluster/status", "OVN_Southbound")
	require.ErrorIs(t, err, context.Canceled)
	require.Empty(t, out)

	// Cancellation of a monitor read must not affect other callers.
	out, err = OvnDatabaseControl("sb", "cluster/status", "OVN_Southbound")
	require.NoError(t, err)
	require.Equal(t, "ovn-appctl -t "+ovnSBCtlSocket+" cluster/status OVN_Southbound", strings.TrimSpace(out))
}
