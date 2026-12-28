//go:build linux && (amd64 || arm64)

// Package fence limits a gateway's access to the tagged DC VLAN and to a
// dedicated untagged service veth. Keep each path disconnected during setup
// and withdraw it on error, including if either kernel hook disappears.
package fence

import (
	"crypto/rand"
	"errors"
	"fmt"
	"math"
	"net"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netlink/nl"
	"golang.org/x/sys/unix"
)

const (
	handle   = 0xfabc
	priority = 1
	// Internal selector only. New rejects VLAN zero.
	servicePort = 0
)

var directions = [...]uint32{netlink.HANDLE_MIN_INGRESS, netlink.HANDLE_MIN_EGRESS}

// Now reads the same boot clock the classifier consults on every packet.
func Now() (time.Duration, error) {
	var ts unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_BOOTTIME, &ts); err != nil {
		return 0, err
	}
	return time.Duration(ts.Nano()), nil
}

// Kernel helpers see the host time namespace even if the agent has an
// offset. A positive offset here could turn a short lease into a long one.
func checkClock() error {
	data, err := os.ReadFile("/proc/self/timens_offsets")
	if errors.Is(err, os.ErrNotExist) { // kernel built without time namespaces
		return nil
	}
	if err != nil {
		return err
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		if fields := strings.Fields(line); len(fields) == 3 && fields[0] == "boottime" && fields[1] == "0" && fields[2] == "0" {
			return nil
		}
	}
	return errors.New("handoff requires an unshifted boot clock")
}

type Filter struct {
	mu         sync.Mutex
	nic        string
	configured string
	index      int
	name       string
	progID     int
	mapFD      int
	service    *serviceIdentity
}

// New attaches a fresh, closed filter for the selected VLAN in both directions.
func New(nic string, vlan int) (*Filter, error) {
	if nic == "" || vlan < 1 || vlan > 4094 {
		return nil, errors.New("handoff requires a NIC and tagged VLAN")
	}
	return attach(nic, vlan)
}

// NewService fences the host end of a dedicated service veth. Move the peer
// into the listener namespace and disable host address autoconfiguration
// before arming. A replacement must be armed before plugging it into OVS.
func NewService(nic string) (*Filter, error) {
	if nic == "" || IsServiceIncarnation(nic) {
		return nil, errors.New("missing or reserved handoff service interface")
	}
	return attach(nic, servicePort)
}

// Interface returns the primary name OVS must use, never a service alias.
func (f *Filter) Interface() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.nic
}

// BindService runs only after removing any previous OVS registration.
// OVS reopens system ports by name, even without the agent. Give each
// veth its own primary name so a replacement created under the configured
// name cannot inherit the row. Preserve that name as a Linux alternative
// name for discovery across agent restarts. Leave failed renames offline.
func (f *Filter) BindService() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.service == nil || f.progID == 0 {
		return errors.New("no active service fence")
	}
	if err := writeDeadline(f.mapFD, 0); err != nil {
		return err
	}
	if err := f.verify(); err != nil {
		return err
	}
	link, err := netlink.LinkByIndex(f.index)
	if err != nil {
		return err
	}
	if link.Attrs().MasterIndex != 0 {
		return errors.New("detach service veth before binding")
	}
	if f.configured != f.nic {
		return nil // same fenced veth after an agent or vswitchd restart
	}
	up := link.Attrs().Flags&net.FlagUp != 0
	if up {
		if err = netlink.LinkSetDown(link); err != nil {
			return err
		}
	}
	name := "fhv" + rand.Text()[:12]
	if err = netlink.LinkSetName(link, name); err != nil {
		return err
	}
	if err = netlink.LinkAddAltName(link, f.configured); err != nil {
		return errors.Join(err, netlink.LinkSetName(link, f.configured))
	}
	f.nic = name
	if up {
		if err = netlink.LinkSetUp(link); err != nil {
			return err
		}
	}
	return f.verify()
}

