package netapi

import (
	"net/netip"
	"strings"

	corev1 "k8s.io/api/core/v1"

	"github.com/cloudyfolks-io/fabric/pkg/util"
)

// Attachment is the router, the switch and the address of the default interface of a pod
// that Fabric has given an address on a router.
func Attachment(pod *corev1.Pod) (router, logicalSwitch string, ip netip.Addr, ok bool) {
	if pod.Spec.HostNetwork || pod.Annotations[util.AllocatedAnnotation] != "true" {
		return "", "", netip.Addr{}, false
	}
	router = pod.Annotations[util.LogicalRouterAnnotation]
	logicalSwitch = pod.Annotations[util.LogicalSwitchAnnotation]
	first, _, _ := strings.Cut(pod.Annotations[util.IPAddressAnnotation], ",")
	ip, err := netip.ParseAddr(first)
	if err != nil || router == "" || logicalSwitch == "" {
		return "", "", netip.Addr{}, false
	}
	return router, logicalSwitch, ip, true
}
