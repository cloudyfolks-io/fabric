//go:build linux && (amd64 || arm64)

package handoff

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/vishvananda/netlink"

	"github.com/cloudyfolks-io/fabric/pkg/handoff/edge"
	"github.com/cloudyfolks-io/fabric/pkg/handoff/fence"
)

// The disconnected Docker lab supplies a private kernel datapath, empty
// br-int and a peer namespace. Never run this against the host OVSDB.
func TestServiceOVSAttachment(t *testing.T) {
	if os.Getenv("LAB_PACKET_TEST") != "1" || os.Getenv("OVS_RUNDIR") != "/tmp/attach" {
		t.Skip("requires a disposable Docker OVS instance")
	}
	_, err := os.Stat("/.dockerenv")
	require.NoError(t, err)
	ctx := t.Context()
	s := &edge.Service{Interface: "vip-edge", UID: "123-abc", IP: "192.0.2.2"}
	cfg := Config{Edge: edge.Config{Service: s, Chassis: []string{"gw1"}}}
	vs := func(args ...string) string {
		out, err := ovs(ctx, args...)
		require.NoError(t, err)
		return out
	}
	create := func() {
		ip := func(args ...string) {
			_, err := command(ctx, "ip", args...)
			require.NoError(t, err)
		}
		ip("link", "add", s.Interface, "type", "veth", "peer", "name", "peer", "netns", os.Getenv("LAB_PEER_PID"))
		ip("link", "set", s.Interface, "addrgenmode", "none", "up")
	}
	start := func() *listener {
		l := &listener{cfg: cfg}
		require.NoError(t, l.detach(ctx))
		f, err := fence.NewService(s.Interface)
		require.NoError(t, err)
		t.Cleanup(func() {
			require.NoError(t, f.Close())
			require.NoError(t, l.detach(context.Background()))
		})
		l.filter = f
		require.NoError(t, l.attach(ctx))
		require.NoError(t, l.port(ctx))
		require.True(t, fence.IsServiceIncarnation(l.attachmentName()))
		return l
	}
	create()
	l := start()
	name := l.attachmentName()
	require.Equal(t, name, vs("list-ports", "br-int"))
	require.Error(t, l.attach(ctx))
	require.NoError(t, l.filter.Close())
	l = start() // persisted port, same veth
	require.Equal(t, name, l.attachmentName())

	vs("del-port", "br-int", name) // startup preflight removed our port
	require.Error(t, l.port(ctx))  // no reuse of that round's permit
	require.NoError(t, l.port(ctx))
	require.Equal(t, name, vs("list-ports", "br-int"))
	vs("set", "Port", name, "tag=123")
	require.Error(t, l.port(ctx))
	require.Equal(t, "123", vs("get", "Port", name, "tag"))
	vs("clear", "Port", name, "tag")

	// Simulate an unfenced external replacement while OVS has a stale
	// system port. The configured name cannot inherit the registration.
	old, err := netlink.LinkByName(s.Interface)
	require.NoError(t, err)
	require.NoError(t, netlink.LinkDel(old))
	create()
	require.Error(t, l.port(ctx))
	require.Error(t, l.filter.Set(0))
	require.Equal(t, name, vs("list-ports", "br-int"))
	require.Never(t, func() bool {
		link, err := netlink.LinkByName(s.Interface)
		return err != nil || link.Attrs().Name != s.Interface || link.Attrs().MasterIndex != 0
	}, 300*time.Millisecond, 20*time.Millisecond)
	next := start()
	require.NotEqual(t, name, next.attachmentName())
	require.NoError(t, l.detach(ctx)) // stale cleanup cannot remove the replacement
	require.NoError(t, next.port(ctx))

	// Exercise the real supervisor. It must rearm a replacement without
	// restarting the DC process or receiving another writer challenge.
	require.NoError(t, next.filter.Close())
	require.NoError(t, next.detach(ctx))
	cfg.Gateways = []string{"gw1"}
	t.Setenv("NODE_NAME", "gw1")
	stop, err := cfg.startListener(ctx, newLease().candidate("gw1"))
	require.NoError(t, err)
	defer stop()
	port := func() string { return vs("list-ports", "br-int") }
	require.Eventually(t, func() bool { return fence.IsServiceIncarnation(port()) }, 4*time.Second, 100*time.Millisecond)
	oldName := port()
	oldLink, err := netlink.LinkByName(s.Interface)
	require.NoError(t, err)
	require.NoError(t, netlink.LinkDel(oldLink))
	create()
	require.Eventually(t, func() bool {
		name := port()
		return fence.IsServiceIncarnation(name) && name != oldName
	}, 5*time.Second, 100*time.Millisecond)
}
