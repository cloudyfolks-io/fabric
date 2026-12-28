package signal

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
)

const kubeVIPAddresses = "kube-vip.io/loadbalancerIPs"

func (r *Reader) checkService(ctx context.Context, holder int) error {
	// A namespaced GET cannot rule out a second owner. Read all claims,
	// including other classes and terminating objects, on every decision.
	list, err := r.services.List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("list Service claims: %w", err)
	}
	ports, err := r.reg.ports(list)
	if err != nil {
		return err
	}
	ep, err := r.endpoints.Get(ctx, r.reg.Name, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("get Service endpoints: %w", err)
	}
	set, err := r.slices.List(ctx, metav1.ListOptions{
		LabelSelector: discoveryv1.LabelServiceName + "=" + r.reg.Name,
	})
	if err != nil {
		return fmt.Errorf("list Service EndpointSlices: %w", err)
	}
	return r.reg.checkEndpoints(ep, set, ports, holder)
}

func claims(svc *corev1.Service, ip string) bool {
	s := &svc.Spec
	if s.LoadBalancerIP == ip || s.ClusterIP == ip || slices.Contains(s.ClusterIPs, ip) || slices.Contains(s.ExternalIPs, ip) {
		return true
	}
	for addr := range strings.SplitSeq(svc.Annotations[kubeVIPAddresses], ",") {
		if strings.TrimSpace(addr) == ip {
			return true
		}
	}
	for _, ingress := range svc.Status.LoadBalancer.Ingress {
		if ingress.IP == ip {
			return true
		}
	}
	return false
}

// Both the public listener and its isolated attachment expose exactly the
// two registered ports. A named target is checked against the resolved
// port in both Endpoints and EndpointSlice below.
type listenerPorts map[string]int32

func (reg Registration) ports(list *corev1.ServiceList) (listenerPorts, error) {
	var service *corev1.Service
	for i := range list.Items {
		candidate := &list.Items[i]
		if !claims(candidate, reg.IP) {
			continue
		}
		if service != nil || candidate.Namespace != reg.Namespace || candidate.Name != reg.Name ||
			string(candidate.UID) != reg.UID || candidate.DeletionTimestamp != nil {
			return nil, errors.New("competing, replaced or retiring public Service")
		}
		service = candidate
	}
	if list.Continue != "" || service == nil {
		return nil, errors.New("missing public Service or incomplete list of claims")
	}
	spec := &service.Spec
	ingress := service.Status.LoadBalancer.Ingress
	addresses := service.Annotations[kubeVIPAddresses]
	if spec.Type != corev1.ServiceTypeLoadBalancer || spec.LoadBalancerClass != nil ||
		spec.ExternalTrafficPolicy != corev1.ServiceExternalTrafficPolicyLocal || spec.PublishNotReadyAddresses ||
		len(spec.Selector) == 0 || len(spec.ExternalIPs) != 0 || spec.LoadBalancerIP != reg.IP ||
		(addresses != "" && addresses != reg.IP) || len(ingress) != 1 || ingress[0].IP != reg.IP ||
		ingress[0].Hostname != "" || len(spec.Ports) != 2 {
		return nil, errors.New("unexpected public Service configuration or status")
	}
	ports := make(listenerPorts, 2)
	for _, port := range spec.Ports {
		if port.Name == "" || ports[port.Name] != 0 || port.Protocol != corev1.ProtocolTCP ||
			(port.Port != 80 && port.Port != 443) ||
			(port.TargetPort.Type == intstr.Int && port.TargetPort.IntVal != port.Port) {
			return nil, errors.New("unexpected public Service ports")
		}
		ports[port.Name] = port.Port
	}
	if spec.Ports[0].Port == spec.Ports[1].Port {
		return nil, errors.New("duplicate public Service port")
	}
	return ports, nil
}

func (reg Registration) matches(node *string, ip string) bool {
	if node == nil {
		return false
	}
	i := slices.Index(reg.Nodes, *node)
	return i >= 0 && reg.Addresses[i] == ip
}

func (reg Registration) owns(refs []metav1.OwnerReference) bool {
	return len(refs) == 1 && refs[0].Controller != nil && *refs[0].Controller && refs[0].APIVersion == "v1" &&
		refs[0].Kind == "Service" && refs[0].Name == reg.Name && string(refs[0].UID) == reg.UID
}

func (reg Registration) checkEndpoints(ep *corev1.Endpoints, set *discoveryv1.EndpointSliceList, ports listenerPorts, holder int) error {
	// The v0.8.9 manager watches legacy Endpoints. The corresponding
	// EndpointSlice supplies Service UID ownership and serving conditions.
	if ep.Namespace != reg.Namespace || ep.Name != reg.Name || ep.DeletionTimestamp != nil ||
		ep.Annotations[corev1.EndpointsOverCapacity] != "" || len(ep.Subsets) != 1 ||
		(len(ep.OwnerReferences) != 0 && !reg.owns(ep.OwnerReferences)) ||
		len(set.Items) != 1 || set.Continue != "" {
		return errors.New("missing, incomplete or ambiguous Service endpoints")
	}
	sl := &set.Items[0]
	if sl.Namespace != reg.Namespace || sl.Labels[discoveryv1.LabelServiceName] != reg.Name ||
		sl.AddressType != discoveryv1.AddressTypeIPv4 || sl.DeletionTimestamp != nil || !reg.owns(sl.OwnerReferences) {
		return errors.New("invalid public EndpointSlice")
	}
	subset := &ep.Subsets[0]
	if len(subset.Ports) != len(ports) || len(sl.Ports) != len(ports) {
		return errors.New("wrong number of public endpoint ports")
	}
	legacy, resolved := listenerPorts{}, listenerPorts{}
	for _, p := range subset.Ports {
		if p.Protocol != corev1.ProtocolTCP {
			return errors.New("non-TCP public endpoint")
		}
		legacy[p.Name] = p.Port
	}
	for _, p := range sl.Ports {
		if p.Protocol == nil || *p.Protocol != corev1.ProtocolTCP || p.Port == nil || p.Name == nil {
			return errors.New("invalid public EndpointSlice port")
		}
		resolved[*p.Name] = *p.Port
	}
	if !maps.Equal(legacy, ports) || !maps.Equal(resolved, ports) {
		return errors.New("public endpoint ports disagree")
	}
	old, current := map[string]bool{}, map[string]bool{}
	for _, group := range []struct {
		ready bool
		addrs []corev1.EndpointAddress
	}{{false, subset.NotReadyAddresses}, {true, subset.Addresses}} {
		for _, addr := range group.addrs {
			if _, seen := old[addr.IP]; seen || !reg.matches(addr.NodeName, addr.IP) {
				return errors.New("unknown or duplicate Service endpoint")
			}
			old[addr.IP] = group.ready
		}
	}
	for _, e := range sl.Endpoints {
		c := e.Conditions
		if c.Ready == nil || c.Serving == nil || *c.Serving != *c.Ready || c.Terminating == nil || *c.Terminating ||
			len(e.Addresses) != 1 || !reg.matches(e.NodeName, e.Addresses[0]) {
			return errors.New("invalid or terminating EndpointSlice entry")
		}
		if _, seen := current[e.Addresses[0]]; seen {
			return errors.New("duplicate EndpointSlice entry")
		}
		current[e.Addresses[0]] = *c.Ready
	}
	if !maps.Equal(old, current) || !current[reg.Addresses[holder]] {
		return errors.New("inconsistent endpoint readiness or no local listener")
	}
	return nil
}
