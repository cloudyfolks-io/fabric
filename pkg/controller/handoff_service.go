package controller

import (
	"net/netip"
	"os"
	"slices"

	corev1 "k8s.io/api/core/v1"

	"github.com/cloudyfolks-io/fabric/pkg/util"
)

// Keep the pinned public address out of the OVN Service path even while
// kube-vip status or readiness is changing. Only the handoff may publish
// it. A replacement Service must be registered with its own UID.
func handoffServiceIP(svc *corev1.Service) string {
	if svc == nil || svc.Spec.Type != corev1.ServiceTypeLoadBalancer || svc.Spec.LoadBalancerClass != nil ||
		os.Getenv("FABRIC_HANDOFF_PROVIDER") == "" ||
		svc.UID == "" || string(svc.UID) != os.Getenv("FABRIC_HANDOFF_SERVICE_UID") ||
		svc.Namespace == "" || svc.Namespace != os.Getenv("FABRIC_HANDOFF_SERVICE_NAMESPACE") ||
		svc.Name == "" || svc.Name != os.Getenv("FABRIC_HANDOFF_SERVICE_NAME") {
		return ""
	}
	addr, err := netip.ParseAddr(os.Getenv("FABRIC_HANDOFF_SERVICE_IP"))
	if err != nil || !addr.Is4() || slices.Contains(util.ServiceClusterIPs(*svc), addr.String()) {
		return ""
	}
	return addr.String()
}

// The callers pass newly collected IPs, never informer-owned slices.
func withoutHandoffIP(svc *corev1.Service, ips []string) []string {
	if ip := handoffServiceIP(svc); ip != "" {
		return slices.DeleteFunc(ips, func(candidate string) bool { return canonicalIP(candidate) == ip })
	}
	return ips
}
