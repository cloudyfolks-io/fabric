package netconvert

import (
	"fmt"
	"maps"
	"net"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

// usage says which namespaces attach workloads to a Subnet record and use a SecurityGroup
// record, from the pods, the VirtualMachines, also stopped ones, and the address records.
type usage struct {
	subnets map[string]map[string]bool
	groups  map[string]map[string]bool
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

func (u usage) annotations(namespace string, annotations map[string]any) {
	for key, value := range annotations {
		domain, name, _ := strings.Cut(key, "/")
		text, ok := value.(string)
		if !ok || !strings.HasSuffix(domain, "fabric.cloudyfolks.io") {
			continue
		}
		switch name {
		case "logical_switch":
			add(u.subnets, text, namespace)
		case "security_groups":
			for group := range strings.SplitSeq(text, ",") {
				add(u.groups, strings.TrimSpace(group), namespace)
			}
		}
	}
}

func readUsage(d *Dump) (usage, error) {
	u := usage{subnets: map[string]map[string]bool{}, groups: map[string]map[string]bool{}}
	for _, pod := range d.list("", "Pod") {
		annotations, _, _ := unstructured.NestedMap(pod.Object, "metadata", "annotations")
		u.annotations(pod.GetNamespace(), annotations)
	}
	for _, vm := range d.list("kubevirt.io", "VirtualMachine") {
		annotations, _, _ := unstructured.NestedMap(vm.Object, "spec", "template", "metadata", "annotations")
		u.annotations(vm.GetNamespace(), annotations)
	}
	ips, err := decode[fabricv1.IP](d, fabricv1.SchemeGroupVersion.Group, "IP")
	if err != nil {
		return u, err
	}
	for _, ip := range ips {
		for _, subnet := range slices.Concat([]string{ip.Spec.Subnet}, ip.Spec.AttachSubnets) {
			add(u.subnets, subnet, ip.Spec.Namespace)
		}
	}
	return u, nil
}

// A running port may work until its next allocation. Check stopped VM templates
// as well as pods. Only the operator's configuration can exempt a namespace.
func (c *converter) checkPortSecurity() error {
	defaults := map[string]string{}
	// Legacy bindings survive as records. A public default on the
	// namespace wins over the inherited Vpc default on a shared Subnet.
	for _, name := range slices.Sorted(maps.Keys(c.subnetObjectsBy)) {
		for ns := range c.boundNamespaces(name) {
			if defaults[ns] == "" || c.vpcDefault(name, ns) {
				defaults[ns] = name
			}
		}
	}
	for name, subnet := range c.subnetObjectsBy {
		if subnet.Spec.Default {
			defaults[subnet.Namespace] = name
		}
	}
	pools := make(map[string]string, len(c.pools))
	for _, pool := range c.pools {
		pools[pool.Name] = pool.Spec.Subnet
	}
	check := func(o *unstructured.Unstructured, group string, annotations map[string]string) {
		if slices.Contains(c.cfg.PlatformNamespaces, o.GetNamespace()) {
			return
		}
		for key, value := range annotations {
			provider, ok := strings.CutSuffix(key, ".cloudyfolks.io/port_security")
			if !ok || value == "" || value == "true" {
				continue
			}
			record := annotations[fmt.Sprintf(util.LogicalSwitchAnnotationTemplate, provider)]
			if record == "" && provider == util.OvnProvider {
				pool := strings.TrimSpace(annotations[util.IPPoolAnnotation])
				if pool != "" && !strings.ContainsAny(pool, ",;") && net.ParseIP(pool) == nil {
					record = pools[pool]
				} else {
					record = defaults[o.GetNamespace()]
				}
			}
			if c.subnetObjectsBy[record] != nil {
				c.block(group+"/"+describeKind(o), "%s on Subnet %s would be refused when the port is allocated again. Check the workload and platform-namespaces", key, record)
			}
		}
	}
	for _, pod := range c.dump.list("", "Pod") {
		check(pod, "core", pod.GetAnnotations())
	}
	for _, vm := range c.dump.list("kubevirt.io", "VirtualMachine") {
		annotations, _, err := unstructured.NestedStringMap(vm.Object, "spec", "template", "metadata", "annotations")
		if err != nil {
			return fmt.Errorf("read template annotations of %s: %w", describeKind(vm), err)
		}
		check(vm, "kubevirt.io", annotations)
	}
	return nil
}
