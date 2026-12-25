package privateip

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

// The keys of a switch port that the engine reads and writes too.
const (
	switchKey  = "ls"
	podKey     = "pod"
	vipsKey    = "vips"
	virtualIP  = "virtual-ip"
	parentsKey = "virtual-parents"
)

// portName cannot be the name of a pod port, which has no colon.
func portName(pip *netv1.PrivateIP, i int) string {
	name := "pip:" + pip.Namespace + ":" + pip.Name
	if i > 0 {
		name += ":ipv6"
	}
	return name
}

func (r *reconciler) virtualPorts() ([]ovnnb.LogicalSwitchPort, error) {
	return r.deps.NB.ListLogicalSwitchPorts(false, nil, func(lsp *ovnnb.LogicalSwitchPort) bool {
		return lsp.Type == "virtual"
	})
}

// ownerOf is the PrivateIP of a port, if a PrivateIP owns it.
func ownerOf(lsp *ovnnb.LogicalSwitchPort) (netapi.Owner, bool) {
	writer, owner, err := netapi.ParseOwner(lsp.ExternalIDs[netapi.OwnerKey])
	return owner, err == nil && writer == netapi.WriterPrivateIP
}

func (r *reconciler) owned(namespace, name string) ([]ovnnb.LogicalSwitchPort, error) {
	ports, err := r.virtualPorts()
	return slices.DeleteFunc(ports, func(lsp ovnnb.LogicalSwitchPort) bool {
		owner, ok := ownerOf(&lsp)
		return !ok || owner.Namespace != namespace || owner.Name != name
	}), err
}

// program makes the virtual ports of pip and the port security of its holders match it.
func (r *reconciler) program(ctx context.Context, pip *netv1.PrivateIP, pool string) error {
	ours, err := r.owned(pip.Namespace, pip.Name)
	if err != nil {
		return err
	}
	var wanted []string
	if len(pip.Spec.Holders) != 0 {
		wanted = pip.Status.Addresses
	}
	for _, port := range ours {
		if port.ExternalIDs[switchKey] != pool || !slices.Contains(wanted, port.Options[virtualIP]) {
			if err := r.unprogram(port); err != nil {
				return err
			}
		}
	}
	if len(wanted) == 0 {
		return nil
	}
	parents, err := r.holderPorts(ctx, pip, pool)
	if err != nil {
		return err
	}
	owner := netapi.Owner{Kind: kind, Namespace: pip.Namespace, Name: pip.Name, UID: pip.UID}
	for i, address := range wanted {
		name, err := r.ensurePort(pip, owner, pool, address, portName(pip, i))
		if err != nil {
			return err
		}
		if err := r.setParents(name, address, parents); err != nil {
			return err
		}
	}
	return nil
}

func carries(lsp *ovnnb.LogicalSwitchPort, pool, address string) bool {
	return lsp.ExternalIDs[switchKey] == pool && lsp.Options[virtualIP] == address
}

func isOf(lsp *ovnnb.LogicalSwitchPort, namespace, name string) bool {
	owner, ok := ownerOf(lsp)
	return ok && owner.Namespace == namespace && owner.Name == name
}

// conflict refuses an address that something else has on the switch. An address that pip has
// a port for already stays with pip, so that what comes later does not take it.
func (r *reconciler) conflict(pip *netv1.PrivateIP, pool string, addresses []string) error {
	ports, err := r.virtualPorts()
	if err != nil {
		return err
	}
	for _, address := range addresses {
		var refusal error
		mine := false
		for i := range ports {
			port := &ports[i]
			switch {
			case !carries(port, pool, address):
			case isOf(port, pip.Namespace, pip.Name):
				mine = true
			case port.Name == pool+"-vip-"+address:
				refusal = &netapi.Refusal{Reason: netv1.ReasonConflict, Message: address + " is in spec.vips of the Subnet record"}
			case netapi.Owned(port.ExternalIDs):
				refusal = &netapi.Refusal{Reason: netv1.ReasonConflict, Message: "port " + port.Name + " of another object has " + address}
			}
		}
		if !mine && refusal != nil {
			return refusal
		}
	}
	return nil
}

