package controller

import (
	"net"
	"net/netip"
	"os"
	"slices"

	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"

	"github.com/cloudyfolks-io/fabric/pkg/ovs"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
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

// A controller upgrade does not change the Service. Retire claims from the
// old writer on initial sync, including removed ports and old affinity rows.
// The OVN transaction rechecks the UID and preserves other owners.
func (c *Controller) retireHandoffFrontends(svc *corev1.Service, ip string) error {
	rows, err := c.OVNNbClient.ListLoadBalancers(func(lb *ovnnb.LoadBalancer) bool {
		return len(lb.ExternalIDs) != 0
	})
	if err != nil {
		return err
	}
	key := svc.Namespace + "/" + svc.Name
	for i := range rows {
		for vip, owners := range ovs.LoadBalancerVipOwners(&rows[i]) {
			host, _, err := net.SplitHostPort(vip)
			if err != nil || canonicalIP(host) != ip {
				continue
			}
			if slices.ContainsFunc(owners, func(owner ovs.LoadBalancerVipOwner) bool {
				return owner.Owner == key && owner.UID == string(svc.UID)
			}) {
				if _, err := c.OVNNbClient.LoadBalancerReleaseVip(rows[i].Name, vip, key, string(svc.UID)); err != nil && !k8serrors.IsNotFound(err) {
					return err
				}
			}
		}
	}
	return nil
}
