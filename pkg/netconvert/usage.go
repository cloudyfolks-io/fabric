package netconvert

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"slices"
	"strings"

	nadv1 "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"
	nadutils "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/utils"
	multustypes "gopkg.in/k8snetworkplumbingwg/multus-cni.v4/pkg/types"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/ipam"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/ovs"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

// usage says which namespaces attach workloads to a Subnet record and use a SecurityGroup
// record, from the pods, the VirtualMachines, also stopped ones, and the address records.
type usage struct {
	subnets    map[string]map[string]bool
	groups     map[string]map[string]bool
	interfaces []workloadInterface
	pools      map[string][]poolDestination
}

func add(m map[string]map[string]bool, key, namespace string) {
	if key == "" || namespace == "" {
		return
	}
	if m[key] == nil {
		m[key] = map[string]bool{}
	}
	m[key][namespace] = true
}

type workloadInterface struct {
	workload       *unstructured.Unstructured
	provider       string
	subnet         string
	explicit       bool
	groups         []string
	security       string
	pool           string
	address        string
	family         string
	namespacePools bool
}

func (nic workloadInterface) object() string {
	group := nic.workload.GroupVersionKind().Group
	if group == "" {
		group = "core"
	}
	return group + "/" + describeKind(nic.workload)
}

type workloadAttachment struct {
	*nadv1.NetworkSelectionElement
	defaultNet bool
}

type attachmentDriver int

const (
	otherDriver attachmentDriver = iota
	fabricDriver
	fabricIPAM
)

// Match getPodAttachmentNet: the Fabric CNI and another CNI using only
// Fabric IPAM use different provider names, including in a plugin chain.
func driverOf(nad *unstructured.Unstructured) (attachmentDriver, error) {
	if nad == nil {
		return otherDriver, errors.New("definition not in the dump")
	}
	config, _, err := unstructured.NestedString(nad.Object, "spec", "config")
	if err != nil {
		return otherDriver, errors.New("invalid spec.config")
	}
	if config == "" {
		return otherDriver, nil
	}
	raw := []byte(config)
	cfg := &multustypes.DelegateNetConf{}
	if json.Unmarshal(raw, &cfg.Conf) != nil || cfg.Conf.Type == "" && multustypes.LoadDelegateNetConfList(raw, cfg) != nil {
		return otherDriver, errors.New("invalid CNI configuration")
	}
	if util.IsOvnNetwork(cfg) {
		return fabricDriver, nil
	}
	if cfg.Conf.IPAM.Type == util.CniTypeName {
		return fabricIPAM, nil
	}
	for _, plugin := range cfg.ConfList.Plugins {
		if plugin.IPAM.Type == util.CniTypeName {
			return fabricIPAM, nil
		}
	}
	return otherDriver, nil
}

// Only a declared attachment may extend a Subnet's namespace selector. A
// template can keep stale provider annotations after a NIC was removed.
func attachments(o *unstructured.Unstructured, a map[string]string) ([]workloadAttachment, bool, error) {
	var all []workloadAttachment
	_, otherDefault := a[util.DefaultNetworkAnnotation]
	if o.GetKind() == "VirtualMachine" {
		networks, _, err := unstructured.NestedSlice(o.Object, "spec", "template", "spec", "networks")
		if err != nil {
			return nil, false, err
		}
		for _, raw := range networks {
			n, ok := raw.(map[string]any)
			if !ok {
				return nil, false, errors.New("invalid VM network")
			}
			multus, found, err := unstructured.NestedMap(n, "multus")
			if err != nil {
				return nil, false, err
			}
			if !found {
				continue
			}
			name, _ := multus["networkName"].(string)
			selected, err := nadutils.ParseNetworkAnnotation(name, o.GetNamespace())
			if err != nil || len(selected) != 1 || selected[0] == nil || selected[0].Name == "" {
				return nil, false, fmt.Errorf("invalid Multus network %q", name)
			}
			all = append(all, workloadAttachment{selected[0], multus["default"] == true})
			otherDefault = otherDefault || multus["default"] == true
		}
		// When KubeVirt supplies the launcher's Multus annotations its
		// declared networks take precedence over a stale template value.
		if len(networks) != 0 {
			return all, !otherDefault, nil
		}
	}
	for _, key := range []string{util.DefaultNetworkAnnotation, nadv1.NetworkAttachmentAnnot} {
		if a[key] == "" {
			continue
		}
		selected, err := nadutils.ParseNetworkAnnotation(a[key], o.GetNamespace())
		if err != nil {
			return nil, false, err
		}
		for _, nad := range selected {
			if nad == nil {
				return nil, false, errors.New("empty Multus attachment")
			}
			all = append(all, workloadAttachment{nad, util.IsDefaultNet(a[util.DefaultNetworkAnnotation], nad)})
		}
	}
	return all, !otherDefault, nil
}

