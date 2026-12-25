package netconvert

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

const maxHolders = 8

// privateIPs makes a PrivateIP of each Vip that reserves an address. The Vip that is named
// like its Subnet is the source of health checks, which the controller takes over, and the
// Vip of a converted balancer is held by its frontend.
func (c *converter) privateIPs() error {
	for _, o := range c.dump.list(fabricv1.SchemeGroupVersion.Group, "Vip") {
		vip := &fabricv1.Vip{}
		if err := decodeInto(o, vip); err != nil {
			return err
		}
		c.privateIP(vip)
	}
	return nil
}

func (c *converter) privateIP(vip *fabricv1.Vip) {
	object := ref("Vip", vip.Name)
	addresses := slices.DeleteFunc([]string{cmp.Or(vip.Status.V4ip, vip.Spec.V4ip), cmp.Or(vip.Status.V6ip, vip.Spec.V6ip)},
		func(a string) bool { return a == "" })
	if record := c.subnets[vip.Spec.Subnet]; record != nil && len(addresses) != 0 && c.balanced[record.Spec.Vpc+"/"+addresses[0]] {
		return
	}
	if vip.Name == vip.Spec.Subnet {
		c.skip(object, "the source of health checks of its Subnet is taken over by the controller")
		return
	}
	subnet := c.subnetObjectsBy[vip.Spec.Subnet]
	switch {
	case len(addresses) == 0:
		c.skip(object, "it has no address")
		return
	case vip.Spec.Type == util.SwitchLBRuleVip:
		c.block(object, "a Vip of the type %s of the address %s belongs to no converted balancer", vip.Spec.Type, addresses[0])
		return
	case subnet == nil:
		c.block(object, "its Subnet %s is not converted, so nothing keeps its address %s reserved", vip.Spec.Subnet, addresses[0])
		return
	case vip.Spec.Namespace != "" && vip.Spec.Namespace != subnet.Namespace:
		c.block(object, "it is in the namespace %s and its Subnet in %s", vip.Spec.Namespace, subnet.Namespace)
		return
	}
	if pod := c.podWithAddressOf(vip.Name); pod != "" {
		c.block(object, "%s takes its address as its own, so nothing keeps the address reserved after that", pod)
		return
	}
	holders, ok := c.holders(object, vip, subnet.Namespace)
	if !ok || !c.named(object, vip.Name) {
		return
	}

	mac := cmp.Or(vip.Status.Mac, vip.Spec.MacAddress)
	out := &netv1.PrivateIP{
		ObjectMeta: publicMeta(subnet.Namespace, vip.Name, vip),
		Spec:       netv1.PrivateIPSpec{SubnetRef: netv1.LocalRef{Name: subnet.Name}, Address: addresses[0], Holders: holders},
		Status:     netv1.PrivateIPStatus{Addresses: addresses, MAC: mac},
	}
	c.emit("PrivateIP", out)
}

// podWithAddressOf names a pod or virtual machine that has the address of the Vip as its
// interface address.
func (c *converter) podWithAddressOf(vip string) string {
	for _, pod := range c.dump.list("", "Pod") {
		if pod.GetAnnotations()[util.VipAnnotation] == vip {
			return "Pod " + describe(pod)
		}
	}
	for _, vm := range c.dump.list("kubevirt.io", "VirtualMachine") {
		if templateAnnotations(vm)[util.VipAnnotation] == vip {
			return "VirtualMachine " + describe(vm)
		}
	}
	return ""
}

