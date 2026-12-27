package controller

import (
	"context"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/ovs"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

// The allocation and its listeners are published in one status write. A
// rejected edit changes Ready, but leaves both the IP and these sockets held.
type serviceListeners struct {
	ports    []corev1.ServicePort
	session  bool
	recorded bool
}

func requestedServiceListeners(svc *corev1.Service) serviceListeners {
	return serviceListeners{ports: svc.Spec.Ports, session: svc.Spec.SessionAffinity == corev1.ServiceAffinityClientIP}
}

func (l serviceListeners) String() string {
	ports := make([]string, 0, len(l.ports))
	for _, p := range l.ports {
		ports = append(ports, fmt.Sprintf("%s/%d", protocolOrDefault(p.Protocol), p.Port))
	}
	slices.Sort(ports)
	listeners := strings.Join(ports, ",")
	if l.session {
		listeners += " (ClientIP)"
	}
	return listeners
}

// Callers check the IP assignment first. Neither form of the old status
// recorded listeners. Its observed generation identifies the approved spec
// only until the first edit.
func acceptedServiceListeners(svc *corev1.Service) serviceListeners {
	condition := meta.FindStatusCondition(svc.Status.Conditions, ovnLbSvcAllocatedCondition)
	if condition == nil {
		condition = meta.FindStatusCondition(svc.Status.Conditions, ovnLbSvcReadyCondition)
	}
	if condition == nil {
		return serviceListeners{}
	}
	_, raw, recorded := strings.Cut(condition.Message, " on ")
	if !recorded {
		if condition.ObservedGeneration == svc.Generation {
			return requestedServiceListeners(svc)
		}
		return serviceListeners{}
	}
	raw, session := strings.CutSuffix(raw, " (ClientIP)")
	listeners := serviceListeners{session: session, recorded: true}
	for socket := range strings.SplitSeq(raw, ",") {
		proto, number, _ := strings.Cut(socket, "/")
		protocol := corev1.Protocol(proto)
		port, err := strconv.ParseUint(number, 10, 16)
		if err != nil || port == 0 || (protocol != corev1.ProtocolTCP && protocol != corev1.ProtocolUDP && protocol != corev1.ProtocolSCTP) {
			return serviceListeners{recorded: true}
		}
		listeners.ports = append(listeners.ports, corev1.ServicePort{Protocol: protocol, Port: int32(port)})
	}
	return listeners
}

// Withdrawal looks for the UID on every protocol row. Include both the
// current ClusterIP ports and any external ports retained after a refusal.
func serviceReleasePorts(svc *corev1.Service) []corev1.ServicePort {
	ports := slices.Clone(svc.Spec.Ports)
	for _, port := range acceptedServiceListeners(svc).ports {
		if !slices.ContainsFunc(ports, func(p corev1.ServicePort) bool { return p.Port == port.Port }) {
			ports = append(ports, port)
		}
	}
	return ports
}

// Only the approved port/protocol pairs may use the external address. Keep
// names and target ports from the spec for EndpointSlice resolution.
func (c *Controller) serviceExternalPorts(svc *corev1.Service) ([]corev1.ServicePort, error) {
	if !c.ovnLbSvcEnabled() || !isOvnLbSvc(svc, c.config.DefaultLoadBalancerClass) {
		return svc.Spec.Ports, nil
	}
	ips := serviceAddresses(svc)
	if len(ips) == 0 {
		return nil, nil
	}
	accepted := acceptedServiceListeners(svc)
	if !accepted.recorded {
		// A stale legacy spec cannot authorize a shared listener. An older
		// standalone allocation can still serve a refused address move.
		shared := svc.Annotations[util.LoadBalancerSharedIPAnnotation] != ""
		if shared && len(accepted.ports) == 0 {
			return nil, nil
		}
		if shared || len(accepted.ports) == 0 {
			others, err := c.liveServicePeers(svc)
			if err != nil {
				return nil, err
			}
			if _, err := serviceAddressUsers(svc, others, ips); err != nil {
				return nil, nil
			}
		}
		return svc.Spec.Ports, nil
	}
	if accepted.session != requestedServiceListeners(svc).session {
		return nil, nil
	}
	return slices.DeleteFunc(slices.Clone(svc.Spec.Ports), func(port corev1.ServicePort) bool {
		return !servicePortsOverlap(accepted.ports, []corev1.ServicePort{port})
	}), nil
}

// The allocator has one worker. A new or edited sharer must see the
// previous grant before it can take over the shared IPAM claim, even
// when the informer has not delivered that UpdateStatus yet.
func needsLiveServicePeers(svc *corev1.Service) bool {
	shared := svc.Annotations[util.LoadBalancerSharedIPAnnotation] != ""
	if len(serviceAddresses(svc)) == 0 {
		return shared
	}
	previous := acceptedServiceListeners(svc)
	// A user can drop the sharing key in the same edit that changes a
	// listener. The old address can still be in use by another Service.
	return shared && !previous.recorded || previous.String() != requestedServiceListeners(svc).String()
}

func (c *Controller) liveServicePeers(svc *corev1.Service) ([]*corev1.Service, error) {
	services, err := c.config.KubeClient.CoreV1().Services(metav1.NamespaceAll).List(context.Background(), metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	var others []*corev1.Service
	for i := range services.Items {
		other := &services.Items[i]
		if isOvnLbSvc(other, c.config.DefaultLoadBalancerClass) && (other.Namespace != svc.Namespace || other.Name != svc.Name) {
			others = append(others, other)
		}
	}
	slices.SortFunc(others, func(a, b *corev1.Service) int {
		return strings.Compare(serviceOwnerOf(a).key, serviceOwnerOf(b).key)
	})
	return others, nil
}

func (c *Controller) prepareServiceListeners(svc *corev1.Service, ips []string) error {
	current := serviceAddresses(svc)
	previous := acceptedServiceListeners(svc)
	requested := requestedServiceListeners(svc)
	shared := svc.Annotations[util.LoadBalancerSharedIPAnnotation] != ""
	if slices.Equal(current, ips) && (previous.recorded || !shared) && previous.String() == requested.String() {
		return nil
	}
	if len(current) == 0 && !shared {
		return nil
	}
	// A legacy assignment can predate the current spec. Check actual owners
	// before touching any row, then retire only this UID's obsolete records.
	// Keep the old reservation until every release has succeeded.
	vpc, err := c.vpcsLister.Get(c.ovnLbSvcVpc(svc))
	if err != nil {
		return err
	}
	lbs := recordedServiceLoadBalancers(vpc)
	owner := serviceOwnerOf(svc)
	type frontend struct{ lb, socket string }
	var obsolete []frontend
	for _, protocol := range []corev1.Protocol{corev1.ProtocolTCP, corev1.ProtocolUDP, corev1.ProtocolSCTP} {
		for i, lb := range serviceLoadBalancers(lbs, protocol) {
			if lb == "" {
				continue
			}
			row, err := c.OVNNbClient.GetLoadBalancer(lb, true)
			if err != nil {
				return err
			}
			for socket, owners := range ovs.LoadBalancerVipOwners(row) {
				ip, number, err := net.SplitHostPort(socket)
				if err != nil || !containsServiceIP(ips, ip) {
					continue
				}
				wanted := slices.ContainsFunc(requested.ports, func(p corev1.ServicePort) bool {
					return protocolOrDefault(p.Protocol) == protocol && strconv.Itoa(int(p.Port)) == number
				})
				for _, record := range owners {
					if record.Owner != owner.key || record.UID != string(owner.uid) {
						if wanted {
							return &netapi.Refusal{Reason: netv1.ReasonConflict, Message: fmt.Sprintf("cannot share %s on %s with service %s", socket, protocol, record.Owner)}
						}
						continue
					}
					if containsServiceIP(current, ip) && (!wanted || requested.session != (i == 1)) {
						obsolete = append(obsolete, frontend{lb, socket})
					}
				}
			}
		}
	}
	for _, old := range obsolete {
		if _, err := c.OVNNbClient.LoadBalancerReleaseVip(old.lb, old.socket, owner.key, string(owner.uid)); err != nil {
			return err
		}
	}
	return nil
}