func (c *converter) readUsage() error {
	u := usage{subnets: map[string]map[string]bool{}, groups: map[string]map[string]bool{}, pools: c.namespacePools()}
	definitions := map[string]*unstructured.Unstructured{}
	for _, nad := range c.dump.list(nadv1.SchemeGroupVersion.Group, "NetworkAttachmentDefinition") {
		definitions[nad.GetNamespace()+"/"+nad.GetName()] = nad
	}
	providers := map[string][]string{}
	for name, subnet := range c.subnets {
		if provider := subnet.Spec.Provider; provider != "" && provider != util.OvnProvider {
			providers[provider] = append(providers[provider], name)
		}
	}
	for _, workload := range slices.Concat(c.dump.list("", "Pod"), c.dump.list("kubevirt.io", "VirtualMachine")) {
		a := workload.GetAnnotations()
		if workload.GetKind() == "VirtualMachine" {
			var err error
			a, _, err = unstructured.NestedStringMap(workload.Object, "spec", "template", "metadata", "annotations")
			if err != nil {
				return fmt.Errorf("read template annotations of %s: %w", describeKind(workload), err)
			}
		} else if host, _, _ := unstructured.NestedBool(workload.Object, "spec", "hostNetwork"); host {
			continue
		}
		selected, primary, err := attachments(workload, a)
		if err != nil {
			return fmt.Errorf("read attachments of %s: %w", describeKind(workload), err)
		}
		counts := map[string]int{}
		for _, nad := range selected {
			if nad.Name == "" || nad.Namespace == "" {
				return fmt.Errorf("incomplete Multus attachment of %s", describeKind(workload))
			}
			counts[nad.Name+"."+nad.Namespace]++
		}
		register := func(provider, base, address string, defaultNet bool, driver attachmentDriver) {
			logical := a[fmt.Sprintf(util.LogicalSwitchAnnotationTemplate, provider)]
			if record := c.recordedSubnet(workload, provider, a); record != "" {
				logical = record
			}
			nic := workloadInterface{
				workload: workload, provider: provider, subnet: logical, explicit: logical != "",
				groups:         util.SecurityGroupNames(a[fmt.Sprintf(util.SecurityGroupAnnotationTemplate, provider)]),
				security:       a[fmt.Sprintf(util.PortSecurityAnnotationTemplate, provider)],
				pool:           strings.TrimSpace(a[fmt.Sprintf(util.IPPoolAnnotationTemplate, provider)]),
				address:        address,
				family:         util.NormalizeIPFamily(a[fmt.Sprintf(util.IPFamilyAnnotationTemplate, provider)]),
				namespacePools: defaultNet && a[util.VipAnnotation] == "",
			}
			if nic.address == "" {
				nic.address = a[fmt.Sprintf(util.IPAddressAnnotationTemplate, provider)]
			}
			if base != "" && (!nic.explicit || driver == fabricIPAM) {
				switch records := providers[base]; len(records) {
				case 0:
					nic.subnet = ""
					c.block(nic.object(), "provider %s has no matching Subnet", provider)
				case 1:
					nic.subnet = records[0]
				default:
					c.block(nic.object(), "provider %s matches more than one Subnet. Name the logical switch explicitly", provider)
					return
				}
			}
			// Only the interface's own destination can supply a new
			// binding. A fallback is already bound to this namespace.
			ns := workload.GetNamespace()
			if nic.subnet != "" {
				targets := c.interfaceSubnets(nic, nic.subnet, u.pools[ns])
				if len(targets) == 0 {
					c.block(nic.object(), "no eligible Subnet for the address request of provider %s", provider)
				} else if slices.Contains(targets, nic.subnet) {
					add(u.subnets, nic.subnet, ns)
				}
			}
			for _, group := range nic.groups {
				add(u.groups, group, workload.GetNamespace())
			}
			if len(nic.groups) != 0 || nic.security != "" && nic.security != "true" {
				u.interfaces = append(u.interfaces, nic)
			}
		}
		if primary {
			register(util.OvnProvider, "", "", true, fabricDriver)
		}
		for _, nad := range selected {
			name := nad.Namespace + "/" + nad.Name
			driver, err := driverOf(definitions[name])
			if err != nil {
				c.block(workloadInterface{workload: workload}.object(), "NetworkAttachmentDefinition %s: %v", name, err)
				continue
			}
			if driver == otherDriver {
				continue
			}
			key := nad.Name + "." + nad.Namespace
			base := key + "." + util.OvnProvider
			provider := base
			if driver == fabricIPAM {
				base, provider = key, key
			} else if counts[key] > 1 && nad.InterfaceRequest != "" {
				provider += "." + nad.InterfaceRequest
			}
			address := ""
			if nad.InterfaceRequest != "" {
				address = a[key+".cloudyfolks.io/ip_address."+nad.InterfaceRequest]
			}
			// syncFabricNet replaces the provider address with the Multus
			// request. acquireStaticAddressHelper checks a per-NIC override first.
			if address == "" {
				address = strings.Join(nad.IPRequest, ",")
			}
			register(provider, base, address, nad.defaultNet && driver == fabricDriver, driver)
		}
	}
	for _, ip := range c.ips {
		for _, subnet := range slices.Concat([]string{ip.Spec.Subnet}, ip.Spec.AttachSubnets) {
			add(u.subnets, subnet, ip.Spec.Namespace)
		}
	}
	c.usage = u
	return nil
}