// holders are the workloads whose living pods were virtual parents of the Vip in 1.2.x,
// each once: a virtual machine has a pod for each node that it ran on until they are
// removed. The other pods that name it are reported, because port security of one of them
// may hold the address.
func (c *converter) holders(object string, vip *fabricv1.Vip, namespace string) ([]netv1.WorkloadRef, bool) {
	selector := map[string]string{}
	for _, entry := range vip.Spec.Selector {
		if key, value, ok := strings.Cut(entry, ":"); ok {
			selector[strings.TrimSpace(key)] = strings.TrimSpace(value)
		}
	}
	found := map[string]netv1.WorkloadRef{}
	left := map[string]Finding{}
	for _, pod := range c.dump.list("", "Pod") {
		if pod.GetNamespace() != namespace || !pairs(pod.GetAnnotations(), vip.Name) || !attached(pod.GetAnnotations(), vip.Spec.Subnet) ||
			finished(pod) {
			continue
		}
		holder := netv1.WorkloadRef{Kind: netv1.WorkloadPod, Name: pod.GetName()}
		for _, owner := range pod.GetOwnerReferences() {
			if owner.Kind == util.KindVirtualMachineInstance && strings.HasPrefix(owner.APIVersion, "kubevirt.io/") {
				holder = netv1.WorkloadRef{Kind: netv1.WorkloadVirtualMachine, Name: owner.Name}
			}
		}
		key := holder.Kind + "/" + holder.Name
		var why string
		switch {
		case vip.Spec.Namespace == "":
			why = "the Vip has no spec.namespace, which gave no pod the address"
		case !selected(pod.GetLabels(), selector):
			why = "it does not match the selector of the Vip, though port security let it send from the address"
		}
		if why != "" {
			left[key] = Finding{Object: object, Reason: fmt.Sprintf("the pod %s names it and is no holder: %s; add it to the PrivateIP if it needs the address", describe(pod), why)}
			continue
		}
		for _, owner := range pod.GetOwnerReferences() {
			if holder.Kind == netv1.WorkloadPod && owner.Controller != nil && *owner.Controller && owner.Kind != util.KindStatefulSet {
				c.block(object, "the pod %s is replaced by its %s under another name, and a PrivateIP names its holders", pod.GetName(), owner.Kind)
				return nil, false
			}
		}
		found[key] = holder
	}
	for _, key := range slices.Sorted(maps.Keys(left)) {
		if _, holds := found[key]; !holds {
			c.report.Skipped = append(c.report.Skipped, left[key])
		}
	}

	for _, vm := range c.dump.list("kubevirt.io", "VirtualMachine") {
		key := netv1.WorkloadVirtualMachine + "/" + vm.GetName()
		_, holds := found[key]
		if _, reported := left[key]; vm.GetNamespace() == namespace && !holds && !reported && pairs(templateAnnotations(vm), vip.Name) {
			c.skip(object, "the VirtualMachine %s names it and runs no pod, so it is no holder; add it to the PrivateIP", describe(vm))
		}
	}
	if len(found) > maxHolders {
		c.block(object, "it has %d holders and a PrivateIP takes %d", len(found), maxHolders)
		return nil, false
	}
	var out []netv1.WorkloadRef
	for _, key := range slices.Sorted(maps.Keys(found)) {
		out = append(out, found[key])
	}
	return out, true
}

// pairs says whether the annotations name the Vip as an allowed address pair.
func pairs(annotations map[string]string, vip string) bool {
	return slices.ContainsFunc(strings.Split(annotations[util.AAPsAnnotation], ","), func(n string) bool { return strings.TrimSpace(n) == vip })
}

// attached says whether one interface of the annotations is on the Subnet record.
func attached(annotations map[string]string, subnet string) bool {
	suffix := strings.TrimPrefix(util.LogicalSwitchAnnotationTemplate, "%s")
	for key, value := range annotations {
		if value == subnet && (strings.HasSuffix(key, suffix) || key == util.LogicalSwitchAnnotation) {
			return true
		}
	}
	return false
}

func selected(labels, selector map[string]string) bool {
	for key, value := range selector {
		if labels[key] != value {
			return false
		}
	}
	return true
}

func finished(pod *unstructured.Unstructured) bool {
	phase, _, _ := unstructured.NestedString(pod.Object, "status", "phase")
	return phase == "Succeeded" || phase == "Failed"
}

func templateAnnotations(vm *unstructured.Unstructured) map[string]string {
	out, _, _ := unstructured.NestedStringMap(vm.Object, "spec", "template", "metadata", "annotations")
	return out
}
