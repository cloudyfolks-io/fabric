package handoff

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"

	"github.com/cloudyfolks-io/fabric/pkg/handoff/fence"
)

func (l *listener) attachmentName() string {
	if l.filter != nil {
		return l.filter.Interface()
	}
	return l.cfg.Edge.Service.Interface
}

// On agent startup the old veth may be gone. Find the registration by
// logical port and remove only the exact, single-interface service port.
// On shutdown never follow a newer agent to a different incarnation.
func (l *listener) detach(ctx context.Context) error {
	s := l.cfg.Edge.Service
	name := l.attachmentName()
	if l.filter == nil {
		previous, err := ovs(ctx, "--data=bare", "--no-heading", "--columns=name", "find", "Interface",
			"external_ids:iface-id="+strconv.Quote(s.Port(l.index)))
		if err != nil {
			return err
		}
		if previous != "" && previous != name {
			if !fence.IsServiceIncarnation(previous) {
				return fmt.Errorf("unexpected service interface %q", previous)
			}
			name = previous
		}
	}
	id, err := ovs(ctx, "--if-exists", "get", "Interface", name, "_uuid")
	if err != nil || id == "" {
		return err
	}
	_, err = ovs(ctx, "wait-until", "Interface", id, "name="+strconv.Quote(name),
		"external_ids:iface-id="+strconv.Quote(s.Port(l.index)), "external_ids:fabric-handoff-service="+strconv.Quote(s.UID),
		"--", "wait-until", "Port", name, "interfaces="+id, "--", "del-port", "br-int", name)
	return err
}

func (l *listener) attach(ctx context.Context) error {
	s := l.cfg.Edge.Service
	// Refuse a pre-existing registration, including a port under the
	// configured name that may now resolve to the veth through its alias.
	rows, err := ovs(ctx, "--data=bare", "--no-heading", "--columns=_uuid",
		"find", "Interface", "external_ids:iface-id="+strconv.Quote(s.Port(l.index)),
		"--", "--if-exists", "get", "Interface", s.Interface, "_uuid",
		"--", "--if-exists", "get", "Interface", l.attachmentName(), "_uuid")
	if err != nil {
		return err
	}
	if rows != "" {
		return errors.New("detach existing OVS service port before attaching")
	}
	if err = l.filter.BindService(); err != nil {
		return err
	}
	name := l.attachmentName()
	_, err = ovs(ctx, "add-port", "br-int", name, "--", "set", "Interface", name,
		"external_ids:iface-id="+strconv.Quote(s.Port(l.index)), "external_ids:fabric-handoff-service="+strconv.Quote(s.UID))
	if err != nil {
		return err
	}
	return l.checkPort(ctx)
}

func (l *listener) port(ctx context.Context) error {
	if err := l.checkPort(ctx); err != nil {
		// Startup removes persisted registrations before starting vswitchd.
		// Even a successful recovery must wait for a fresh observation.
		return errors.Join(err, l.recoverPort(ctx))
	}
	return nil
}

func (l *listener) recoverPort(ctx context.Context) error {
	if err := l.filter.Set(0); err != nil {
		return err
	}
	return l.attach(ctx)
}

func (l *listener) checkPort(ctx context.Context) error {
	s := l.cfg.Edge.Service
	name := l.attachmentName()
	data, err := ovs(ctx, "--no-heading", "--data=bare", "port-to-br", name,
		"--", "get", "Open_vSwitch", ".", "external_ids:system-id",
		"--", "get", "Interface", name, "external_ids:iface-id", "external_ids:fabric-handoff-service", "type", "ofport",
		"--", "get", "Port", name, "tag", "trunks", "vlan_mode",
		"--", "get", "Interface", name, "_uuid", "ifindex",
		"--", "get", "Port", name, "interfaces",
		"--", "--columns=name", "find", "Interface", "external_ids:iface-id="+strconv.Quote(s.Port(l.index)))
	if err != nil {
		return err
	}
	fields := strings.Split(data, "\n")
	for i := range fields {
		fields[i] = strings.Trim(fields[i], "\"")
	}
	if len(fields) != 13 || fields[0] != "br-int" || fields[1] != l.cfg.Edge.Chassis[l.index] ||
		fields[2] != s.Port(l.index) || fields[3] != s.UID || fields[4] != "" && fields[4] != "system" ||
		fields[6] != "[]" || fields[7] != "[]" || fields[8] != "[]" ||
		fields[11] != "["+fields[9]+"]" || fields[12] != name {
		return fmt.Errorf("unexpected OVS service attachment %q", fields)
	}
	nic, err := net.InterfaceByName(name)
	if err != nil || strconv.Itoa(nic.Index) != fields[10] {
		return errors.New("OVS service interface index mismatch")
	}
	if ofport, err := strconv.Atoi(fields[5]); err != nil || ofport <= 0 {
		return errors.New("unbound OVS service attachment")
	}
	return nil
}