// A VM's launcher changes name, but its ports belong to the VM itself
// with the release's keep-vm-ip setting.
func workloadPort(o *unstructured.Unstructured) (name string, retained bool) {
	if o.GetKind() == "VirtualMachine" {
		return o.GetName(), true
	}
	for _, owner := range o.GetOwnerReferences() {
		switch {
		case owner.Kind == util.KindVirtualMachineInstance && strings.HasPrefix(owner.APIVersion, "kubevirt.io/"):
			return owner.Name, true
		case owner.Kind == util.KindStatefulSet && strings.HasPrefix(owner.APIVersion, "apps/") && strings.HasPrefix(o.GetName(), owner.Name):
			return o.GetName(), true
		}
	}
	return o.GetName(), false
}

// For an allocated tenant interface, recordedAttachments and recordedPod
// correct mutable annotations from the OVN port. A dotted port name alone
// cannot identify a pod, since both pod names and providers may contain dots.
func (c *converter) recordedSubnet(o *unstructured.Unstructured, provider string, a map[string]string) string {
	ns := o.GetNamespace()
	if o.GetKind() != "Pod" || slices.Contains(c.cfg.PlatformNamespaces, ns) {
		return ""
	}
	phase, _, _ := unstructured.NestedString(o.Object, "status", "phase")
	if phase != "Running" && a[fmt.Sprintf(util.AllocatedAnnotationTemplate, provider)] != "true" &&
		a[fmt.Sprintf(util.LogicalSwitchAnnotationTemplate, provider)] == "" {
		return ""
	}
	name, _ := workloadPort(o)
	ip := c.ips[ovs.PodNameToPortName(name, ns, provider)]
	if ip == nil || ip.Spec.Namespace != ns || ip.Spec.PodName != name || !ip.DeletionTimestamp.IsZero() {
		return ""
	}
	subnet := c.subnets[ip.Spec.Subnet]
	if subnet == nil || !util.IsOvnProvider(subnet.Spec.Provider) && subnet.Spec.Provider != "ovn" {
		return ""
	}
	return subnet.Name
}

func (c *converter) retainedSubnet(o *unstructured.Unstructured) string {
	name, retained := workloadPort(o)
	if !retained {
		return ""
	}
	ns := o.GetNamespace()
	ip := c.ips[ovs.PodNameToPortName(name, ns, util.OvnProvider)]
	if ip == nil || !ip.DeletionTimestamp.IsZero() || c.subnets[ip.Spec.Subnet] == nil || !c.boundNamespaces(ip.Spec.Subnet)[ns] {
		return ""
	}
	return ip.Spec.Subnet
}

type poolDestination struct {
	subnet string
	v4, v6 bool
}

func supportsFamily(family string, v4, v6 bool) bool {
	switch family {
	case fabricv1.ProtocolIPv4:
		return v4
	case fabricv1.ProtocolIPv6:
		return v6
	case fabricv1.ProtocolDual:
		return v4 && v6
	default:
		return v4 || v6
	}
}

