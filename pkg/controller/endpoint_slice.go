package controller

import (
	"context"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"maps"
	"net"
	"reflect"
	"slices"
	"strings"

	v1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/ovs"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

type IPPortMapping map[string]string

func getServiceForEndpointSlice(endpointSlice *discoveryv1.EndpointSlice) string {
	if endpointSlice != nil && endpointSlice.Labels != nil {
		return endpointSlice.Labels[discoveryv1.LabelServiceName]
	}

	return ""
}

func findServiceKey(endpointSlice *discoveryv1.EndpointSlice) string {
	service := getServiceForEndpointSlice(endpointSlice)
	if service == "" {
		return ""
	}

	return endpointSlice.Namespace + "/" + service
}

func (c *Controller) enqueueAddEndpointSlice(obj any) {
	if !c.config.EnableLb {
		return
	}

	key := findServiceKey(obj.(*discoveryv1.EndpointSlice))
	if key != "" {
		klog.V(3).Infof("enqueue add endpointSlice %s", key)
		c.addOrUpdateEndpointSliceQueue.Add(key)
		if c.ovnLbSvcEnabled() {
			c.addOrUpdateOvnLbSvcQueue.Add(key)
		}
	}
}

func (c *Controller) enqueueUpdateEndpointSlice(oldObj, newObj any) {
	if !c.config.EnableLb {
		return
	}

	oldEndpointSlice := oldObj.(*discoveryv1.EndpointSlice)
	newEndpointSlice := newObj.(*discoveryv1.EndpointSlice)
	if oldEndpointSlice.ResourceVersion == newEndpointSlice.ResourceVersion {
		return
	}

	if len(oldEndpointSlice.Endpoints) == 0 && len(newEndpointSlice.Endpoints) == 0 {
		return
	}

	if getServiceForEndpointSlice(oldEndpointSlice) == getServiceForEndpointSlice(newEndpointSlice) &&
		reflect.DeepEqual(oldEndpointSlice.Endpoints, newEndpointSlice.Endpoints) &&
		reflect.DeepEqual(oldEndpointSlice.Ports, newEndpointSlice.Ports) {
		return
	}

	key := findServiceKey(newEndpointSlice)
	if key != "" {
		klog.V(3).Infof("enqueue update endpointSlice for service %s", key)
		c.addOrUpdateEndpointSliceQueue.Add(key)
		if c.ovnLbSvcEnabled() {
			c.addOrUpdateOvnLbSvcQueue.Add(key)
		}
	}
}

func (c *Controller) handleUpdateEndpointSlice(key string) error {
	namespace, name, err := cache.SplitMetaNamespaceKey(key)
	if err != nil {
		utilruntime.HandleError(fmt.Errorf("invalid resource key: %s", key))
		return nil
	}

	c.svcKeyMutex.LockKey(key)
	defer func() { _ = c.svcKeyMutex.UnlockKey(key) }()
	klog.Infof("handle update endpointSlice for service %s", key)

	cachedService, err := c.servicesLister.Services(namespace).Get(name)
	if err != nil {
		if errors.IsNotFound(err) {
			return nil
		}
		klog.Error(err)
		return err
	}

	if cachedService.DeletionTimestamp != nil || len(getVipIps(cachedService)) == 0 {
		return nil
	}

	endpointSlices, err := c.endpointSlicesLister.EndpointSlices(namespace).List(labels.Set{discoveryv1.LabelServiceName: name}.AsSelector())
	if err != nil {
		if errors.IsNotFound(err) {
			return nil
		}
		klog.Error(err)
		return err
	}
	ctx := context.Background()
	svc, err := c.config.KubeClient.CoreV1().Services(namespace).Get(ctx, name, metav1.GetOptions{})
	if errors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if svc.DeletionTimestamp != nil {
		return nil
	}
	if svc.UID != cachedService.UID || svc.ResourceVersion != cachedService.ResourceVersion {
		return fmt.Errorf("service %s changed before its endpoints could be applied", key)
	}
	handoffIP := handoffServiceIP(svc)
	if handoffIP != "" {
		if err := c.retireHandoffFrontends(svc, handoffIP); err != nil {
			return err
		}
	}
	endpointSlices = slices.DeleteFunc(endpointSlices, func(slice *discoveryv1.EndpointSlice) bool {
		owner := metav1.GetControllerOf(slice)
		return owner != nil && owner.APIVersion == "v1" && owner.Kind == "Service" && (owner.Name != svc.Name || owner.UID != svc.UID)
	})

	var (
		vpcName, subnetName  string
		externalVIPNode      string
		serviceL2StatusReady = true
		ignoreHealthCheck    = true
		isPreferLocalBackend = false
	)

	annotationVips := withoutHandoffIP(svc, serviceAnnotationVips(svc))
	lbVips := withoutHandoffIP(svc, getVipIps(svc))
	if c.ovnLbSvcEnabled() && isOvnLbSvc(svc, c.config.DefaultLoadBalancerClass) {
		annotationVips = splitAnnotationIPs(svc.Annotations[util.RouterLBRuleVipsAnnotation])
		clusterIPs := util.ServiceClusterIPs(*svc)
		lbVips = slices.DeleteFunc(lbVips, func(ip string) bool {
			return !slices.Contains(annotationVips, ip) && !slices.Contains(clusterIPs, ip)
		})
	}
	if len(lbVips) == 0 {
		return nil
	}
	for _, ip := range annotationVips {
		if util.CheckProtocol(ip) == fabricv1.ProtocolIPv4 && !serviceHealthChecksDisabled(svc) {
			ignoreHealthCheck = false
		}
	}

	if c.config.EnableLb && c.config.EnableOVNLBPreferLocal {
		if svc.Spec.Type == v1.ServiceTypeLoadBalancer {
			if svc.Spec.ExternalTrafficPolicy == v1.ServiceExternalTrafficPolicyTypeLocal && (handoffIP == "" || len(withoutHandoffIP(svc, serviceIngressIPs(svc))) != 0) {
				isPreferLocalBackend = true
				externalVIPNode, serviceL2StatusReady, err = c.getServiceL2StatusNode(namespace, name)
				if err != nil {
					return err
				}
			}
		} else if svc.Spec.Type == v1.ServiceTypeClusterIP && svc.Spec.InternalTrafficPolicy != nil && *svc.Spec.InternalTrafficPolicy == v1.ServiceInternalTrafficPolicyLocal {
			isPreferLocalBackend = true
		}
	}

	if c.config.EnableNonPrimaryCNI && serviceHasSelector(svc) {
		var pods []*v1.Pod
		if pods, err = c.podsLister.Pods(namespace).List(labels.Set(svc.Spec.Selector).AsSelector()); err != nil {
			klog.Errorf("failed to get pods for service %s in namespace %s: %v", name, namespace, err)
			return err
		}
		err = c.replaceEndpointAddressesWithSecondaryIPs(endpointSlices, pods)
		if err != nil {
			klog.Errorf("failed to update endpointSlice: %v", err)
			return err
		}
	}

	if err = c.replaceEndpointAddressesWithVpcIPs(svc, endpointSlices); err != nil {
		klog.Errorf("failed to update endpointSlice for service %s: %v", key, err)
		return err
	}

	vpcName, subnetName, err = c.getVpcAndSubnetForEndpoints(endpointSlices, svc)
	if err != nil {
		return err
	}

	vpc, err := c.vpcsLister.Get(vpcName)
	if err != nil {
		klog.Errorf("failed to get vpc %s, %v", vpcName, err)
		return err
	}

	tcpLb, udpLb, sctpLb := vpc.Status.TCPLoadBalancer, vpc.Status.UDPLoadBalancer, vpc.Status.SctpLoadBalancer
	if svc.Spec.SessionAffinity == v1.ServiceAffinityClientIP {
		tcpLb, udpLb, sctpLb = vpc.Status.TCPSessionLoadBalancer, vpc.Status.UDPSessionLoadBalancer, vpc.Status.SctpSessionLoadBalancer
	}
	if c.config.EnableOVNLBPreferLocal {
		if err = c.clearLoadBalancerVIPExternalTrafficLocal(svc, tcpLb, udpLb, sctpLb); err != nil {
			return err
		}
	}

	if !ignoreHealthCheck {
		c.subnetKeyMutex.LockKey(subnetName)
		defer func() { _ = c.subnetKeyMutex.UnlockKey(subnetName) }()
		// Recheck after taking the lock: cleanup may have observed a newer opt-out.
		current, err := c.config.KubeClient.CoreV1().Services(namespace).Get(ctx, name, metav1.GetOptions{})
		if errors.IsNotFound(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if current.UID != svc.UID || current.ResourceVersion != svc.ResourceVersion {
			return fmt.Errorf("service %s changed before its health checks could be applied", key)
		}
	}

	// returned at the end, so that a probe VIP that is not ready does not hold back forwarding
	var probeVipErr error
	for _, lbVip := range lbVips {
		skipHealthCheck := ignoreHealthCheck || !slices.Contains(annotationVips, lbVip)
		for _, port := range svc.Spec.Ports {
			var lb string
			switch port.Protocol {
			case v1.ProtocolTCP:
				lb = tcpLb
			case v1.ProtocolUDP:
				lb = udpLb
			case v1.ProtocolSCTP:
				lb = sctpLb
			}
			if lb == "" {
				return fmt.Errorf("VPC %s has no load balancer for service %s on %s", vpcName, key, port.Protocol)
			}

			var (
				vip, checkIP             string
				backends                 []string
				ipPortMapping, externals map[string]string
			)

			backends = c.getEndpointBackend(endpointSlices, port, lbVip)
			if len(backends) != 0 {
				healthCheck := !skipHealthCheck
				var stopped map[string]string
				if healthCheck {
					// OVN forwards only to mapped backends once a frontend is checked.
					if healthCheck, stopped, err = c.allBackendsMapped(lb, endpointSlices, svc, backends); err != nil {
						return err
					}
				}
				if healthCheck {
					if checkIP, err = c.getHealthCheckVip(subnetName, lbVip, svc); err != nil {
						probeVipErr = err
						// Dropping a check would send traffic to dead backends: keep an existing one,
						// probing from the address it already uses.
						if healthCheck, checkIP, err = c.programmedHealthCheck(lb, util.JoinHostPort(lbVip, port.Port)); err != nil {
							return err
						}
					}
				}
				if healthCheck {
					externals = map[string]string{util.SwitchLBRuleSubnet: subnetName}
				}
				if isPreferLocalBackend {
					checkIP = util.MasqueradeCheckIP
				}
				if (healthCheck && checkIP != "") || isPreferLocalBackend {
					ipPortMapping, err = c.getIPPortMapping(endpointSlices, svc, checkIP)
					if err != nil {
						return fmt.Errorf("couldn't get ip port mapping for svc %s/%s: %w", svc.Namespace, svc.Name, err)
					}
				}
				if healthCheck && len(stopped) != 0 {
					// the claim removes the mappings that it does not name
					merged := maps.Clone(stopped)
					maps.Copy(merged, ipPortMapping)
					ipPortMapping = merged
				}
				vip = util.JoinHostPort(lbVip, port.Port)
				klog.Infof("claim vip endpoint %s with backends %v on LB %s for service %s", vip, backends, lb, key)
				// The claim records this Service as a user of the frontend on this
				// row. Other users keep their backends, and the check stays while
				// any of them wants it: an opt-out only withdraws this Service.
				if err = c.OVNNbClient.LoadBalancerClaimVip(lb, vip, ovs.LoadBalancerVipClaim{
					Owner:                  key,
					UID:                    string(svc.UID),
					Backends:               backends,
					HealthCheck:            healthCheck,
					IPPortMappings:         ipPortMapping,
					HealthCheckExternalIDs: externals,
				}); err != nil {
					klog.Errorf("failed to claim vip %s with backends %s on LB %s: %v", lbVip, backends, lb, err)
					return err
				}
				if isPreferLocalBackend &&
					svc.Spec.Type == v1.ServiceTypeLoadBalancer &&
					svc.Spec.ExternalTrafficPolicy == v1.ServiceExternalTrafficPolicyTypeLocal &&
					serviceL2StatusReady &&
					slices.ContainsFunc(svc.Status.LoadBalancer.Ingress, func(ingress v1.LoadBalancerIngress) bool {
						return ingress.IP == lbVip
					}) {
					vipNodeLSP := ""
					if externalVIPNode != "" {
						vipNodeLSP = util.NodeLspName(externalVIPNode)
					}
					if err = c.OVNNbClient.SetLoadBalancerVIPExternalTrafficLocal(lb, vip, vipNodeLSP); err != nil {
						return fmt.Errorf("couldn't mark external local vip %s on LB %s: %w", vip, lb, err)
					}
				}
			} else {
				vip = util.JoinHostPort(lbVip, port.Port)
				klog.V(3).Infof("release vip endpoint %s on LB %s for service %s", vip, lb, key)
				// Without backends this Service only withdraws its own record. A
				// frontend that other Services use, or that carries no record of
				// this Service, is not deleted.
				if _, err = c.OVNNbClient.LoadBalancerReleaseVip(lb, vip, key, string(svc.UID)); err != nil {
					klog.Errorf("failed to release vip endpoint %s on LB %s: %v", vip, lb, err)
					return err
				}
			}
		}
	}

	if svc.Annotations[util.VpcAnnotation] == vpcName {
		return probeVipErr
	}

	patch, err := json.Marshal(map[string]any{
		"metadata": map[string]any{
			"uid":             svc.UID,
			"resourceVersion": svc.ResourceVersion,
			"annotations":     map[string]string{util.VpcAnnotation: vpcName},
		},
	})
	if err != nil {
		return err
	}
	_, err = c.config.KubeClient.CoreV1().Services(namespace).Patch(ctx, name, types.MergePatchType, patch, metav1.PatchOptions{})
	if err != nil && !errors.IsNotFound(err) {
		return err
	}
	return probeVipErr
}

func (c *Controller) replaceEndpointAddressesWithSecondaryIPs(endpointSlices []*discoveryv1.EndpointSlice, pods []*v1.Pod) error {
	processedPods := make(map[string]bool)

	podMap := make(map[string]*v1.Pod, len(pods))
	for i := range pods {
		podMap[pods[i].Name] = pods[i]
	}

	secondaryIPs := make(map[string]string, len(pods))
	for _, pod := range pods {
		providers, err := c.getPodProviders(pod)
		if err != nil {
			return err
		}
		if len(providers) > 0 {
			ipAddress := pod.Annotations[fmt.Sprintf(util.IPAddressAnnotationTemplate, providers[0])]
			if ipAddress != "" {
				secondaryIPs[pod.Name] = ipAddress
			}
		}
	}

	for i, endpoint := range endpointSlices {
		var copiedSlice *discoveryv1.EndpointSlice
		needsUpdate := false

		for j, ep := range endpoint.Endpoints {
			if ep.TargetRef != nil && ep.TargetRef.Kind == util.KindPod {
				podName := ep.TargetRef.Name

				podKey := fmt.Sprintf("%s/%d", podName, i)
				if processedPods[podKey] {
					continue
				}
				if secondaryIP, hasSecondaryIP := secondaryIPs[podName]; hasSecondaryIP {
					if pod, ok := podMap[podName]; ok {
						for k, address := range ep.Addresses {
							if address == pod.Status.PodIP {
								if !needsUpdate {
									copiedSlice = endpoint.DeepCopy()
									needsUpdate = true
								}
								klog.Infof("updating pod %s/%s ip address %s to %s",
									pod.Namespace, pod.Name, pod.Status.PodIP, secondaryIP)
								copiedSlice.Endpoints[j].Addresses[k] = secondaryIP
								processedPods[podKey] = true

								break
							} else if address == secondaryIP {
								processedPods[podKey] = true
								break
							}
						}
					}
				}
			}
		}

		if needsUpdate {
			endpointSlices[i] = copiedSlice
		}
	}

	return nil
}

func podNetOnVpcSubnet(pod *v1.Pod, provider, vpcName, subnetName string) bool {
	if subnetName != "" && pod.Annotations[fmt.Sprintf(util.LogicalSwitchAnnotationTemplate, provider)] != subnetName {
		return false
	}
	if vpcName != "" && pod.Annotations[fmt.Sprintf(util.LogicalRouterAnnotationTemplate, provider)] != vpcName {
		return false
	}
	return true
}

func (c *Controller) getPodIPsOnVpcSubnet(pod *v1.Pod, vpcName, subnetName string) ([]string, error) {
	podNets, err := c.getPodFabricNets(pod)
	if err != nil {
		return nil, fmt.Errorf("failed to get pod networks: %w", err)
	}

	var ips []string
	for _, podNet := range podNets {
		if !podNetOnVpcSubnet(pod, podNet.ProviderName, vpcName, subnetName) {
			continue
		}
		if podNet.IsDefault {
			return nil, nil
		}
		if ips == nil {
			ips = splitAnnotationIPs(pod.Annotations[fmt.Sprintf(util.IPAddressAnnotationTemplate, podNet.ProviderName)])
		}
	}

	return ips, nil
}

func (c *Controller) replaceEndpointAddressesWithVpcIPs(svc *v1.Service, endpointSlices []*discoveryv1.EndpointSlice) error {
	vpcName, subnetName := getCustomServiceVpcAndSubnet(svc)
	if !serviceHasSelector(svc) || (vpcName == "" && subnetName == "") {
		return nil
	}

	podIPs := make(map[string][]string)
	for i, slice := range endpointSlices {
		var copiedSlice *discoveryv1.EndpointSlice
		for j, ep := range slice.Endpoints {
			if ep.TargetRef == nil || ep.TargetRef.Kind != util.KindPod {
				continue
			}

			namespace := ep.TargetRef.Namespace
			if namespace == "" {
				namespace = slice.Namespace
			}
			podKey := namespace + "/" + ep.TargetRef.Name

			ips, ok := podIPs[podKey]
			if !ok {
				pod, err := c.podsLister.Pods(namespace).Get(ep.TargetRef.Name)
				if err != nil {
					if errors.IsNotFound(err) {
						podIPs[podKey] = nil
						continue
					}
					return err
				}
				if ips, err = c.getPodIPsOnVpcSubnet(pod, vpcName, subnetName); err != nil {
					return err
				}
				podIPs[podKey] = ips
			}
			if len(ips) == 0 {
				continue
			}

			if copiedSlice == nil {
				copiedSlice = slice.DeepCopy()
			}
			addresses := make([]string, 0, len(ep.Addresses))
			for _, address := range ep.Addresses {
				for _, ip := range ips {
					if util.CheckProtocol(ip) == util.CheckProtocol(address) {
						klog.V(3).Infof("using %s instead of %s as backend of pod %s for service %s/%s", ip, address, podKey, svc.Namespace, svc.Name)
						addresses = append(addresses, ip)
						break
					}
				}
			}
			copiedSlice.Endpoints[j].Addresses = addresses
		}
		if copiedSlice != nil {
			endpointSlices[i] = copiedSlice // #nosec G602
		}
	}

	return nil
}

func (c *Controller) clearLoadBalancerVIPExternalTrafficLocal(svc *v1.Service, tcpLb, udpLb, sctpLb string) error {
	if svc.Spec.Type != v1.ServiceTypeLoadBalancer ||
		svc.Spec.ExternalTrafficPolicy == v1.ServiceExternalTrafficPolicyTypeLocal {
		return nil
	}

	handoffIP := handoffServiceIP(svc)
	for _, ingress := range svc.Status.LoadBalancer.Ingress {
		if ingress.IP == "" || (handoffIP != "" && canonicalIP(ingress.IP) == handoffIP) {
			continue
		}
		for _, port := range svc.Spec.Ports {
			var lb string
			switch port.Protocol {
			case v1.ProtocolTCP:
				lb = tcpLb
			case v1.ProtocolUDP:
				lb = udpLb
			case v1.ProtocolSCTP:
				lb = sctpLb
			}
			if lb == "" {
				continue
			}
			vip := util.JoinHostPort(ingress.IP, port.Port)
			if err := c.OVNNbClient.SetLoadBalancerVIPExternalTrafficLocal(lb, vip, ""); err != nil {
				return fmt.Errorf("couldn't clear external local vip marker %s on LB %s: %w", vip, lb, err)
			}
			if err := c.OVNNbClient.LoadBalancerDeleteIPPortMapping(lb, vip); err != nil {
				return fmt.Errorf("couldn't clear external local vip ip port mapping %s on LB %s: %w", vip, lb, err)
			}
		}
	}
	return nil
}

func (c *Controller) enqueueStaticEndpointUpdateInNamespace(namespace string) {
	endpointSlices, err := c.findStaticEndpointSlicesInNamespace(namespace)
	if err != nil {
		err := fmt.Errorf("couldn't find static endpointslices in namespace %s: %w", namespace, err)
		klog.Error(err)
	}

	for _, slice := range endpointSlices {
		c.enqueueAddEndpointSlice(slice)
	}
}

// allBackendsMapped reports whether OVN has a logical port to probe for every backend that stays.
// A backend of a pod being deleted does not count: it must not take the check from the others. A
// backend that only has a mapping from earlier, such as a stopped VM in a static list, does count:
// OVN sends it nothing until its port is back. Those mappings are returned.
func (c *Controller) allBackendsMapped(lbName string, endpointSlices []*discoveryv1.EndpointSlice, svc *v1.Service, backends []string) (bool, map[string]string, error) {
	mapping, err := c.getIPPortMapping(endpointSlices, svc, "")
	if err != nil {
		return false, nil, err
	}
	leaving := c.leavingPodAddresses(endpointSlices)
	mapped := false
	stopped := make(map[string]string)
	var lb *ovnnb.LoadBalancer
	for _, backend := range backends {
		ip, _, err := net.SplitHostPort(backend)
		if err != nil {
			return false, nil, err
		}
		key := ip
		if util.CheckProtocol(ip) == fabricv1.ProtocolIPv6 {
			key = fmt.Sprintf("[%s]", ip)
		}
		var lsp *ovnnb.LogicalSwitchPort
		if lspName, _, _ := strings.Cut(mapping[key], ":"); lspName != "" {
			if lsp, err = c.OVNNbClient.GetLogicalSwitchPort(lspName, true); err != nil {
				return false, nil, err
			}
		}
		switch {
		case lsp != nil:
			mapped = true
		case !leaving[ip]:
			if lb == nil {
				if lb, err = c.OVNNbClient.GetLoadBalancer(lbName, true); err != nil || lb == nil {
					return false, nil, err
				}
			}
			if lb.IPPortMappings[key] == "" {
				return false, nil, nil
			}
			mapped = true
			stopped[key] = lb.IPPortMappings[key]
		}
	}
	return mapped, stopped, nil
}

// leavingPodAddresses returns the endpoint addresses whose target pod is being deleted or gone.
func (c *Controller) leavingPodAddresses(endpointSlices []*discoveryv1.EndpointSlice) map[string]bool {
	leaving := make(map[string]bool)
	for _, slice := range endpointSlices {
		for _, endpoint := range slice.Endpoints {
			if endpoint.TargetRef == nil || endpoint.TargetRef.Kind != util.KindPod {
				continue
			}
			pod, err := c.podsLister.Pods(endpoint.TargetRef.Namespace).Get(endpoint.TargetRef.Name)
			if errors.IsNotFound(err) || (err == nil && !pod.DeletionTimestamp.IsZero()) {
				for _, address := range endpoint.Addresses {
					leaving[address] = true
				}
			}
		}
	}
	return leaving
}

// programmedHealthCheck reports whether the frontend has a health check on the load balancer, and
// the source address that its backends are probed from.
func (c *Controller) programmedHealthCheck(lbName, vip string) (bool, string, error) {
	lb, err := c.OVNNbClient.GetLoadBalancer(lbName, true)
	if err != nil || lb == nil {
		return false, "", err
	}
	checks, err := c.OVNNbClient.ListLoadBalancerHealthChecks(func(check *ovnnb.LoadBalancerHealthCheck) bool {
		return check.Vip == vip && slices.Contains(lb.HealthCheck, check.UUID)
	})
	if err != nil || len(checks) == 0 {
		return false, "", err
	}
	for backend := range strings.SplitSeq(lb.Vips[vip], ",") {
		ip, _, err := net.SplitHostPort(backend)
		if err != nil {
			continue
		}
		for key, value := range lb.IPPortMappings {
			if _, source, found := strings.Cut(value, ":"); found && strings.Trim(key, "[]") == ip {
				return true, source, nil
			}
		}
	}
	return true, "", nil
}

// serviceHealthChecksDisabled is the one place that defines Fabric's default:
// checks are off only for the literal "false". A missing, empty or any other
// value leaves them on, and they are then programmed for the IPv4 addresses of
// a SwitchLBRule or RouterLBRule frontend once the Service has backends. The
// LoadBalancer, SwitchLBRule and RouterLBRule handlers forward the annotation
// only when it is not empty, so an omitted setting stays omitted all the way.
// Do not change this default without recording the intent of every existing
// listener: see "Health-check default" in docs/release.md.
func serviceHealthChecksDisabled(service *v1.Service) bool {
	if service.Annotations != nil && service.Annotations[util.ServiceHealthCheck] == "false" {
		return true
	}

	return false
}

func (c *Controller) findStaticEndpointSlicesInNamespace(namespace string) ([]*discoveryv1.EndpointSlice, error) {
	services, err := c.servicesLister.Services(namespace).List(labels.Everything())
	if err != nil {
		err := fmt.Errorf("couldn't list services in namespace %s: %w", namespace, err)
		klog.Error(err)
		return nil, err
	}

	var filteredServices []*v1.Service
	for _, service := range services {
		if serviceHasSelector(service) {
			continue
		}

		filteredServices = append(filteredServices, service)
	}

	endpointSlices, err := c.findEndpointSlicesForServices(namespace, filteredServices)
	if err != nil {
		return nil, err
	}

	return endpointSlices, nil
}

func (c *Controller) findEndpointSlicesForServices(namespace string, services []*v1.Service) ([]*discoveryv1.EndpointSlice, error) {
	var endpointSlices []*discoveryv1.EndpointSlice

	for _, service := range services {
		objs, err := c.epsIndexer.ByIndex(IndexEPSByService, namespace+"/"+service.Name)
		if err != nil {
			err := fmt.Errorf("couldn't query endpointslices for service %s/%s: %w", namespace, service.Name, err)
			klog.Error(err)
			return nil, err
		}
		for _, obj := range objs {
			endpointSlices = append(endpointSlices, obj.(*discoveryv1.EndpointSlice))
		}
	}

	return endpointSlices, nil
}

func serviceHasSelector(service *v1.Service) bool {
	return len(service.Spec.Selector) > 0
}

func getCustomServiceVpcAndSubnet(service *v1.Service) (vpcName, subnetName string) {
	if service.Annotations != nil {
		vpcName = service.Annotations[util.LogicalRouterAnnotation]
		subnetName = service.Annotations[util.LogicalSwitchAnnotation]
	}

	return vpcName, subnetName
}

func (c *Controller) getDefaultVpcAndSubnet(service *v1.Service, vpcName, subnetName string) (string, string) {
	if vpcName == "" {
		if vpcName = service.Annotations[util.VpcAnnotation]; vpcName == "" {
			vpcName = c.config.ClusterRouter
		}
	}

	if subnetName == "" {
		subnetName = util.DefaultSubnet
	}

	return vpcName, subnetName
}

func (c *Controller) getVpcAndSubnetForEndpoints(endpointSlices []*discoveryv1.EndpointSlice, service *v1.Service) (vpcName, subnetName string, err error) {
	declaredVPC, declaredSubnet := getCustomServiceVpcAndSubnet(service)
	if declaredVPC != "" && declaredSubnet != "" {
		return declaredVPC, declaredSubnet, nil
	}

	if serviceHasSelector(service) {
		vpcName, subnetName = c.findVpcAndSubnetWithTargets(endpointSlices)
	} else {
		pods, err := c.podsLister.Pods(service.Namespace).List(labels.Everything())
		if err != nil {
			err := fmt.Errorf("failed to get pods for service %s in namespace %s: %w", service.Name, service.Namespace, err)
			klog.Error(err)
			return "", "", err
		}

		vpcName, subnetName = c.findVpcAndSubnetWithNoTargets(endpointSlices, pods)
	}

	if declaredVPC != "" && service.Annotations[util.SwitchLBRuleVipsAnnotation] != "" {
		if vpcName != "" && vpcName != declaredVPC {
			return "", "", stderrors.New("the Service backend VPC differs from its declared VPC")
		}
		vpcName = declaredVPC
	}
	if declaredSubnet != "" {
		subnetName = declaredSubnet
	}
	vpcName, subnetName = c.getDefaultVpcAndSubnet(service, vpcName, subnetName)
	return vpcName, subnetName, nil
}

func (c *Controller) findVpcAndSubnetWithTargets(endpointSlices []*discoveryv1.EndpointSlice) (vpcName, subnetName string) {
	for _, slice := range endpointSlices {
		for _, endpoint := range slice.Endpoints {
			if endpoint.TargetRef == nil {
				continue
			}

			namespace, name := endpoint.TargetRef.Namespace, endpoint.TargetRef.Name
			if name == "" || namespace == "" {
				continue
			}

			pod, err := c.podsLister.Pods(namespace).Get(name)
			if err != nil {
				err := fmt.Errorf("couldn't retrieve pod %s/%s: %w", namespace, name, err)
				klog.Error(err)
				continue
			}

			vpc, subnet, err := c.getEndpointVpcAndSubnet(pod, endpoint.Addresses)
			if err != nil {
				err := fmt.Errorf("couldn't retrieve subnet/vpc for pod %s/%s: %w", namespace, name, err)
				klog.Error(err)
				continue
			}

			if vpcName == "" {
				vpcName = vpc
			}

			if subnetName == "" {
				subnetName = subnet
			}

			if vpcName != "" && subnetName != "" {
				return vpcName, subnetName
			}
		}
	}

	return vpcName, subnetName
}

func (c *Controller) findVpcAndSubnetWithNoTargets(endpointSlices []*discoveryv1.EndpointSlice, pods []*v1.Pod) (vpcName, subnetName string) {
	for _, slice := range endpointSlices {
		for _, endpoint := range slice.Endpoints {
			for _, pod := range pods {
				vpc, subnet, err := c.getEndpointVpcAndSubnet(pod, endpoint.Addresses)
				if err != nil {
					err := fmt.Errorf("couldn't retrieve subnet/vpc for pod %s/%s: %w", pod.Namespace, pod.Name, err)
					klog.Error(err)
					continue
				}

				if vpcName == "" {
					vpcName = vpc
				}

				if subnetName == "" {
					subnetName = subnet
				}

				if vpcName != "" && subnetName != "" {
					return vpcName, subnetName
				}
			}
		}
	}

	return vpcName, subnetName
}

func (c *Controller) getEndpointBackend(endpointSlices []*discoveryv1.EndpointSlice, servicePort v1.ServicePort, serviceIP string) (backends []string) {
	protocol := util.CheckProtocol(serviceIP)
	var terminating []string

	for _, endpointSlice := range endpointSlices {
		var targetPort int32
		for _, port := range endpointSlice.Ports {
			if port.Name != nil && *port.Name == servicePort.Name {
				targetPort = *port.Port
				break
			}
		}
		if targetPort == 0 {
			continue
		}

		for _, endpoint := range endpointSlice.Endpoints {
			ready := endpointReady(endpoint)
			if !ready && !endpointServingAndTerminating(endpoint) {
				continue
			}

			for _, address := range endpoint.Addresses {
				if util.CheckProtocol(address) != protocol {
					continue
				}
				if ready {
					backends = append(backends, util.JoinHostPort(address, targetPort))
				} else {
					terminating = append(terminating, util.JoinHostPort(address, targetPort))
				}
			}
		}
	}

	// As kube-proxy does: with no ready endpoint left, terminating ones that still serve keep the traffic.
	if len(backends) == 0 {
		return terminating
	}
	return backends
}

func endpointServingAndTerminating(endpoint discoveryv1.Endpoint) bool {
	return endpoint.Conditions.Serving != nil && *endpoint.Conditions.Serving &&
		endpoint.Conditions.Terminating != nil && *endpoint.Conditions.Terminating
}

func endpointReady(endpoint discoveryv1.Endpoint) bool {
	return endpoint.Conditions.Ready == nil || *endpoint.Conditions.Ready
}

func (c *Controller) addIPPortMappingEntry(pod *v1.Pod, addresses []string, checkVip string, mapping IPPortMapping) error {
	if !pod.DeletionTimestamp.IsZero() {
		return nil
	}

	lspName, err := c.getEndpointTargetLSPName(pod, addresses)
	if err != nil {
		return fmt.Errorf("couldn't get LSP for the endpoint's target: %w", err)
	}

	for _, address := range addresses {
		key := address
		if util.CheckProtocol(address) == fabricv1.ProtocolIPv6 {
			key = fmt.Sprintf("[%s]", address)
		}
		mapping[key] = fmt.Sprintf(util.HealthCheckNamedVipTemplate, lspName, checkVip)
	}

	return nil
}

func (c *Controller) getIPPortMapping(endpointSlices []*discoveryv1.EndpointSlice, service *v1.Service, checkVip string) (IPPortMapping, error) {
	if serviceHasSelector(service) {
		return c.getIPPortMappingWithTargets(endpointSlices, checkVip), nil
	}

	pods, err := c.podsLister.Pods(service.Namespace).List(labels.Everything())
	if err != nil {
		err := fmt.Errorf("failed to get pods for service %s in namespace %s: %w", service.Name, service.Namespace, err)
		klog.Error(err)
		return nil, err
	}

	return c.getIPPortMappingWithNoTargets(endpointSlices, pods, checkVip), nil
}

func (c *Controller) getIPPortMappingWithTargets(endpointSlices []*discoveryv1.EndpointSlice, checkVip string) IPPortMapping {
	mapping := make(IPPortMapping)

	for _, slice := range endpointSlices {
		for _, endpoint := range slice.Endpoints {
			if endpoint.TargetRef == nil {
				continue
			}

			namespace, name := endpoint.TargetRef.Namespace, endpoint.TargetRef.Name
			if name == "" || namespace == "" {
				continue
			}

			pod, err := c.podsLister.Pods(namespace).Get(name)
			if err != nil {
				err := fmt.Errorf("couldn't retrieve pod %s/%s: %w", namespace, name, err)
				klog.Error(err)
				continue
			}

			if err := c.addIPPortMappingEntry(pod, endpoint.Addresses, checkVip, mapping); err != nil {
				err := fmt.Errorf("couldn't compute ip port mapping for pod %s/%s: %w", namespace, name, err)
				klog.Error(err)
				continue
			}
		}
	}

	return mapping
}

func (c *Controller) getIPPortMappingWithNoTargets(endpointSlices []*discoveryv1.EndpointSlice, pods []*v1.Pod, checkVip string) IPPortMapping {
	mapping := make(IPPortMapping)

	for _, slice := range endpointSlices {
		for _, endpoint := range slice.Endpoints {
			for _, pod := range pods {
				provider, err := c.getEndpointProvider(pod, endpoint.Addresses)
				if err != nil {
					err := fmt.Errorf("couldn't get provider for pod %s/%s: %w", pod.Namespace, pod.Name, err)
					klog.Error(err)
					continue
				}

				if provider == "" {
					continue
				}

				if err := c.addIPPortMappingEntry(pod, endpoint.Addresses, checkVip, mapping); err != nil {
					err := fmt.Errorf("couldn't compute ip port mapping for pod %s/%s: %w", pod.Namespace, pod.Name, err)
					klog.Error(err)
					continue
				}
			}
		}
	}

	return mapping
}

func (c *Controller) getPodProviders(pod *v1.Pod) ([]string, error) {
	podNetworks, err := c.getPodFabricNets(pod)
	if err != nil {
		return nil, fmt.Errorf("failed to get pod networks: %w", err)
	}

	var providers []string
	for _, podNetwork := range podNetworks {
		providers = append(providers, podNetwork.ProviderName)
	}

	return providers, nil
}

func getMatchingProviderForAddress(pod *v1.Pod, providers []string, address string) string {
	if pod.Annotations == nil {
		return ""
	}

	for _, provider := range providers {
		ipsForProvider, exists := pod.Annotations[fmt.Sprintf(util.IPAddressAnnotationTemplate, provider)]
		if !exists {
			continue
		}

		ips := strings.Split(ipsForProvider, ",")
		if slices.Contains(ips, address) {
			return provider
		}
	}

	return ""
}

func (c *Controller) getEndpointProvider(pod *v1.Pod, addresses []string) (string, error) {
	providers, err := c.getPodProviders(pod)
	if err != nil {
		return "", err
	}

	var provider string
	for _, address := range addresses {
		if provider = getMatchingProviderForAddress(pod, providers, address); provider != "" {
			return provider, nil
		}
	}

	return "", nil
}

func getEndpointTargetLSPNameFromProvider(pod *v1.Pod, provider string) string {
	if provider == "" {
		provider = util.OvnProvider
	}

	target := pod.Name

	if vmName, exists := pod.Annotations[fmt.Sprintf(util.VMAnnotationTemplate, provider)]; exists {
		target = vmName
	}

	return ovs.PodNameToPortName(target, pod.Namespace, provider)
}

func (c *Controller) getEndpointTargetLSPName(pod *v1.Pod, addresses []string) (string, error) {
	provider, err := c.getEndpointProvider(pod, addresses)
	if err != nil {
		return "", err
	}

	return getEndpointTargetLSPNameFromProvider(pod, provider), nil
}

func getSubnetByProvider(pod *v1.Pod, provider string) (string, error) {
	subnetName, exists := pod.Annotations[fmt.Sprintf(util.LogicalSwitchAnnotationTemplate, provider)]
	if !exists {
		return "", fmt.Errorf("couldn't find subnet linked to provider %s", provider)
	}

	return subnetName, nil
}

func getVpcByProvider(pod *v1.Pod, provider string) string {
	return pod.Annotations[fmt.Sprintf(util.LogicalRouterAnnotationTemplate, provider)]
}

func (c *Controller) getEndpointVpcAndSubnet(pod *v1.Pod, addresses []string) (string, string, error) {
	provider, err := c.getEndpointProvider(pod, addresses)
	if err != nil {
		return "", "", err
	}

	if provider == "" {
		return "", "", nil
	}

	subnet, err := getSubnetByProvider(pod, provider)
	if err != nil {
		return "", "", err
	}

	vpc := getVpcByProvider(pod, provider)

	return vpc, subnet, nil
}
