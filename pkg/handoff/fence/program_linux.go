//go:build linux && (amd64 || arm64)

package fence

import (
	"fmt"
	"time"
	"unsafe"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

// These are the Linux UAPI prefixes of union bpf_attr on our two little-endian
// 64-bit targets. Keep pointer fields typed so Go keeps the buffers alive.
// Using just these operations avoids an ELF loader and a build-time BPF toolchain.
func bpf[T any](cmd uintptr, attr *T) (int, error) {
	fd, _, errno := unix.Syscall(unix.SYS_BPF, cmd, uintptr(unsafe.Pointer(attr)), unsafe.Sizeof(*attr)) // #nosec G103 -- bpf(2) UAPI
	if errno != 0 {
		return -1, errno
	}
	return int(fd), nil // #nosec G115 -- success returns a file descriptor or zero
}

// One key holds an absolute deadline in CLOCK_BOOTTIME nanoseconds. Both hooks
// share this map. A hash replaces the whole value atomically, and a fresh map
// has no entry. An old agent cannot update a replacement agent's map.
func newMap() (int, error) {
	return bpf(unix.BPF_MAP_CREATE, &struct {
		kind, keySize, valueSize, capacity, flags uint32
	}{unix.BPF_MAP_TYPE_HASH, 4, 8, 1, unix.BPF_F_RDONLY_PROG})
}

func writeDeadline(fd int, deadline time.Duration) error {
	_, err := bpf(unix.BPF_MAP_UPDATE_ELEM, &struct {
		fd, pad uint32
		key     *uint32
		value   *time.Duration
		flags   uint64
	}{uint32(fd), 0, new(uint32), &deadline, unix.BPF_ANY}) // #nosec G115 -- kernel file descriptor
	return err
}

func loadProgram(fd, vlan int) (int, error) {
	code := classifier(fd, vlan)
	license := []byte("GPL\x00")
	log := make([]byte, 16384)
	prog, err := bpf(unix.BPF_PROG_LOAD, &struct {
		kind, count uint32
		code        *instruction
		license     *byte
		level, size uint32
		log         *byte
	}{unix.BPF_PROG_TYPE_SCHED_CLS, uint32(len(code)), &code[0], &license[0], 1, uint32(len(log)), &log[0]}) // #nosec G115 -- fixed program and verifier buffer sizes
	if err != nil {
		return -1, fmt.Errorf("load handoff classifier: %w (%s)", err, unix.ByteSliceToString(log))
	}
	return prog, nil
}

func programID(fd int) (int, error) {
	var info struct{ kind, id uint32 }
	_, err := bpf(unix.BPF_OBJ_GET_INFO_BY_FD, &struct {
		fd, size uint32
		info     *struct{ kind, id uint32 }
	}{uint32(fd), uint32(unsafe.Sizeof(info)), &info}) // #nosec G115 -- kernel file descriptor
	return int(info.id), err
}

// struct bpf_insn, with the destination in the low nibble of regs.
type instruction struct {
	op, regs uint8
	off      int16
	imm      int32
}

// classifier is shared by ingress and egress. r1 is the __sk_buff argument,
// r2..r4 bound packet reads, r5 holds an EtherType and r0 the VLAN TCI.
// Jump targets are instruction indices, resolved to relative offsets below.
func classifier(fd, vlan int) []instruction {
	const (
		load32 = unix.BPF_LDX | unix.BPF_W | unix.BPF_MEM
		load16 = unix.BPF_LDX | unix.BPF_H | unix.BPF_MEM
		mov    = unix.BPF_ALU64 | unix.BPF_MOV
		add    = unix.BPF_ALU64 | unix.BPF_ADD
		ntohs  = unix.BPF_ALU | unix.BPF_END | unix.BPF_FROM_BE
		jeq    = unix.BPF_JMP | unix.BPF_JEQ
		jne    = unix.BPF_JMP | unix.BPF_JNE
		gotoPC = unix.BPF_JMP | unix.BPF_JA
		call   = unix.BPF_JMP | unix.BPF_CALL
		exit   = unix.BPF_JMP | unix.BPF_EXIT

		// Stable UAPI offsets in struct __sk_buff.
		vlanPresent = 20
		vlanTCI     = 24
		data        = 76
		dataEnd     = 80

		metadata = 13
		inline   = 15
		check    = 21
		lookup   = 26
		next     = 36
		drop     = 38
	)
	// A trunk only gates its configured VLAN. A dedicated veth gates all
	// untagged frames and never permits a VLAN, including priority tag 0.
	untagged := int16(next)
	tagged := instruction{jne, 0, next, int32(vlan)} // #nosec G115 -- VLAN 1..4094 or internal service selector
	if vlan == servicePort {
		untagged = lookup
		tagged = instruction{gotoPC, 0, drop, 0}
	}
	p := []instruction{
		{load32, 0x12, data, 0},
		{load32, 0x13, dataEnd, 0},
		{mov | unix.BPF_X, 0x24, 0, 0},
		{add, 4, 0, 14},
		{unix.BPF_JMP | unix.BPF_JGT | unix.BPF_X, 0x34, drop, 0},
		{load16, 0x25, 12, 0},
		{ntohs, 5, 0, 16},
		{load32, 0x10, vlanPresent, 0},
		{jne, 0, metadata, 0},
		{jeq, 5, inline, unix.ETH_P_8021Q},
		{jeq, 5, inline, unix.ETH_P_8021AD},
		{jeq, 5, inline, 0x9100},
		{gotoPC, 0, untagged, 0},

		metadata: {load32, 0x10, vlanTCI, 0},
		{gotoPC, 0, check, 0},

		inline: {add, 4, 0, 4},
		{unix.BPF_JMP | unix.BPF_JGT | unix.BPF_X, 0x34, drop, 0},
		{load16, 0x20, 14, 0},
		{ntohs, 0, 0, 16},
		{load16, 0x25, 16, 0},
		{ntohs, 5, 0, 16},

		// Reject stacked tags in either representation, mask PCP and DEI,
		// and continue the existing TC chain for unrelated traffic.
		check: {jeq, 5, drop, unix.ETH_P_8021Q},
		{jeq, 5, drop, unix.ETH_P_8021AD},
		{jeq, 5, drop, 0x9100},
		{unix.BPF_ALU64 | unix.BPF_AND, 0, 0, 4095},
		tagged,

		// r0 = bpf_map_lookup_elem(map, &zero)
		lookup: {unix.BPF_ST | unix.BPF_MEM | unix.BPF_W, 10, -4, 0},
		{mov | unix.BPF_X, 0xa2, 0, 0},
		{add, 2, 0, -4},
		{unix.BPF_LD | unix.BPF_DW | unix.BPF_IMM, unix.BPF_PSEUDO_MAP_FD<<4 | 1, 0, int32(fd)}, // #nosec G115 -- kernel file descriptor
		{},
		{call, 0, 0, 1},
		{jeq, 0, drop, 0},
		{unix.BPF_LDX | unix.BPF_DW | unix.BPF_MEM, 6, 0, 0},
		{call, 0, 0, 125}, // bpf_ktime_get_boot_ns()
		{unix.BPF_JMP | unix.BPF_JGE | unix.BPF_X, 0x60, drop, 0},

		next: {mov, 0, 0, int32(netlink.TC_ACT_UNSPEC)},
		{exit, 0, 0, 0},
		drop: {mov, 0, 0, int32(netlink.TC_ACT_SHOT)},
		{exit, 0, 0, 0},
	}
	for i, ins := range p {
		if ins.op&7 == unix.BPF_JMP && ins.op != call && ins.op != exit {
			p[i].off -= int16(i + 1) // #nosec G115 -- 40 instructions
		}
	}
	return p
}
