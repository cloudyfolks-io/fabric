package netconvert

import (
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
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