type serviceIdentity struct {
	mac             string
	peer, namespace int
}

func serviceLink(link netlink.Link) (serviceIdentity, error) {
	a := link.Attrs()
	// Linux NSIDs are signed 32-bit values. Some netlink decoders widen
	// the unassigned sentinel as an unsigned value.
	if link.Type() != "veth" || a.ParentIndex <= 0 || a.NetNsID < 0 || a.NetNsID > math.MaxInt32 || len(a.HardwareAddr) != 6 {
		return serviceIdentity{}, fmt.Errorf("%s must be a dedicated veth with an isolated peer", a.Name)
	}
	addrs, err := netlink.AddrList(link, netlink.FAMILY_ALL)
	if err != nil {
		return serviceIdentity{}, fmt.Errorf("read service addresses on %s: %w", a.Name, err)
	}
	if len(addrs) != 0 {
		return serviceIdentity{}, fmt.Errorf("host service interface %s must have no IP addresses", a.Name)
	}
	return serviceIdentity{mac: a.HardwareAddr.String(), peer: a.ParentIndex, namespace: a.NetNsID}, nil
}

// Never delete or replace a qdisc. Reserve only our own handle at the
// first priority, with distinct identities for tagged and service filters.
func attach(nic string, vlan int) (*Filter, error) {
	if err := checkClock(); err != nil {
		return nil, err
	}
	link, err := netlink.LinkByName(nic)
	if err != nil {
		return nil, err
	}
	f := &Filter{nic: nic, index: link.Attrs().Index, name: fmt.Sprintf("fabric-handoff-%d", vlan)}
	if vlan == servicePort {
		f.configured, f.nic = nic, link.Attrs().Name
		if f.nic != nic && (!IsServiceIncarnation(f.nic) || !slices.Contains(link.Attrs().AltNames, nic)) {
			return nil, errors.New("not a handoff service veth alias")
		}
		id, err := serviceLink(link)
		if err != nil {
			return nil, err
		}
		f.service = &id
		f.name = "fabric-handoff-service"
	}
	q := &netlink.Clsact{QdiscAttrs: netlink.QdiscAttrs{
		LinkIndex: f.index, Handle: netlink.MakeHandle(0xffff, 0), Parent: netlink.HANDLE_CLSACT,
	}}
	if err = netlink.QdiscAdd(q); err != nil && !errors.Is(err, unix.EEXIST) {
		return nil, fmt.Errorf("add clsact: %w", err)
	}

	var existing [len(directions)]bool
	for i, parent := range directions {
		if existing[i], err = f.inspect(link, parent); err != nil {
			return nil, err
		}
	}

	f.mapFD, err = newMap()
	if err != nil {
		return nil, fmt.Errorf("create handoff map: %w", err)
	}
	if err = f.install(vlan, existing); err != nil {
		return nil, errors.Join(err, unix.Close(f.mapFD))
	}
	return f, nil
}

