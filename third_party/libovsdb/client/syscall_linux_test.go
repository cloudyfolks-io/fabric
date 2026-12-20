//go:build linux

package client

import (
	"crypto/tls"
	"net"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// TestSetTCPUserTimeoutOnTLS checks that the TCP user timeout reaches the
// socket of an ssl: connection too (Fabric S1-B: a silent host cut kept
// fabric-controller off OVN for 113 s).
func TestSetTCPUserTimeoutOnTLS(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		c, err := l.Accept()
		if err == nil {
			defer c.Close()
			time.Sleep(2 * time.Second)
		}
	}()
	raw, err := net.Dial("tcp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	conn := tls.Client(raw, &tls.Config{InsecureSkipVerify: true}) //nolint:gosec // no handshake happens
	defer conn.Close()
	if err := setTCPUserTimeout(conn, 3*time.Second); err != nil {
		t.Fatal(err)
	}
	rc, err := raw.(*net.TCPConn).SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var got int
	var serr error
	if err := rc.Control(func(fd uintptr) {
		got, serr = syscall.GetsockoptInt(int(fd), syscall.IPPROTO_TCP, unix.TCP_USER_TIMEOUT)
	}); err != nil || serr != nil {
		t.Fatal(err, serr)
	}
	if got != 3000 {
		t.Fatalf("TCP_USER_TIMEOUT = %d ms, want 3000", got)
	}
}