// ensurePort returns the virtual port of the address. A port without an owner that carries
// the address already is taken over, so that nothing moves. conflict ran before.
func (r *reconciler) ensurePort(pip *netv1.PrivateIP, owner netapi.Owner, pool, address, name string) (string, error) {
	ports, err := r.virtualPorts()
	if err != nil {
		return "", err
	}
	i := slices.IndexFunc(ports, func(lsp ovnnb.LogicalSwitchPort) bool {
		return carries(&lsp, pool, address) && isOf(&lsp, pip.Namespace, pip.Name)
	})
	if i < 0 {
		i = slices.IndexFunc(ports, func(lsp ovnnb.LogicalSwitchPort) bool { return carries(&lsp, pool, address) })
	}
	if i >= 0 {
		name = ports[i].Name
		if ports[i].ExternalIDs[netapi.OwnerKey] == owner.Value(netapi.WriterPrivateIP) {
			return name, nil
		}
	} else if err := r.deps.NB.CreateVirtualLogicalSwitchPort(name, pool, address); err != nil {
		return "", err
	}
	return name, r.deps.NB.SetLogicalSwitchPortExternalIDs(name, owner.ExternalIDs(netapi.WriterPrivateIP))
}

// holderPorts are the ports of the holders on the switch, sorted.
func (r *reconciler) holderPorts(ctx context.Context, pip *netv1.PrivateIP, pool string) ([]string, error) {
	pods := &corev1.PodList{}
	if err := r.client.List(ctx, pods, client.InNamespace(pip.Namespace)); err != nil {
		return nil, err
	}
	// The engine names the port of a pod after its virtual machine, unless it does not
	// keep the addresses of virtual machines.
	names := map[string]bool{}
	for i := range pods.Items {
		pod := &pods.Items[i]
		if !holds(pip, pod) {
			continue
		}
		names[pip.Namespace+"/"+pod.Name] = true
		if vm := vmName(pod); vm != "" {
			names[pip.Namespace+"/"+vm] = true
		}
	}
	// A virtual machine keeps its port while no pod runs it.
	for _, holder := range pip.Spec.Holders {
		if holder.Kind == netv1.WorkloadVirtualMachine {
			names[pip.Namespace+"/"+holder.Name] = true
		}
	}

	ports, err := r.deps.NB.ListNormalLogicalSwitchPorts(false, map[string]string{switchKey: pool})
	if err != nil {
		return nil, err
	}
	var out []string
	for _, port := range ports {
		if names[port.ExternalIDs[podKey]] {
			out = append(out, port.Name)
		}
	}
	slices.Sort(out)
	return out, nil
}

// setParents writes the parents of a virtual port. The port records who may send from the
// address, so those that leave lose it first, and a failure leaves them recorded.
func (r *reconciler) setParents(name, address string, parents []string) error {
	port, err := r.deps.NB.GetLogicalSwitchPort(name, false)
	if err != nil {
		return err
	}
	for _, former := range splitList(port.Options[parentsKey]) {
		if !slices.Contains(parents, former) {
			if err := r.allow(former, address, false); err != nil {
				return err
			}
		}
	}
	// The same parents listed otherwise are left as they are, as an earlier release
	// listed a virtual machine once for each of its pods.
	recorded := splitList(port.Options[parentsKey])
	slices.Sort(recorded)
	if !slices.Equal(slices.Compact(recorded), parents) {
		if err := r.deps.NB.SetVirtualLogicalSwitchPortVirtualParents(name, strings.Join(parents, ",")); err != nil {
			return err
		}
	}
	for _, parent := range parents {
		if err := r.allow(parent, address, true); err != nil {
			return err
		}
	}
	return nil
}

// unprogram deletes virtual ports and takes their addresses from their parents.
func (r *reconciler) unprogram(ports ...ovnnb.LogicalSwitchPort) error {
	var errs []error
	for _, port := range ports {
		if err := r.setParents(port.Name, port.Options[virtualIP], nil); err != nil {
			errs = append(errs, err)
			continue
		}
		errs = append(errs, r.deps.NB.DeleteLogicalSwitchPort(port.Name))
	}
	return errors.Join(errs...)
}

