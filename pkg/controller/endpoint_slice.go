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

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/ovs"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

// IPPortMapping maps each backend address to its logical switch port.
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
	// A different Service's deletion can retire this UID's last listener
	// and free the shared address. Keep the live read and all external OVN
	// writes on the same side of that withdrawal. Take the Service key
	// first, as the allocator does, and the health-check subnet lock last.
	if c.ovnLbSvcEnabled() && (cachedService.Spec.Type == v1.ServiceTypeLoadBalancer ||
		cachedService.Spec.ClusterIP == v1.ClusterIPNone || len(cachedService.Status.LoadBalancer.Ingress) != 0) {
		c.serviceClaimMutex.RLock()
		defer c.serviceClaimMutex.RUnlock()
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
	// A controller upgrade does not change the Service. Retire claims
	// left by the old writer on the initial sync, including removed ports.
	handoffIP := handoffServiceIP(svc)
	if handoffIP != "" {
		if err := c.releaseRecordedServiceAddresses(svc, []string{handoffIP}); err != nil {
			return err
		}
	}
	if err := c.retireRemovedServiceListeners(svc); err != nil {
		return err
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

	lbVips, checkedVips, legacyVips := c.serviceFrontendIPs(svc)
	if len(lbVips) == 0 {
		return nil
	}
	externalIPs := c.serviceExternalTrafficIPs(svc)
	externalPorts, err := c.serviceExternalPorts(svc)
	if err != nil {
		return err
	}
	for _, ip := range checkedVips {
		if util.CheckProtocol(ip) == fabricv1.ProtocolIPv4 && !serviceHealthChecksDisabled(svc) {
			ignoreHealthCheck = false
		}
	}

	if c.config.EnableLb && c.config.EnableOVNLBPreferLocal {
		if svc.Spec.Type == v1.ServiceTypeLoadBalancer {
			if svc.Spec.ExternalTrafficPolicy == v1.ServiceExternalTrafficPolicyTypeLocal && (handoffIP == "" || len(externalIPs) != 0) {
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

	if err = c.replaceEndpointAddressesWithVpcIPs(svc, endpointSlices); err != nil {
		klog.Errorf("failed to update endpointSlice for service %s: %v", key, err)
		return err
	}

	vpcName, subnetName, err = c.getVpcAndSubnetForEndpoints(endpointSlices, svc)
	if err != nil {
		return err
	}
	if c.ovnLbSvcEnabled() && isOvnLbSvc(svc, c.config.DefaultLoadBalancerClass) {
		if previous := acceptedServiceListeners(svc).vpc; previous != "" && previous != vpcName {
			// A move needs the allocator to check the new router first.
			if err := c.releaseRecordedServiceAddresses(svc, externalIPs); err != nil {
				return err
			}
			externalPorts = nil
			ignoreHealthCheck = true
		}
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
	if c.config.EnableOVNLBPreferLocal && len(externalPorts) != 0 {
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
	var backendPorts IPPortMapping
	for _, lbVip := range lbVips {
		skipHealthCheck := ignoreHealthCheck || !slices.Contains(checkedVips, lbVip)
		ports := svc.Spec.Ports
		external := slices.Contains(externalIPs, lbVip)
		if external {
			ports = externalPorts
		}
		for _, port := range ports {
			var lb string
			switch protocolOrDefault(port.Protocol) {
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
				checkIP                  string
				backends                 []string
				ipPortMapping, externals map[string]string
			)

			vip := util.JoinHostPort(lbVip, port.Port)
			backends = c.getEndpointBackend(endpointSlices, port, lbVip)
			if len(backends) != 0 {
				if slices.Contains(legacyVips, lbVip) {
					row, err := c.OVNNbClient.GetLoadBalancer(lb, true)
					if err != nil {
						return err
					}
					if !slices.ContainsFunc(ovs.LoadBalancerVipOwners(row)[vip], func(owner ovs.LoadBalancerVipOwner) bool {
						return owner.Owner == key && owner.UID == string(svc.UID)
					}) {
						continue
					}
				}
				healthCheck := !skipHealthCheck
				// Check and program the same ports, even if the informer changes in between.
				if (healthCheck || isPreferLocalBackend) && backendPorts == nil {
					backendPorts, err = c.getIPPortMapping(endpointSlices, svc, vpcName)
					if err != nil {
						return fmt.Errorf("couldn't get ip port mapping for svc %s/%s: %w", svc.Namespace, svc.Name, err)
					}
				}
				var stopped map[string]string
				if healthCheck {
					// OVN forwards only to mapped backends once a frontend is checked.
					if healthCheck, stopped, err = c.allBackendsMapped(lb, endpointSlices, backendPorts, backends); err != nil {
						return err
					}
				}
				if healthCheck {
					if checkIP, err = c.getHealthCheckVip(subnetName, lbVip); err != nil {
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
					ipPortMapping = backendPorts.withSource(checkIP)
				}
				if healthCheck && len(stopped) != 0 {
					// the claim removes the mappings that it does not name
					merged := maps.Clone(stopped)
					maps.Copy(merged, ipPortMapping)
					ipPortMapping = merged
				}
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
					serviceL2StatusReady && external {
					vipNodeLSP := ""
					if externalVIPNode != "" {
						vipNodeLSP = util.NodeLspName(externalVIPNode)
					}
					if err = c.OVNNbClient.SetLoadBalancerVIPExternalTrafficLocal(lb, vip, vipNodeLSP); err != nil {
						return fmt.Errorf("couldn't mark external local vip %s on LB %s: %w", vip, lb, err)
					}
				}
			} else {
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
	// Each EndpointSlice carries a single family, while an allocation can carry both.
	secondaryIPs := make(map[string]map[string]string, len(pods))
	for _, pod := range pods {
		networks, err := c.servicePodNetworks(pod)
		if err != nil {
			return err
		}
		if len(networks) == 0 {
			continue
		}
		secondaryIPs[pod.Name] = make(map[string]string)
		for _, primary := range util.PodIPs(*pod) {
			for _, ip := range networks[0].addresses {
				if util.CheckProtocol(ip) == util.CheckProtocol(primary) {
					secondaryIPs[pod.Name][primary] = ip
					break
				}
			}
		}
	}

	for i, slice := range endpointSlices {
		var copiedSlice *discoveryv1.EndpointSlice
		for j, ep := range slice.Endpoints {
			if ep.TargetRef == nil || ep.TargetRef.Kind != util.KindPod {
				continue
			}
			for k, address := range ep.Addresses {
				if ip := secondaryIPs[ep.TargetRef.Name][address]; ip != "" && ip != address {
					if copiedSlice == nil {
						copiedSlice = slice.DeepCopy()
					}
					copiedSlice.Endpoints[j].Addresses[k] = ip
				}
			}
		}
		if copiedSlice != nil {
			endpointSlices[i] = copiedSlice
		}
	}

	return nil
}

type servicePodNetwork struct {
	vpc, subnet string
	portName    string
	addresses   []string
	isDefault   bool
}

func (n servicePodNetwork) matches(vpc, subnet string) bool {
	return (vpc == "" || n.vpc == vpc) && (subnet == "" || n.subnet == subnet)
}

func (c *Controller) serviceUsesIPRecords(namespace string) bool {
	return c.publicAPI.reader != nil && !c.isPlatformNamespace(namespace)
}

// The backend address, router and logical port must come from the same allocation.
func (c *Controller) servicePodNetworks(pod *v1.Pod) ([]servicePodNetwork, error) {
	recorded := c.serviceUsesIPRecords(pod.Namespace)
	var err error
	if recorded {
		// A patched switch can otherwise hide the interface from getPodFabricNets.
		if pod, err = c.recordedAttachments(pod); err != nil {
			return nil, err
		}
	}
	nets, err := c.getPodFabricNets(pod)
	if err != nil {
		return nil, fmt.Errorf("failed to get pod networks: %w", err)
	}
	networks := make([]servicePodNetwork, 0, len(nets))
	for _, n := range nets {
		network := servicePodNetwork{isDefault: n.IsDefault}
		var addresses string
		if recorded {
			ip, subnet, err := c.ipRecord(pod, n.ProviderName)
			if err != nil {
				return nil, err
			}
			if ip == nil || !ip.DeletionTimestamp.IsZero() {
				continue
			}
			// ipRecord checked the port owner, including a VM retaining its IP.
			network.portName = ip.Name
			network.vpc, network.subnet = subnet.Spec.Vpc, subnet.Name
			if network.vpc == "" {
				network.vpc = c.config.ClusterRouter
			}
			addresses = ip.Spec.IPAddress
			if addresses == "" {
				addresses = util.GetStringIP(ip.Spec.V4IPAddress, ip.Spec.V6IPAddress)
			}
		} else {
			network.portName = getEndpointTargetLSPNameFromProvider(pod, n.ProviderName)
			network.vpc = pod.Annotations[fmt.Sprintf(util.LogicalRouterAnnotationTemplate, n.ProviderName)]
			network.subnet = pod.Annotations[fmt.Sprintf(util.LogicalSwitchAnnotationTemplate, n.ProviderName)]
			addresses = pod.Annotations[fmt.Sprintf(util.IPAddressAnnotationTemplate, n.ProviderName)]
		}
		network.addresses = splitAnnotationIPs(addresses)
		networks = append(networks, network)
	}
	return networks, nil
}

func (c *Controller) getPodIPsOnVpcSubnet(pod *v1.Pod, vpcName, subnetName string) ([]string, error) {
	podNets, err := c.servicePodNetworks(pod)
	if err != nil {
		return nil, err
	}

	var ips []string
	for _, podNet := range podNets {
		if !podNet.matches(vpcName, subnetName) {
			continue
		}
		if podNet.isDefault {
			return nil, nil
		}
		if ips == nil {
			ips = podNet.addresses
		}
	}

	return ips, nil
}

func (c *Controller) replaceEndpointAddressesWithVpcIPs(svc *v1.Service, endpointSlices []*discoveryv1.EndpointSlice) error {
	if !serviceHasSelector(svc) {
		return nil
	}
	// Both the external address allocator and the VIP writer must resolve the
	// same endpoint addresses before checking the router.
	if c.config.EnableNonPrimaryCNI {
		pods, err := c.podsLister.Pods(svc.Namespace).List(labels.Set(svc.Spec.Selector).AsSelector())
		if err != nil {
			return fmt.Errorf("list pods for Service %s/%s: %w", svc.Namespace, svc.Name, err)
		}
		if err := c.replaceEndpointAddressesWithSecondaryIPs(endpointSlices, pods); err != nil {
			return err
		}
	}
	vpcName, subnetName := getCustomServiceVpcAndSubnet(svc)
	if vpcName == "" && subnetName == "" {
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

	ports, err := c.serviceExternalPorts(svc)
	if err != nil {
		return err
	}
	for _, ip := range c.serviceExternalTrafficIPs(svc) {
		for _, port := range ports {
			var lb string
			switch protocolOrDefault(port.Protocol) {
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
			vip := util.JoinHostPort(ip, port.Port)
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
func (c *Controller) allBackendsMapped(lbName string, endpointSlices []*discoveryv1.EndpointSlice, ports IPPortMapping, backends []string) (bool, map[string]string, error) {
	leaving := c.leavingPodAddresses(endpointSlices)
	mapped := false
	stopped := make(map[string]string)
	var lb *ovnnb.LoadBalancer
	for _, backend := range backends {
		ip, _, err := net.SplitHostPort(backend)
		if err != nil {
			return false, nil, err
		}
		var lsp *ovnnb.LogicalSwitchPort
		if lspName := ports[ip]; lspName != "" {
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
			key := ipPortMappingKey(ip)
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
			namespace := endpoint.TargetRef.Namespace
			if namespace == "" {
				namespace = slice.Namespace
			}
			pod, err := c.podsLister.Pods(namespace).Get(endpoint.TargetRef.Name)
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
// value leaves them on for allocated frontends and verified legacy VIPs once
// the Service has backends and at least one of its checked addresses is IPv4.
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
	defer func() {
		if refusal, ok := stderrors.AsType[*netapi.Refusal](err); ok {
			c.recorder.Event(service, v1.EventTypeWarning, "ServiceNotPermitted", refusal.Message)
		}
	}()
	if err := c.checkServiceScope(service); err != nil {
		return "", "", err
	}
	declaredVPC, declaredSubnet := getCustomServiceVpcAndSubnet(service)
	scoped := c.serviceUsesIPRecords(service.Namespace)
	if declaredVPC != "" && declaredSubnet != "" && (!scoped || !serviceHasSelector(service)) {
		return declaredVPC, declaredSubnet, nil
	}

	if serviceHasSelector(service) {
		vpcName, subnetName, err = c.findVpcAndSubnetWithTargets(endpointSlices, service, scoped)
		if err != nil {
			return "", "", err
		}
	} else {
		pods, err := c.podsLister.Pods(service.Namespace).List(labels.Everything())
		if err != nil {
			err := fmt.Errorf("failed to get pods for service %s in namespace %s: %w", service.Name, service.Namespace, err)
			klog.Error(err)
			return "", "", err
		}

		vpcName, subnetName = c.findVpcAndSubnetWithNoTargets(endpointSlices, pods)
	}

	if declaredVPC != "" && (declaredSubnet != "" || service.Annotations[util.SwitchLBRuleVipsAnnotation] != "") {
		if vpcName != "" && vpcName != declaredVPC {
			return "", "", stderrors.New("the Service backend VPC differs from its declared VPC")
		}
		vpcName = declaredVPC
	}
	if declaredSubnet != "" {
		subnetName = declaredSubnet
	}
	vpcName, subnetName = c.getDefaultVpcAndSubnet(service, vpcName, subnetName)
	// Inferred names are just as privileged as the ones declared on the Service.
	// In particular, a retained allocation can outlive permission to use its switch.
	if scoped {
		if err := c.checkEndpointScope(service, vpcName, subnetName); err != nil {
			return "", "", err
		}
	}
	return vpcName, subnetName, nil
}

func (c *Controller) checkEndpointScope(service *v1.Service, vpc, subnet string) error {
	// checkServiceScope has already checked the names on the Service itself.
	if vpc == service.Annotations[util.LogicalRouterAnnotation] || vpc == service.Annotations[util.VpcAnnotation] {
		vpc = ""
	}
	if subnet == service.Annotations[util.LogicalSwitchAnnotation] {
		subnet = ""
	}
	if vpc == "" && subnet == "" {
		return nil
	}
	return c.checkServiceScope(&v1.Service{ObjectMeta: metav1.ObjectMeta{
		Namespace: service.Namespace,
		Annotations: map[string]string{
			util.LogicalRouterAnnotation: vpc,
			util.LogicalSwitchAnnotation: subnet,
		},
	}})
}

func (c *Controller) findVpcAndSubnetWithTargets(endpointSlices []*discoveryv1.EndpointSlice, service *v1.Service, scoped bool) (vpcName, subnetName string, err error) {
	var selector *v1.Service
	if scoped {
		selector = service
		subnetName = service.Annotations[util.LogicalSwitchAnnotation]
	}
	checked := make(map[string]bool)
	for _, slice := range endpointSlices {
		for _, endpoint := range slice.Endpoints {
			if len(endpoint.Addresses) == 0 {
				continue
			}
			ref := endpoint.TargetRef
			if scoped && (ref == nil || ref.Kind != util.KindPod || ref.Name == "" || (ref.Namespace != "" && ref.Namespace != service.Namespace)) {
				return "", "", refuse(netv1.ReasonNotPermitted, "a selector Service must target a Pod in namespace %s", service.Namespace)
			}
			if ref == nil || ref.Name == "" {
				continue
			}

			namespace, name := ref.Namespace, ref.Name
			if namespace == "" {
				namespace = service.Namespace
			}

			// A pending Pod can establish the router before it is ready. Missing
			// evidence must block every endpoint that can actually serve traffic.
			serving := scoped && (endpointReady(endpoint) || endpointServingAndTerminating(endpoint))
			pod, err := c.podsLister.Pods(namespace).Get(name)
			if err != nil {
				err := fmt.Errorf("couldn't retrieve pod %s/%s: %w", namespace, name, err)
				if serving {
					return "", "", err
				}
				klog.Error(err)
				continue
			}
			if scoped && ref.UID != "" && ref.UID != pod.UID {
				return "", "", refuse(netv1.ReasonNotPermitted, "endpoint no longer targets the current Pod %s/%s", namespace, name)
			}
			if scoped && pod.Spec.HostNetwork {
				continue
			}

			vpc, subnet, err := c.getEndpointVpcAndSubnet(pod, endpoint.Addresses, selector)
			if err != nil {
				err := fmt.Errorf("couldn't retrieve subnet/vpc for pod %s/%s: %w", namespace, name, err)
				if serving {
					return "", "", err
				}
				klog.Error(err)
				continue
			}
			if vpcName == "" {
				vpcName = vpc
			} else if scoped && vpcName != vpc {
				return "", "", refuse(netv1.ReasonNotPermitted, "Service endpoints belong to different routers")
			}

			if subnetName == "" {
				subnetName = subnet
			} else if scoped && subnet != subnetName && !checked[subnet] {
				// The frontend's own switch is checked with the final router.
				if err := c.checkEndpointScope(service, "", subnet); err != nil {
					return "", "", err
				}
				checked[subnet] = true
			}

			if !scoped && vpcName != "" && subnetName != "" {
				return vpcName, subnetName, nil
			}
		}
	}

	return vpcName, subnetName, nil
}

func (c *Controller) findVpcAndSubnetWithNoTargets(endpointSlices []*discoveryv1.EndpointSlice, pods []*v1.Pod) (vpcName, subnetName string) {
	for _, slice := range endpointSlices {
		for _, endpoint := range slice.Endpoints {
			for _, pod := range pods {
				vpc, subnet, err := c.getEndpointVpcAndSubnet(pod, endpoint.Addresses, nil)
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

func ipPortMappingKey(address string) string {
	if util.CheckProtocol(address) == fabricv1.ProtocolIPv6 {
		return fmt.Sprintf("[%s]", address)
	}
	return address
}

func (ports IPPortMapping) withSource(checkVip string) map[string]string {
	mapping := make(map[string]string, len(ports))
	for address, portName := range ports {
		mapping[ipPortMappingKey(address)] = fmt.Sprintf(util.HealthCheckNamedVipTemplate, portName, checkVip)
	}
	return mapping
}

func (c *Controller) getIPPortMapping(endpointSlices []*discoveryv1.EndpointSlice, service *v1.Service, vpcName string) (IPPortMapping, error) {
	if serviceHasSelector(service) {
		return c.getIPPortMappingWithTargets(endpointSlices, service, vpcName), nil
	}

	pods, err := c.podsLister.Pods(service.Namespace).List(labels.Everything())
	if err != nil {
		err := fmt.Errorf("failed to get pods for service %s in namespace %s: %w", service.Name, service.Namespace, err)
		klog.Error(err)
		return nil, err
	}

	return c.getIPPortMappingWithNoTargets(endpointSlices, pods, vpcName), nil
}

func (c *Controller) getIPPortMappingWithTargets(endpointSlices []*discoveryv1.EndpointSlice, service *v1.Service, vpcName string) IPPortMapping {
	mapping := make(IPPortMapping)

	for _, slice := range endpointSlices {
		for _, endpoint := range slice.Endpoints {
			if endpoint.TargetRef == nil || endpoint.TargetRef.Name == "" || len(endpoint.Addresses) == 0 {
				continue
			}

			namespace, name := endpoint.TargetRef.Namespace, endpoint.TargetRef.Name
			if namespace == "" {
				namespace = service.Namespace
			}

			pod, err := c.podsLister.Pods(namespace).Get(name)
			if err != nil {
				err := fmt.Errorf("couldn't retrieve pod %s/%s: %w", namespace, name, err)
				klog.Error(err)
				continue
			}

			if !pod.DeletionTimestamp.IsZero() {
				continue
			}
			portName, err := c.getEndpointTargetLSPName(pod, endpoint.Addresses, service, vpcName)
			if err != nil {
				err := fmt.Errorf("couldn't compute ip port mapping for pod %s/%s: %w", namespace, name, err)
				klog.Error(err)
				continue
			}
			for _, address := range endpoint.Addresses {
				mapping[address] = portName
			}
		}
	}

	return mapping
}

func (c *Controller) getIPPortMappingWithNoTargets(endpointSlices []*discoveryv1.EndpointSlice, pods []*v1.Pod, vpcName string) IPPortMapping {
	// A static endpoint can list addresses of several Pods or no Pod at all.
	ports := make(IPPortMapping)
	for _, slice := range endpointSlices {
		for _, endpoint := range slice.Endpoints {
			for _, address := range endpoint.Addresses {
				ports[address] = ""
			}
		}
	}
	for _, pod := range pods {
		if !pod.DeletionTimestamp.IsZero() {
			continue
		}
		networks, err := c.servicePodNetworks(pod)
		if err != nil {
			klog.Errorf("couldn't compute ip port mapping for pod %s/%s: %v", pod.Namespace, pod.Name, err)
			continue
		}
		for _, network := range networks {
			if c.serviceUsesIPRecords(pod.Namespace) && network.vpc != vpcName {
				continue
			}
			for _, address := range network.addresses {
				port, ok := ports[address]
				if !ok {
					continue
				}
				if port != "" && port != network.portName {
					// No target identifies which of these ports to probe.
					delete(ports, address)
					continue
				}
				ports[address] = network.portName
			}
		}
	}

	maps.DeleteFunc(ports, func(_, port string) bool { return port == "" })
	return ports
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

func (c *Controller) getEndpointTargetLSPName(pod *v1.Pod, addresses []string, service *v1.Service, vpcName string) (string, error) {
	if c.serviceUsesIPRecords(pod.Namespace) {
		network, err := c.getEndpointNetwork(pod, addresses, service)
		if err != nil {
			return "", err
		}
		if network.vpc != vpcName {
			return "", fmt.Errorf("endpoint moved from router %s to %s", vpcName, network.vpc)
		}
		return network.portName, nil
	}

	// Platform Pods can have annotations without an IP record.
	nets, err := c.getPodFabricNets(pod)
	if err != nil {
		return "", fmt.Errorf("failed to get pod networks: %w", err)
	}
	providers := make([]string, 0, len(nets))
	for _, n := range nets {
		providers = append(providers, n.ProviderName)
	}
	for _, address := range addresses {
		if provider := getMatchingProviderForAddress(pod, providers, address); provider != "" {
			return getEndpointTargetLSPNameFromProvider(pod, provider), nil
		}
	}
	return getEndpointTargetLSPNameFromProvider(pod, util.OvnProvider), nil
}

func (c *Controller) getEndpointVpcAndSubnet(pod *v1.Pod, addresses []string, selector *v1.Service) (string, string, error) {
	network, err := c.getEndpointNetwork(pod, addresses, selector)
	if err != nil || network == nil {
		return "", "", err
	}
	return network.vpc, network.subnet, nil
}

func (c *Controller) getEndpointNetwork(pod *v1.Pod, addresses []string, selector *v1.Service) (*servicePodNetwork, error) {
	networks, err := c.servicePodNetworks(pod)
	if err != nil {
		return nil, err
	}

	var match *servicePodNetwork
	for i := range networks {
		network := &networks[i]
		// A selector target names one Pod, so every address must be allocated
		// on its interface. A static list can also contain unrelated addresses.
		matches := 0
		for _, address := range addresses {
			if slices.Contains(network.addresses, address) {
				matches++
			}
		}
		if matches == 0 {
			continue
		}
		if selector == nil {
			return network, nil
		}
		if matches != len(addresses) {
			continue
		}
		// Different VPCs can allocate the same address. Prefer the selected
		// interface, or the default one for an ordinary selector Service.
		vpc, subnet := getCustomServiceVpcAndSubnet(selector)
		if network.matches(vpc, subnet) && (vpc != "" || subnet != "" || network.isDefault) {
			return network, nil
		}
		if match == nil {
			match = network
		}
	}
	if match == nil && selector != nil {
		return nil, refuse(netv1.ReasonNotPermitted, "endpoint addresses are not allocated to Pod %s/%s", pod.Namespace, pod.Name)
	}
	return match, nil
}
