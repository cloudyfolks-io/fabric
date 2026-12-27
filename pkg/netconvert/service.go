package netconvert

import (
	"cmp"
	"net/netip"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

func (eip *oldEip) hasServiceLabel() bool {
	_, labelled := eip.Labels[util.LoadBalancerServiceLabel]
	return labelled
}

// The pool controller wrote the addresses in EIP status order, IPv4 first.
// A later failure could replace this condition without clearing ingress.
// Only the observed generation identifies the ports it approved.
func legacyServiceAssignment(svc *corev1.Service, ips string) bool {
	if meta.FindStatusCondition(svc.Status.Conditions, "fabric.cloudyfolks.io/LoadBalancerAllocated") != nil {
		// This condition takes precedence over Ready and is not a pool assignment.
		return false
	}
	ready := meta.FindStatusCondition(svc.Status.Conditions, "fabric.cloudyfolks.io/LoadBalancerReady")
	if ready == nil || ready.Status != metav1.ConditionTrue || ready.Reason != "Allocated" || ready.ObservedGeneration != svc.Generation {
		return false
	}
	pool, ok := strings.CutPrefix(ready.Message, "assigned "+ips+" from pool ")
	return ok && len(validation.IsDNS1123Subdomain(pool)) == 0
}

func (c *converter) serviceEIPAddresses(eip *oldEip) []netip.Addr {
	object := ref("OvnEip", eip.Name)
	network := c.external[eip.Spec.ExternalSubnet]
	if eip.Spec.Type != util.OvnEipTypeNAT || network == nil || network.Spec.Purpose == netv1.PurposeTransit {
		c.block(object, "the Service address has no usable ExternalNetwork for Subnet %s", eip.Spec.ExternalSubnet)
		return nil
	}
	if !eip.Status.Ready || eip.Status.V4Ip == "" && eip.Status.V6Ip == "" ||
		eip.Spec.V4Ip != eip.Status.V4Ip || eip.Spec.V6Ip != eip.Status.V6Ip {
		c.block(object, "the Service address is not ready or disagrees with the OvnEip status")
		return nil
	}
	if eip.Status.Nat != "" {
		c.block(object, "the Service address also records NAT use %q", eip.Status.Nat)
		return nil
	}
	ranges := prefixes(network.Spec.CIDRs...)
	var addresses []netip.Addr
	for i, ip := range []string{eip.Status.V4Ip, eip.Status.V6Ip} {
		if ip == "" {
			continue
		}
		addr, err := netip.ParseAddr(ip)
		if err != nil || addr.Unmap().Is4() != (i == 0) || !slices.ContainsFunc(ranges, func(p netip.Prefix) bool { return p.Contains(addr) }) {
			c.block(object, "the Service address %s is invalid for ExternalNetwork %s", ip, network.Name)
			return nil
		}
		addresses = append(addresses, addr)
	}
	return addresses
}

// The old endpoint worker used the router VIP for a native LoadBalancer
// and both VIP annotations after a change of type. Classless Services
// could take either path. Headless rules retain their own OVN records.
// An annotation identifies a possible borrower, never an assignment.
func legacyServiceVIPAnnotation(svc *corev1.Service, addresses []netip.Addr) string {
	if svc.Spec.ClusterIP == corev1.ClusterIPNone {
		return ""
	}
	class := svc.Spec.LoadBalancerClass
	explicitFabricClass := svc.Spec.Type == corev1.ServiceTypeLoadBalancer && class != nil && *class == util.LoadBalancerClass
	for _, key := range []string{util.RouterLBRuleVipsAnnotation, util.SwitchLBRuleVipsAnnotation} {
		raw := svc.Annotations[key]
		if raw == "" || explicitFabricClass && key == util.SwitchLBRuleVipsAnnotation {
			continue
		}
		for ip := range strings.SplitSeq(raw, ",") {
			if addr, err := netip.ParseAddr(strings.TrimSpace(ip)); err == nil && slices.Contains(addresses, addr.Unmap()) {
				return key
			}
		}
	}
	return ""
}

// Only the donor owned an EIP. Each borrower still needs its own successful
// assignment and its own ports. A transferred label can outlive the original
// Service, so the label must also agree with the UID in the EIP name.
func (c *converter) checkServiceEIP(eip *oldEip, donor *corev1.Service, services []corev1.Service) {
	object := ref("OvnEip", eip.Name)
	label := eip.Labels[util.LoadBalancerServiceLabel]
	if donor == nil || donor.Namespace+"."+donor.Name != label {
		c.block(object, "the Service label %q and lb-<UID> name do not identify the same Service in the dump", label)
		return
	}
	addresses := c.serviceEIPAddresses(eip)
	if len(addresses) == 0 {
		return
	}
	ips := util.GetStringIP(eip.Status.V4Ip, eip.Status.V6Ip)
	share := donor.Annotations[util.LoadBalancerSharedIPAnnotation]
	type frontend struct {
		protocol corev1.Protocol
		port     int32
	}
	ports := map[frontend]string{}
	for i := range services {
		svc := &services[i]
		var ingress []netip.Addr
		for _, entry := range svc.Status.LoadBalancer.Ingress {
			addr, _ := netip.ParseAddr(entry.IP)
			ingress = append(ingress, addr.Unmap())
		}
		class := svc.Spec.LoadBalancerClass
		native := svc.Spec.Type == corev1.ServiceTypeLoadBalancer && (class == nil || *class == util.LoadBalancerClass)
		if svc != donor && !slices.ContainsFunc(ingress, func(addr netip.Addr) bool { return slices.Contains(addresses, addr) }) {
			if key := legacyServiceVIPAnnotation(svc, addresses); key != "" {
				c.block(object, "Service %s still lists an address from %s in %s without matching ingress. Reconcile it with the old controller and export again", describe(svc), ips, key)
				return
			}
			continue
		}
		name := describe(svc)
		if svc.Namespace == "" || svc.Name == "" || svc.UID == "" || !native {
			c.block(object, "cannot identify Service %s as a Fabric LoadBalancer with a UID", name)
			return
		}
		if !slices.Equal(ingress, addresses) || !legacyServiceAssignment(svc, ips) {
			c.block(object, "Service %s needs matching ingress and LoadBalancerReady=True (Allocated) for %s at the current generation. Reconcile it with the old controller and export again", name, ips)
			return
		}
		if svc != donor && (svc.UID == donor.UID || share == "" || svc.Annotations[util.LoadBalancerSharedIPAnnotation] != share) {
			c.block(object, "Service %s cannot share %s with %s", name, ips, describe(donor))
			return
		}
		for _, port := range svc.Spec.Ports {
			key := frontend{cmp.Or(port.Protocol, corev1.ProtocolTCP), port.Port}
			if other := ports[key]; other != "" {
				c.block(object, "Services %s and %s both use %s port %d on %s", other, name, key.protocol, key.port, ips)
				return
			}
			ports[key] = name
		}
		if class == nil {
			c.skip("core/Service "+name, "keep --default-load-balancer-class enabled to retain its Fabric address")
		}
	}
	c.skip(object, "Service %s keeps %s", describe(donor), ips)
}