func (f *Filter) install(vlan int, existing [len(directions)]bool) (err error) {
	fd, err := loadProgram(f.mapFD, vlan)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, unix.Close(fd)) }()
	if f.progID, err = programID(fd); err != nil {
		return fmt.Errorf("identify handoff classifier: %w", err)
	}
	for i, parent := range directions {
		// netlink.BpfFilter does not expose TCA_BPF_FLAGS_GEN. Request
		// skip_hw explicitly so both directions use the same kernel map.
		flags := unix.NLM_F_ACK | unix.NLM_F_CREATE
		if !existing[i] {
			flags |= unix.NLM_F_EXCL
		}
		req := nl.NewNetlinkRequest(unix.RTM_NEWTFILTER, flags)
		req.AddData(&nl.TcMsg{
			Family: nl.FAMILY_ALL, Ifindex: int32(f.index), Handle: handle, Parent: parent, // #nosec G115 -- kernel interface index
			Info: netlink.MakeHandle(priority, nl.Swap16(unix.ETH_P_ALL)),
		})
		req.AddData(nl.NewRtAttr(nl.TCA_KIND, nl.ZeroTerminated("bpf")))
		options := nl.NewRtAttr(nl.TCA_OPTIONS, nil)
		options.AddRtAttr(nl.TCA_BPF_FD, nl.Uint32Attr(uint32(fd))) // #nosec G115 -- kernel file descriptor
		options.AddRtAttr(nl.TCA_BPF_NAME, nl.ZeroTerminated(f.name))
		options.AddRtAttr(nl.TCA_BPF_FLAGS, nl.Uint32Attr(nl.TCA_BPF_FLAG_ACT_DIRECT))
		options.AddRtAttr(nl.TCA_BPF_FLAGS_GEN, nl.Uint32Attr(nl.TCA_CLS_FLAGS_SKIP_HW))
		req.AddData(options)
		if _, err = req.Execute(unix.NETLINK_ROUTE, 0); err != nil {
			return fmt.Errorf("attach handoff classifier to %s parent %#x: %w", f.nic, parent, err)
		}
	}
	return f.verify()
}

func (f *Filter) inspect(link netlink.Link, parent uint32) (bool, error) {
	filters, err := netlink.FilterList(link, parent)
	if err != nil {
		return false, err
	}
	found := false
	for _, filter := range filters {
		a := filter.Attrs()
		if a.Priority > priority || (a.Chain != nil && *a.Chain != 0) {
			continue
		}
		b, ok := filter.(*netlink.BpfFilter)
		if found || !ok || a.Priority != priority || a.Handle != handle || a.Protocol != unix.ETH_P_ALL ||
			b.Name != f.name || !b.DirectAction || b.Id == 0 || (f.progID != 0 && b.Id != f.progID) {
			return false, fmt.Errorf("unexpected filter on %s parent %#x at priority %d", f.nic, parent, a.Priority)
		}
		found = true
	}
	return found, nil
}

func (f *Filter) verify() error {
	link, err := netlink.LinkByName(f.nic)
	if err != nil {
		return err
	}
	if link.Attrs().Index != f.index || (f.service != nil && link.Attrs().Name != f.nic) {
		return fmt.Errorf("handoff interface %s was replaced", f.nic)
	}
	if f.service != nil {
		if f.configured != f.nic && !slices.Contains(link.Attrs().AltNames, f.configured) {
			return fmt.Errorf("service veth %s lost its configured name", f.nic)
		}
		id, err := serviceLink(link)
		if err != nil {
			return err
		}
		if id != *f.service {
			return fmt.Errorf("service veth %s changed identity", f.nic)
		}
	}
	for _, parent := range directions {
		ok, err := f.inspect(link, parent)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("missing handoff filter on %s parent %#x", f.nic, parent)
		}
	}
	return nil
}

// Set changes both hooks with one atomic map update. Use zero to close.
// Service grants already stale at validation are rejected. A later stall
// cannot extend an absolute deadline. The kernel enforces expiry.
func (f *Filter) Set(until time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.progID == 0 {
		return os.ErrClosed
	}
	if until == 0 {
		return errors.Join(writeDeadline(f.mapFD, 0), f.verify())
	}
	if err := f.verify(); err != nil {
		return errors.Join(err, writeDeadline(f.mapFD, 0))
	}
	now, err := Now()
	if err == nil && (until < 0 || until > now+3*time.Second || (f.service != nil && until <= now)) {
		err = errors.New("handoff deadline outside permit bounds")
	}
	if err == nil {
		err = writeDeadline(f.mapFD, until)
	}
	if err != nil {
		return errors.Join(err, writeDeadline(f.mapFD, 0))
	}
	return nil
}

// Close leaves the classifiers attached and closed even after process exit.
func (f *Filter) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.progID == 0 {
		return nil
	}
	f.progID = 0
	return errors.Join(writeDeadline(f.mapFD, 0), unix.Close(f.mapFD))
}
