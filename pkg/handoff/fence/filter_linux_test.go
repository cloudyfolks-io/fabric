//go:build linux && (amd64 || arm64)

package fence

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netlink/nl"
	"golang.org/x/sys/unix"
)

func TestBadSetup(t *testing.T) {
	for _, vlan := range []int{-1, 0, 4095, 4197} {
		_, err := New("uplink", vlan)
		require.Error(t, err)
	}
	_, err := New("", 101)
	require.Error(t, err)
	require.ErrorIs(t, new(Filter).Set(0), os.ErrClosed)
	require.NoError(t, new(Filter).Close())
}

func TestKernelFence(t *testing.T) {
	if os.Getenv("FABRIC_TEST_FENCE") != "1" {
		t.Skip("requires a disposable Linux container with SYS_ADMIN, NET_RAW and NET_ADMIN")
	}
	// The testing goroutine exits with the thread locked to destroy its
	// namespace. Never modify any interface in the original namespace.
	runtime.LockOSThread()
	require.NoError(t, unix.Unshare(unix.CLONE_NEWNET))
	require.NoError(t, netlink.LinkAdd(&netlink.Veth{
		LinkAttrs: netlink.LinkAttrs{Name: "uplink"}, PeerName: "rack",
	}))
	for _, name := range []string{"uplink", "rack"} {
		parent := up(t, name)
		for _, vid := range []int{20, 101} {
			link := fmt.Sprintf("%s.%d", name, vid)
			require.NoError(t, netlink.LinkAdd(&netlink.Vlan{
				LinkAttrs: netlink.LinkAttrs{Name: link, ParentIndex: parent}, VlanId: vid,
			}))
			up(t, link)
		}
	}
	now := func() time.Duration {
		when, err := Now()
		require.NoError(t, err)
		return when
	}
	check := func(admit bool) {
		for _, src := range []string{"uplink", "rack"} {
			require.Equal(t, admit, received(t, src, 101, false), "DC from %s", src)
			require.True(t, received(t, src, 20, false), "other traffic from %s", src)
		}
	}
	check(true)
	first, err := New("uplink", 101)
	require.NoError(t, err)
	check(false)
	deadline := now() + time.Second
	require.NoError(t, first.Set(deadline))
	check(true)
	for _, src := range []string{"uplink", "rack"} {
		require.False(t, received(t, src, 20, true))
	}
	time.Sleep(deadline - now() + 10*time.Millisecond)
	check(false)
	require.NoError(t, first.Set(deadline)) // stale update
	check(false)
	require.NoError(t, first.Set(now()+3*time.Second))
	require.Error(t, first.Set(now()+4*time.Second))
	check(false)
	require.NoError(t, first.Set(now()+3*time.Second))
	check(true)
	_, err = New("uplink", 20) // different VLAN already owns the slot
	require.Error(t, err)
	check(true)
	second, err := New("uplink", 101) // same configuration after restart
	require.NoError(t, err)
	check(false)
	require.Error(t, first.Set(now()+3*time.Second))
	require.NoError(t, first.Close())
	require.NoError(t, second.Set(now()+3*time.Second))
	check(true)
	require.NoError(t, second.Close())
	check(false)
}

func up(t *testing.T, name string) int {
	t.Helper()
	link, err := netlink.LinkByName(name)
	require.NoError(t, err)
	require.NoError(t, netlink.LinkSetUp(link))
	return link.Attrs().Index
}

// Read on the receiving VLAN interface, after TC ingress on the physical
// interface. Capturing on the physical interface alone sees dropped frames.
func received(t *testing.T, src string, vid uint16, stack bool) bool {
	t.Helper()
	dst := "uplink"
	if src == "uplink" {
		dst = "rack"
	}
	send, err := netlink.LinkByName(src)
	require.NoError(t, err)
	recv, err := netlink.LinkByName(fmt.Sprintf("%s.%d", dst, vid))
	require.NoError(t, err)
	proto := nl.Swap16(unix.ETH_P_ALL)
	fd, err := unix.Socket(unix.AF_PACKET, unix.SOCK_RAW, int(proto))
	require.NoError(t, err)
	defer func() { require.NoError(t, unix.Close(fd)) }()
	require.NoError(t, unix.Bind(fd, &unix.SockaddrLinklayer{Ifindex: recv.Attrs().Index, Protocol: proto}))
	var frame [64]byte
	copy(frame[:], recv.Attrs().HardwareAddr)
	copy(frame[6:], send.Attrs().HardwareAddr)
	binary.BigEndian.PutUint16(frame[12:], unix.ETH_P_8021Q)
	binary.BigEndian.PutUint16(frame[14:], 0xe000|vid) // priority bits
	if stack {
		binary.BigEndian.PutUint16(frame[16:], unix.ETH_P_8021Q)
		binary.BigEndian.PutUint16(frame[18:], 101)
		binary.BigEndian.PutUint16(frame[20:], 0x88b5)
	} else {
		binary.BigEndian.PutUint16(frame[16:], 0x88b5)
	}
	copy(frame[48:], "fabric-fence")
	err = unix.Sendto(fd, frame[:], 0, &unix.SockaddrLinklayer{Ifindex: send.Attrs().Index, Protocol: nl.Swap16(unix.ETH_P_8021Q)})
	if !errors.Is(err, unix.ENOBUFS) {
		require.NoError(t, err)
	}
	var packet [256]byte
	for {
		n, err := unix.Poll([]unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}, 40)
		require.NoError(t, err)
		if n == 0 {
			return false
		}
		size, _, err := unix.Recvfrom(fd, packet[:], 0)
		require.NoError(t, err)
		if bytes.Contains(packet[:size], []byte("fabric-fence")) {
			return true
		}
	}
}