// The namespace controller lists every non-deleting pool of the namespace.
// Counts and Ready can change before restart. Use IPAM's range and exclusion
// rules with no current allocations to find the families each pool can supply.
func (c *converter) namespacePools() map[string][]poolDestination {
	destinations := map[string][]poolDestination{}
	for i := range c.pools {
		pool := &c.pools[i]
		subnet := c.subnets[pool.Spec.Subnet]
		if !pool.DeletionTimestamp.IsZero() || len(pool.Spec.Namespaces) == 0 || subnet == nil || subnet.Spec.CIDRBlock == "" {
			continue
		}
		space, err := ipam.NewSubnet(subnet.Name, subnet.Spec.CIDRBlock, subnet.Spec.ExcludeIps)
		if err == nil {
			err = space.AddOrUpdateIPPool(pool.Name, pool.Spec.IPs)
		}
		if err != nil {
			c.block(ref("IPPool", pool.Name), "cannot determine its address families: %v", err)
			continue
		}
		ranges := space.IPPools[pool.Name]
		dest := poolDestination{subnet.Name, ranges.V4Available.Len() != 0, ranges.V6Available.Len() != 0}
		for _, ns := range pool.Spec.Namespaces {
			destinations[ns] = append(destinations[ns], dest)
		}
	}
	return destinations
}

// acquireAddress can replace the selected (even retained) default subnet with
// any eligible namespace pool. Membership in a pool grants no subnet access.
func (c *converter) poolSubnets(ns, preferred, family string, pools []poolDestination) []string {
	if subnet := c.subnets[preferred]; subnet != nil {
		protocol := subnet.Spec.Protocol
		if protocol == "" {
			protocol = util.CheckProtocol(subnet.Spec.CIDRBlock)
		}
		if family == "" {
			family = protocol
		} else if protocol != fabricv1.ProtocolDual && family != protocol {
			return nil
		}
	}
	var targets []string
	for _, pool := range pools {
		if pool.subnet != preferred && !c.boundNamespaces(pool.subnet)[ns] {
			continue
		}
		if supportsFamily(family, pool.v4, pool.v6) {
			targets = append(targets, pool.subnet)
		}
	}
	slices.Sort(targets)
	return slices.Compact(targets)
}

func (nic workloadInterface) namedPool() bool {
	return nic.pool != "" && !strings.ContainsAny(nic.pool, ",;") && net.ParseIP(nic.pool) == nil
}

// Resolve explicit addresses and pool choices before inferring ownership.
// Only the primary interface without an explicit destination has to wait
// for the defaults of the converted Subnets.
func (c *converter) interfaceSubnets(nic workloadInterface, preferred string, pools []poolDestination) []string {
	subnet := c.subnets[preferred]
	if nic.explicit || subnet != nil && subnet.Spec.Vlan != "" && subnet.Spec.CIDRBlock == "" {
		return []string{preferred}
	}
	ns := nic.workload.GetNamespace()
	if nic.address != "" || nic.pool != "" && !nic.namedPool() {
		return c.staticSubnets(nic, preferred)
	}
	if nic.namespacePools && nic.pool == "" && len(pools) != 0 {
		if candidates := c.poolSubnets(ns, preferred, nic.family, pools); len(candidates) != 0 {
			return candidates
		}
	}
	return []string{preferred}
}

// Namespace reconciliation puts public defaults before inherited VPC
// defaults. getPodDefaultSubnet skips exhausted switches. Among equally
// preferred switches the lister order is unspecified, so check them all.
func (c *converter) availableDefaults() map[string][]string {
	defaults := map[string][]string{}
	best := map[string]int{}
	for _, name := range slices.Sorted(maps.Keys(c.subnets)) {
		subnet := c.subnets[name]
		converted := c.subnetObjectsBy[name]
		protocol := subnet.Spec.Protocol
		if protocol == "" {
			protocol = util.CheckProtocol(subnet.Spec.CIDRBlock)
		}
		v4, v6 := !subnet.Status.V4AvailableIPs.EqualInt64(0), !subnet.Status.V6AvailableIPs.EqualInt64(0)
		full := protocol != fabricv1.ProtocolMac && !supportsFamily(protocol, v4, v6)
		for ns := range c.boundNamespaces(name) {
			rank := 2
			switch {
			case converted != nil && converted.Namespace == ns && converted.Spec.Default:
				rank = 0
			case c.vpcDefault(name, ns):
				rank = 1
			}
			// If every switch is full, keep checking the next allocation.
			if full {
				rank += 3
			}
			if prior, ok := best[ns]; !ok || rank < prior {
				best[ns] = rank
				defaults[ns] = []string{name}
			} else if rank == prior {
				defaults[ns] = append(defaults[ns], name)
			}
		}
	}
	return defaults
}

