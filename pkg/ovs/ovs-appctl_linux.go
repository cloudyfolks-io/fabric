package ovs

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnsb"
)

const (
	cmdOvsAppctl = "ovs-appctl"
	cmdOvnAppctl = "ovn-appctl"

	ovnNBCtlSocket = "/var/run/ovn/ovnnb_db.ctl"
	ovnSBCtlSocket = "/var/run/ovn/ovnsb_db.ctl"
)

var (
	ovsRunDir = "/var/run/openvswitch"
	ovnRunDir = "/var/run/ovn"
)

func appctlByTarget(ctx context.Context, appctlCmd, target, command string, args ...string) (string, error) {
	args = slices.Insert(args, 0, "-t", target, command)
	cmd := exec.CommandContext(ctx, appctlCmd, args...)
	if _, bounded := ctx.Deadline(); bounded {
		// A child inheriting an output pipe must not hold up the caller on timeout.
		cmd.WaitDelay = time.Second
	}
	output, err := cmd.CombinedOutput()
	if ctxErr := ctx.Err(); ctxErr != nil {
		err = ctxErr
	}
	if err != nil {
		return "", fmt.Errorf("failed to run command %q: %w", cmd.String(), err)
	}
	return string(output), nil
}

// unixctlSocket returns the control socket of the daemon that wrote
// runDir/<target>.pid. ovs-appctl and ovn-appctl find the socket the same way,
// but they first check that the pid in the file is alive, which fails in a
// pod that does not share the PID namespace of the daemon. Connecting to the
// socket needs no such check: a dead daemon refuses the connection. The
// target is returned as it is when the pidfile or the socket is missing.
func unixctlSocket(runDir, target string) string {
	data, err := os.ReadFile(filepath.Join(runDir, target+".pid"))
	if err != nil {
		return target
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		return target
	}
	socket := filepath.Join(runDir, fmt.Sprintf("%s.%d.ctl", target, pid))
	if info, err := os.Stat(socket); err != nil || info.Mode().Type() != os.ModeSocket {
		return target
	}
	return socket
}

func OvnDatabaseControl(db, command string, args ...string) (string, error) {
	return OvnDatabaseControlContext(context.Background(), db, command, args...)
}

// OvnDatabaseControlContext runs a database command with the caller's deadline.
func OvnDatabaseControlContext(ctx context.Context, db, command string, args ...string) (string, error) {
	var socket string
	switch db {
	case "nb", ovnnb.DatabaseName:
		socket = ovnNBCtlSocket
	case "sb", ovnsb.DatabaseName:
		socket = ovnSBCtlSocket
	default:
		return "", fmt.Errorf("unknown db %q", db)
	}
	return AppctlContext(ctx, socket, command, args...)
}

func Appctl(target, command string, args ...string) (string, error) {
	return AppctlContext(context.Background(), target, command, args...)
}

// AppctlContext runs appctl with the caller's deadline and discards partial output on error.
func AppctlContext(ctx context.Context, target, command string, args ...string) (string, error) {
	var cmd string
	switch {
	case strings.IndexRune(target, os.PathSeparator) == 0:
		cmd = cmdOvnAppctl
	case strings.HasPrefix(target, "ovn"):
		cmd = cmdOvnAppctl
		target = unixctlSocket(ovnRunDir, target)
	case strings.HasPrefix(target, "ovs"):
		cmd = cmdOvsAppctl
		target = unixctlSocket(ovsRunDir, target)
	default:
		return "", fmt.Errorf("unknown target %q", target)
	}

	return appctlByTarget(ctx, cmd, target, command, args...)
}
