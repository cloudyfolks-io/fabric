package collector

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"path/filepath"
)

// Bound the work on a corrupt or unexpectedly large snapshot, independently
// of the socket deadline. Commands are fixed strings, never derived from OVN.
const maxReply = 8 << 20

type vty struct {
	net.Conn
	stop func() bool
}

func openVTY(ctx context.Context, dir, daemon string) (*vty, error) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", filepath.Join(dir, daemon+".vty"))
	if err != nil {
		return nil, err
	}
	v := &vty{conn, context.AfterFunc(ctx, func() { _ = conn.Close() })}
	deadline, _ := ctx.Deadline()
	if err = conn.SetDeadline(deadline); err == nil {
		// bfdd requires enable mode even for its read-only JSON show command.
		_, err = v.command("enable")
	}
	if err != nil {
		v.Close()
		return nil, fmt.Errorf("open %s VTY: %w", daemon, err)
	}
	return v, nil
}

func (v *vty) Close() error {
	v.stop()
	return v.Conn.Close()
}

func (v *vty) show(command string, out any) error {
	reply, err := v.command(command)
	if err == nil {
		err = json.Unmarshal(reply, out)
	}
	if err != nil {
		return fmt.Errorf("%s: %w", command, err)
	}
	return nil
}

// VTYSH sends a NUL-terminated command. The reply is text followed by
// three NULs and a one-byte status. A short frame is never a successful read.
func (v *vty) command(command string) ([]byte, error) {
	if _, err := io.WriteString(v, command+"\x00"); err != nil {
		return nil, err
	}
	r := bufio.NewReader(io.LimitReader(v, maxReply+4))
	reply, err := r.ReadBytes(0)
	if err != nil {
		return nil, err
	}
	var trailer [3]byte
	if _, err = io.ReadFull(r, trailer[:]); err != nil {
		return nil, err
	}
	if trailer != [3]byte{} || r.Buffered() != 0 {
		return nil, errors.New("bad FRR response or unsuccessful VTY command")
	}
	return reply[:len(reply)-1], nil
}
