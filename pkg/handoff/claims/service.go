// Package claims checks Kubernetes Service ownership independently of OVN.
package claims

import (
	"net/netip"
	"slices"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
)

const (
	routerVIP       = "fabric.cloudyfolks.io/router_lb_vip"
	switchVIP       = "fabric.cloudyfolks.io/switch_lb_vip"
	router          = "fabric.cloudyfolks.io/logical_router"
	vpc             = "fabric.cloudyfolks.io/vpc"
	loadBalancerIPs = "lb.fabric.cloudyfolks.io/ips"
	KubeVIP         = "kube-vip.io/loadbalancerIPs"
)

var otherKeys = []string{switchVIP, loadBalancerIPs, "metallb.io/loadBalancerIPs", "metallb.universe.tf/loadBalancerIPs"}

// hasAlternativeAddress reports competing controller annotations even
// when they currently spell the same IP.
func hasAlternativeAddress(svc *corev1.Service) bool {
	for _, key := range otherKeys {
		if svc.Annotations[key] != "" {
			return true
		}
	}
	return false
}

func ReservedElsewhere(svc *corev1.Service) bool {
	return hasAlternativeAddress(svc) || svc.Annotations[routerVIP] != ""
}

type Owner struct {
	Identity  string
	Router    string
	Listeners map[string]int32
}

func Addresses(svc *corev1.Service) map[string]bool {
	s := &svc.Spec
	ips := map[string]bool{}
	add := func(raw string) {
		if a, err := netip.ParseAddr(strings.TrimSpace(raw)); err == nil {
			ips[a.Unmap().String()] = true
		}
	}
	add(s.ClusterIP)
	add(s.LoadBalancerIP)
	for _, ip := range s.ClusterIPs {
		add(ip)
	}
	for _, ip := range s.ExternalIPs {
		add(ip)
	}
	for _, key := range slices.Concat(otherKeys, []string{KubeVIP, routerVIP}) {
		for ip := range strings.SplitSeq(svc.Annotations[key], ",") {
			add(ip)
		}
	}
	for _, ingress := range svc.Status.LoadBalancer.Ingress {
		add(ingress.IP)
	}
	return ips
}

// A router LB rule creates one headless Service. Deny an address if
// any other Service claims it, including a terminating Service, a
// different class or an object whose annotations are still converging.
func Index(list *corev1.ServiceList) map[string]*Owner {
	if list == nil || list.Continue != "" || list.ResourceVersion == "" {
		return nil
	}
	seen := map[string]bool{}
	out := map[string]*Owner{}
	for i := range list.Items {
		svc := &list.Items[i]
		for ip := range Addresses(svc) {
			if seen[ip] {
				delete(out, ip)
				continue
			}
			seen[ip] = true
			if owner := generated(svc, ip); owner != nil {
				out[ip] = owner
			}
		}
	}
	return out
}

func generated(svc *corev1.Service, ip string) *Owner {
	s, a := &svc.Spec, svc.Annotations
	if svc.DeletionTimestamp != nil || svc.UID == "" || svc.Namespace == "" || !strings.HasPrefix(svc.Name, "rlr-") ||
		a[routerVIP] != ip || a[router] == "" || a[vpc] != a[router] || hasAlternativeAddress(svc) || a[KubeVIP] != "" ||
		s.Type != corev1.ServiceTypeClusterIP || s.ClusterIP != corev1.ClusterIPNone || !slices.Equal(s.ClusterIPs, []string{corev1.ClusterIPNone}) ||
		len(s.ExternalIPs) != 0 || s.LoadBalancerIP != "" || s.LoadBalancerClass != nil || len(svc.Status.LoadBalancer.Ingress) != 0 ||
		len(s.Ports) == 0 {
		return nil
	}
	owner := &Owner{Identity: svc.Namespace + "/" + svc.Name + "/" + string(svc.UID), Router: a[router], Listeners: map[string]int32{}}
	for _, p := range s.Ports {
		if p.Port < 1 || p.Port > 65535 || p.TargetPort.Type != intstr.Int || p.TargetPort.IntVal < 1 || p.TargetPort.IntVal > 65535 ||
			!slices.Contains([]corev1.Protocol{corev1.ProtocolTCP, corev1.ProtocolUDP, corev1.ProtocolSCTP}, p.Protocol) {
			return nil
		}
		key := strings.ToLower(string(p.Protocol)) + "/" + ip + ":" + strconv.Itoa(int(p.Port))
		if owner.Listeners[key] != 0 {
			return nil
		}
		owner.Listeners[key] = p.TargetPort.IntVal
	}
	return owner
}