// revoke takes the addresses from the ports of all holders, also from those that are no
// recorded parent: the engine may have written them from PortVIPs. What a pod asks for
// itself with port_vips stays.
func (r *reconciler) revoke(ctx context.Context, pip *netv1.PrivateIP, pool string, addresses []string) error {
	ports, err := r.holderPorts(ctx, pip, pool)
	if err != nil || len(ports) == 0 {
		return err
	}
	pods := &corev1.PodList{}
	if err := r.client.List(ctx, pods, client.InNamespace(pip.Namespace)); err != nil {
		return err
	}
	suffix := fmt.Sprintf(util.PortVipAnnotationTemplate, "")
	asked := map[string][]string{}
	for i := range pods.Items {
		pod := &pods.Items[i]
		for key, value := range pod.Annotations {
			if !strings.HasSuffix(key, suffix) {
				continue
			}
			for _, name := range []string{pod.Name, vmName(pod)} {
				asked[pip.Namespace+"/"+name] = append(asked[pip.Namespace+"/"+name], splitList(value)...)
			}
		}
	}
	for _, name := range ports {
		port, err := r.deps.NB.GetLogicalSwitchPort(name, true)
		if err != nil {
			return err
		}
		if port == nil {
			continue
		}
		for _, address := range addresses {
			if slices.Contains(asked[port.ExternalIDs[podKey]], address) {
				continue
			}
			if err := r.allow(name, address, false); err != nil {
				return err
			}
		}
	}
	return nil
}

// allow adds the address to what a holder port may send from, or takes it away. The port
// stays a row of the engine, which writes the same from PortVIPs.
func (r *reconciler) allow(name, address string, allowed bool) error {
	port, err := r.deps.NB.GetLogicalSwitchPort(name, true)
	if err != nil || port == nil {
		return err
	}
	vips := splitList(port.ExternalIDs[vipsKey])
	var security []string
	if len(port.PortSecurity) != 0 {
		security = strings.Fields(port.PortSecurity[0])
	}
	if slices.Contains(vips, address) == allowed && (len(security) == 0 || slices.Contains(security, address) == allowed) {
		return nil
	}
	var mac string
	var ips []string
	if len(security) != 0 {
		mac = security[0]
		ips = slices.DeleteFunc(security[1:], func(ip string) bool { return ip == address || slices.Contains(vips, ip) })
	}
	vips = slices.DeleteFunc(vips, func(ip string) bool { return ip == address })
	if allowed {
		vips = append(vips, address)
	}
	return r.deps.NB.SetLogicalSwitchPortSecurity(len(security) != 0, name, mac, strings.Join(ips, ","), strings.Join(vips, ","))
}

func splitList(list string) []string {
	return strings.FieldsFunc(list, func(c rune) bool { return c == ',' })
}

// forget removes what is left of a PrivateIP whose finalizer was taken away. Its address
// stays claimed only where a port tells the pool.
func (r *reconciler) forget(key types.NamespacedName) error {
	if r.deps.Config().DryRun {
		return nil
	}
	ports, err := r.owned(key.Namespace, key.Name)
	if err != nil {
		return err
	}
	for _, port := range ports {
		r.deps.Addresses.Release(port.ExternalIDs[switchKey], claimKey(key.Namespace, key.Name))
	}
	return r.unprogram(ports...)
}

// sweep forgets at start what was removed while the controller did not run.
func (r *reconciler) sweep(ctx context.Context) error {
	ports, err := r.virtualPorts()
	if err != nil {
		// An error here would end the manager of every controller.
		klog.Errorf("sweep the virtual ports: %v", err)
		return nil
	}
	for _, port := range ports {
		owner, ok := ownerOf(&port)
		if !ok {
			continue
		}
		key := types.NamespacedName{Namespace: owner.Namespace, Name: owner.Name}
		err := r.client.Get(ctx, key, &netv1.PrivateIP{})
		if k8serrors.IsNotFound(err) {
			err = r.forget(key)
		}
		if err != nil {
			klog.Errorf("sweep virtual port %s: %v", port.Name, err)
		}
	}
	return nil
}