// A running port may work until its next allocation. Check stopped VM templates
// as well as pods. Only the operator's configuration can exempt a namespace.
func (c *converter) checkInterfaces() error {
	defaults := c.availableDefaults()
	pools := make(map[string]string, len(c.pools))
	for _, pool := range c.pools {
		pools[pool.Name] = pool.Spec.Subnet
	}
	reported := map[[2]string]bool{}
	for _, nic := range c.usage.interfaces {
		ns := nic.workload.GetNamespace()
		preferred := []string{nic.subnet}
		if nic.subnet == "" && nic.provider == util.OvnProvider {
			switch {
			case nic.namedPool():
				preferred[0] = pools[nic.pool]
			default:
				preferred[0] = c.retainedSubnet(nic.workload)
				if preferred[0] == "" && len(defaults[ns]) != 0 {
					preferred = defaults[ns]
				}
			}
		}
		var targets []string
		for _, record := range preferred {
			targets = append(targets, c.interfaceSubnets(nic, record, c.usage.pools[ns])...)
		}
		if len(targets) == 0 {
			// A group still needs a permitted owner if the destination
			// can't be established from the dump.
			targets = []string{""}
		}
		slices.Sort(targets)
		for _, target := range slices.Compact(targets) {
			subnet := c.subnetObjectsBy[target]
			var owner string
			if subnet != nil {
				owner = subnet.Namespace
			}
			for _, name := range nic.groups {
				namespace := c.groupNamespaces[name]
				use := [2]string{name, ns}
				if namespace != "" && !reported[use] && !netapi.MayUseSecurityGroup(c.cfg, ns, namespace, owner) {
					c.block(ref("SecurityGroup", name), "workloads of the namespace %s use it, which cannot use a group of %s", ns, namespace)
					reported[use] = true
				}
			}
			if subnet != nil && nic.security != "" && nic.security != "true" && !slices.Contains(c.cfg.PlatformNamespaces, ns) {
				c.block(nic.object(), "%s on Subnet %s would be refused when the port is allocated again. Check the workload and platform-namespaces", fmt.Sprintf(util.PortSecurityAnnotationTemplate, nic.provider), target)
			}
		}
	}
	return nil
}

// Each IPRequest is one allocation, even with multiple addresses.
// Only ip_pool gives alternatives (splitIPPool keeps a dual pair).
func (nic workloadInterface) staticRequests() [][]netip.Addr {
	items := []string{nic.address}
	if nic.address == "" {
		items = strings.Split(nic.pool, ";")
		if len(items) == 1 {
			parts := strings.Split(nic.pool, ",")
			if len(parts) != 2 || util.CheckProtocol(parts[0]) == util.CheckProtocol(parts[1]) {
				items = parts
			}
		}
	}
	var requests [][]netip.Addr
	for _, item := range items {
		var request []netip.Addr
		if nic.address == "" {
			item = strings.TrimSpace(item)
		}
		for part := range strings.SplitSeq(item, ",") {
			ip, err := netip.ParseAddr(part)
			if err != nil || ip.Zone() != "" || nic.family != "" && util.CheckProtocol(part) != nic.family {
				request = nil
				break
			}
			request = append(request, ip.Unmap())
		}
		if len(request) != 0 {
			requests = append(requests, request)
		}
	}
	return requests
}

func fitsRequest(ranges []netip.Prefix, request []netip.Addr) bool {
	for _, ip := range request {
		if !slices.ContainsFunc(ranges, func(p netip.Prefix) bool { return p.Contains(ip) }) {
			return false
		}
	}
	return true
}

// Without a logical switch, the allocator can fall back to another bound
// Subnet for a static address or pool. A dump cannot predict which address
// in a pool will be free at restart, so check every possible destination.
func (c *converter) staticSubnets(nic workloadInterface, preferred string) []string {
	requests := nic.staticRequests()
	ns := nic.workload.GetNamespace()
	var targets []string
	for name, subnet := range c.subnets {
		if name != preferred && !c.boundNamespaces(name)[ns] {
			continue
		}
		ranges := prefixes(subnet.Spec.CIDRBlock)
		for _, request := range requests {
			if fitsRequest(ranges, request) {
				targets = append(targets, name)
				break
			}
		}
	}
	slices.Sort(targets)
	return targets
}
