package controller

import (
	"context"
	"fmt"
	"net"
	"reflect"
	"slices"

	v1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

type vpcService struct {
	Vips     []string
	Vpc      string
	Protocol v1.Protocol
	Svc      *v1.Service
}

type updateSvcObject struct {
	key      string
	previous *v1.Service
}

type serviceVIP struct {
	vpc      string
	protocol v1.Protocol
	socket   string
	session  bool
}

func (c *Controller) enqueueAddService(obj any) {
	svc := obj.(*v1.Service)
	key := cache.MetaObjectToName(svc).String()

	if c.config.EnableLb {
		klog.V(3).Infof("enqueue add service %s", key)
		c.addOrUpdateEndpointSliceQueue.Add(key)
	}

	if c.ovnLbSvcEnabled() && (svc.Spec.Type == v1.ServiceTypeLoadBalancer || hasOvnLbSvcStatus(svc)) {
		klog.V(3).Infof("enqueue add ovn lb service %s", key)
		c.addOrUpdateOvnLbSvcQueue.Add(key)
	}
}

func (c *Controller) enqueueDeleteService(obj any) {
	var svc *v1.Service
	switch t := obj.(type) {
	case *v1.Service:
		svc = t
	case cache.DeletedFinalStateUnknown:
		s, ok := t.Obj.(*v1.Service)
		if !ok {
			klog.Warningf("unexpected object type: %T", t.Obj)
			return
		}
		svc = s
	default:
		klog.Warningf("unexpected type: %T", obj)
		return
	}

	if c.ovnLbSvcEnabled() && (isOvnLbSvc(svc, c.config.DefaultLoadBalancerClass) || hasOvnLbSvcReservation(svc)) {
		klog.Infof("enqueue release ovn lb service %s/%s", svc.Namespace, svc.Name)
		c.delOvnLbSvcQueue.Add(newOvnLbSvcRelease(svc, c.config.ClusterRouter))
		// claimed services are fully owned by the ovn-lb-svc path; the
		// legacy path mirrors status ingress and cluster IPs into the same
		// LB rows and would fight the pool allocation (or resurrect VIPs the
		// pool has just released).
		return
	}

	if !c.config.EnableLb {
		return
	}

	klog.Infof("enqueue delete service %s/%s", svc.Namespace, svc.Name)

	c.enqueueServiceVIPCleanup(svc, getVipIps(svc))
}

func (c *Controller) enqueueServiceVIPCleanup(svc *v1.Service, ips []string) {
	if len(ips) == 0 {
		return
	}
	for _, vpc := range serviceVIPScopes(svc) {
		if vpc == "" {
			vpc = c.config.ClusterRouter
		}
		for _, port := range svc.Spec.Ports {
			vpcSvc := &vpcService{
				Protocol: protocolOrDefault(port.Protocol),
				Vpc:      vpc,
				Svc:      svc,
			}
			for _, ip := range ips {
				vpcSvc.Vips = append(vpcSvc.Vips, util.JoinHostPort(ip, port.Port))
			}
			klog.V(3).Infof("delete vpc service: %v", vpcSvc)
			c.deleteServiceQueue.Add(vpcSvc)
		}
	}
}

func (c *Controller) enqueueUpdateService(oldObj, newObj any) {
	oldSvc := oldObj.(*v1.Service)
	newSvc := newObj.(*v1.Service)
	if oldSvc.UID == newSvc.UID && oldSvc.ResourceVersion == newSvc.ResourceVersion {
		return
	}

	if c.ovnLbSvcEnabled() {
		oldClaimed := isOvnLbSvc(oldSvc, c.config.DefaultLoadBalancerClass)
		newClaimed := isOvnLbSvc(newSvc, c.config.DefaultLoadBalancerClass)
		if oldClaimed && (!newClaimed || oldSvc.UID != newSvc.UID) {
			klog.Infof("enqueue release ovn lb service %s/%s", oldSvc.Namespace, oldSvc.Name)
			c.delOvnLbSvcQueue.Add(newOvnLbSvcRelease(oldSvc, c.config.ClusterRouter))
		}
		if newClaimed {
			key := cache.MetaObjectToName(newSvc).String()
			c.addOrUpdateOvnLbSvcQueue.Add(key)
			portsChanged := !reflect.DeepEqual(oldSvc.Spec.Ports, newSvc.Spec.Ports) || oldSvc.Spec.SessionAffinity != newSvc.Spec.SessionAffinity
			if portsChanged && oldClaimed && oldSvc.UID == newSvc.UID {
				// ClusterIP follows the spec even when an external edit is refused.
				c.enqueueServiceVIPCleanup(oldSvc, util.ServiceClusterIPs(*oldSvc))
			}
			if oldSvc.UID != newSvc.UID || portsChanged || oldSvc.Spec.ExternalTrafficPolicy != newSvc.Spec.ExternalTrafficPolicy ||
				!slices.Equal(serviceAddresses(oldSvc), serviceAddresses(newSvc)) ||
				serviceAllocationVpc(oldSvc) != serviceAllocationVpc(newSvc) ||
				acceptedServiceListeners(oldSvc).String() != acceptedServiceListeners(newSvc).String() {
				c.addOrUpdateEndpointSliceQueue.Add(key)
			}
			// claimed services are fully owned by the ovn-lb-svc path; the
			// legacy path would mirror cluster IPs and status ingress into
			// the same LB rows and fight the pool allocation. Services
			// migrating away from the claim (oldClaimed && !newClaimed)
			// still fall through so the legacy path can release anything the
			// legacy status carried.
			return
		}
	}

	if !c.config.EnableLb {
		return
	}

	key := cache.MetaObjectToName(newSvc).String()
	ruleService := newSvc.Annotations[util.SwitchLBRuleVipsAnnotation] != "" ||
		newSvc.Annotations[util.RouterLBRuleVipsAnnotation] != ""
	if ruleService && serviceHealthChecksDisabled(oldSvc) != serviceHealthChecksDisabled(newSvc) {
		c.addOrUpdateEndpointSliceQueue.Add(key)
	}

	oldClusterIps := getVipIps(oldSvc)
	newClusterIps := getVipIps(newSvc)

	if newSvc.Spec.Type != v1.ServiceTypeLoadBalancer &&
		oldSvc.DeletionTimestamp.Equal(newSvc.DeletionTimestamp) &&
		oldSvc.Annotations[util.VpcAnnotation] == newSvc.Annotations[util.VpcAnnotation] &&
		oldSvc.Annotations[util.LogicalRouterAnnotation] == newSvc.Annotations[util.LogicalRouterAnnotation] &&
		slices.Equal(oldClusterIps, newClusterIps) &&
		reflect.DeepEqual(oldSvc.Spec, newSvc.Spec) {
		return
	}

	klog.V(3).Infof("enqueue update service %s", key)
	c.updateServiceQueue.Add(&updateSvcObject{key: key, previous: oldSvc})
	if c.config.EnableOVNLBPreferLocal &&
		newSvc.Spec.Type == v1.ServiceTypeLoadBalancer &&
		oldSvc.Spec.ExternalTrafficPolicy != newSvc.Spec.ExternalTrafficPolicy {
		c.addOrUpdateEndpointSliceQueue.Add(cache.MetaObjectToName(newSvc).String())
	}
}

func (c *Controller) handleDeleteService(service *vpcService) error {
	key := cache.MetaObjectToName(service.Svc).String()

	c.svcKeyMutex.LockKey(key)
	defer func() { _ = c.svcKeyMutex.UnlockKey(key) }()
	klog.Infof("handle delete service %s", key)

	vips := make([]serviceVIP, 0, len(service.Vips))
	for _, socket := range service.Vips {
		vips = append(vips, serviceVIP{vpc: service.Vpc, protocol: service.Protocol, socket: socket})
	}
	return c.removeUnusedServiceVIPs(service.Vpc, vips, service.Svc)
}

// removeUnusedServiceVIPs withdraws the Service from frontends it no longer
// declares. Only the record written for this Service and UID is released: a
// frontend stays while another Service uses it, and a frontend without such a
// record is left alone because nothing shows that this Service programmed it.
func (c *Controller) removeUnusedServiceVIPs(vpcName string, vips []serviceVIP, owner *v1.Service) error {
	if vpcName == "" || len(vips) == 0 || owner == nil {
		return nil
	}
	vpc, err := c.vpcsLister.Get(vpcName)
	if k8serrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}

	// The same Service may still declare the frontend after an update.
	var active map[serviceVIP]struct{}
	current, err := c.servicesLister.Services(owner.Namespace).Get(owner.Name)
	if err != nil && !k8serrors.IsNotFound(err) {
		return err
	}
	if err == nil && current.UID == owner.UID && current.DeletionTimestamp == nil {
		active = c.activeServiceVIPs([]*v1.Service{current})
	}
	key := cache.MetaObjectToName(owner).String()
	recorded := recordedServiceLoadBalancers(vpc)
	generated := c.GenVpcLoadBalancer(vpcName)
	for _, vip := range vips {
		fallback := serviceLoadBalancers(*generated, vip.protocol)
		for index, lb := range serviceLoadBalancers(recorded, vip.protocol) {
			vip.session = index == 1
			if serviceVIPActive(active, vip) {
				continue
			}
			if lb == "" {
				if lb = fallback[index]; lb == "" {
					continue
				}
			}
			// The row is the one of this VPC, protocol and affinity only.
			if _, err := c.OVNNbClient.LoadBalancerReleaseVip(lb, vip.socket, key, string(owner.UID)); err != nil {
				return err
			}
		}
	}
	return nil
}

func (c *Controller) removePreviousServiceVIPs(svc *v1.Service) error {
	for _, vpc := range serviceVIPScopes(svc) {
		if vpc == "" {
			vpc = c.config.ClusterRouter
		}
		if err := c.removeUnusedServiceVIPs(vpc, serviceVIPs(svc, vpc), svc); err != nil {
			return err
		}
	}
	return nil
}

func (c *Controller) handleUpdateService(item *updateSvcObject) error {
	key := item.key
	namespace, name, err := cache.SplitMetaNamespaceKey(key)
	if err != nil {
		utilruntime.HandleError(fmt.Errorf("invalid resource key %s: %w", key, err))
		return nil
	}

	c.svcKeyMutex.LockKey(key)
	defer func() { _ = c.svcKeyMutex.UnlockKey(key) }()
	klog.Infof("handle update service %s", key)

	previousVIPs := serviceVIPs(item.previous, serviceVIPVpc(item.previous))
	svc, err := c.servicesLister.Services(namespace).Get(name)
	if k8serrors.IsNotFound(err) {
		return c.removePreviousServiceVIPs(item.previous)
	}
	if err != nil {
		return err
	}
	if c.ovnLbSvcEnabled() && isOvnLbSvc(svc, c.config.DefaultLoadBalancerClass) {
		return nil
	}

	vpcName := serviceVIPVpc(svc)
	vips := serviceVIPs(svc, vpcName)
	vipsChanged := !slices.Equal(previousVIPs, vips)
	routerChanged := item.previous != nil && item.previous.Annotations[util.LogicalRouterAnnotation] != svc.Annotations[util.LogicalRouterAnnotation]
	if vipsChanged || routerChanged {
		if err := c.removePreviousServiceVIPs(item.previous); err != nil {
			return err
		}
	}
	needUpdate := item.previous == nil || !reflect.DeepEqual(item.previous.Spec, svc.Spec) || routerChanged || vipsChanged
	if !needUpdate {
		if vpcName == "" {
			vpcName = c.config.ClusterRouter
		}
		vpc, err := c.vpcsLister.Get(vpcName)
		if err != nil {
			return err
		}
		desired := make(map[string][]string)
		recorded := recordedServiceLoadBalancers(vpc)
		for _, vip := range vips {
			loadBalancers := serviceLoadBalancers(recorded, vip.protocol)
			lb := loadBalancers[0]
			if vip.session {
				lb = loadBalancers[1]
			}
			if lb != "" {
				desired[lb] = append(desired[lb], vip.socket)
			}
		}
		for lb, sockets := range desired {
			observed, err := c.OVNNbClient.GetLoadBalancer(lb, false)
			if err != nil {
				return err
			}
			for _, socket := range sockets {
				if _, found := observed.Vips[socket]; !found {
					needUpdate = true
					break
				}
			}
		}
	}
	if err := c.checkServiceLBIPBelongToSubnet(svc); err != nil {
		return err
	}
	if needUpdate {
		c.addOrUpdateEndpointSliceQueue.Add(key)
	}
	return nil
}

func serviceVIPVpc(svc *v1.Service) string {
	if svc == nil {
		return ""
	}
	if vpc := svc.Annotations[util.VpcAnnotation]; vpc != "" {
		return vpc
	}
	return svc.Annotations[util.LogicalRouterAnnotation]
}

func serviceVIPScopes(svc *v1.Service) []string {
	if svc == nil {
		return nil
	}
	vpc := serviceVIPVpc(svc)
	if declared := svc.Annotations[util.LogicalRouterAnnotation]; declared != "" && declared != vpc {
		return []string{vpc, declared}
	}
	return []string{vpc}
}

func serviceVIPs(svc *v1.Service, vpc string) []serviceVIP {
	if svc == nil {
		return nil
	}
	return requestedServiceListeners(svc).vips(withoutHandoffIP(svc, getVipIps(svc)), vpc)
}

func (l serviceListeners) vips(ips []string, vpc string) []serviceVIP {
	vips := make([]serviceVIP, 0, len(l.ports)*len(ips))
	for _, port := range l.ports {
		for _, ip := range ips {
			vips = append(vips, serviceVIP{
				vpc: vpc, protocol: protocolOrDefault(port.Protocol), socket: util.JoinHostPort(ip, port.Port),
				session: l.session,
			})
		}
	}
	return vips
}

func (c *Controller) activeServiceVIPs(services []*v1.Service) map[serviceVIP]struct{} {
	active := make(map[serviceVIP]struct{})
	for _, svc := range services {
		// A stale annotation on a former borrower cannot keep an OVN
		// record alive when the endpoint writer no longer serves it.
		frontends, _, _ := c.serviceFrontendIPs(svc)
		for _, vpc := range serviceVIPScopes(svc) {
			vips := requestedServiceListeners(svc).vips(frontends, vpc)
			if c.ovnLbSvcEnabled() && isOvnLbSvc(svc, c.config.DefaultLoadBalancerClass) {
				vips = requestedServiceListeners(svc).vips(util.ServiceClusterIPs(*svc), vpc)
				accepted := acceptedServiceListeners(svc)
				ips := serviceAddresses(svc)
				scope := accepted.vpc
				if scope == "" {
					scope = vpc
				}
				accepted.ports = accepted.currentPorts(svc)
				vips = append(vips, accepted.vips(ips, scope)...)
				if !accepted.recorded && len(accepted.ports) == 0 {
					// Before migration, preserve this UID's records on the
					// assigned IP until the allocator can reconcile them.
					for _, ip := range ips {
						active[serviceVIP{vpc: vpc, socket: canonicalIP(ip)}] = struct{}{}
					}
				}
			}
			for _, vip := range vips {
				active[vip] = struct{}{}
			}
		}
	}
	return active
}

func serviceVIPActive(active map[serviceVIP]struct{}, vip serviceVIP) bool {
	if _, found := active[vip]; found {
		return true
	}
	if ip, _, err := net.SplitHostPort(vip.socket); err == nil {
		if _, found := active[serviceVIP{vpc: vip.vpc, socket: canonicalIP(ip)}]; found {
			return true
		}
		if _, found := active[serviceVIP{socket: canonicalIP(ip)}]; found {
			return true
		}
	}
	vip.vpc = ""
	_, found := active[vip]
	return found
}

func recordedServiceLoadBalancers(vpc *fabricv1.Vpc) VpcLoadBalancer {
	return VpcLoadBalancer{
		TCPLoadBalancer: vpc.Status.TCPLoadBalancer, TCPSessLoadBalancer: vpc.Status.TCPSessionLoadBalancer,
		UDPLoadBalancer: vpc.Status.UDPLoadBalancer, UDPSessLoadBalancer: vpc.Status.UDPSessionLoadBalancer,
		SctpLoadBalancer: vpc.Status.SctpLoadBalancer, SctpSessLoadBalancer: vpc.Status.SctpSessionLoadBalancer,
	}
}

func serviceLoadBalancers(lbs VpcLoadBalancer, protocol v1.Protocol) [2]string {
	switch protocol {
	case v1.ProtocolTCP:
		return [2]string{lbs.TCPLoadBalancer, lbs.TCPSessLoadBalancer}
	case v1.ProtocolUDP:
		return [2]string{lbs.UDPLoadBalancer, lbs.UDPSessLoadBalancer}
	case v1.ProtocolSCTP:
		return [2]string{lbs.SctpLoadBalancer, lbs.SctpSessLoadBalancer}
	default:
		return [2]string{}
	}
}

func serviceAnnotationVips(svc *v1.Service) []string {
	vips := splitAnnotationIPs(svc.Annotations[util.SwitchLBRuleVipsAnnotation])
	return append(vips, splitAnnotationIPs(svc.Annotations[util.RouterLBRuleVipsAnnotation])...)
}

func serviceIngressIPs(svc *v1.Service) []string {
	if svc.Annotations[util.AttachmentProvider] != "" {
		return nil
	}
	return ingressIPs(svc)
}

// Traffic policy updates can mutate an existing frontend without claiming it.
// For native Services they must use the same allocation as the endpoint writer.
func (c *Controller) serviceExternalTrafficIPs(svc *v1.Service) []string {
	if c.ovnLbSvcEnabled() && isOvnLbSvc(svc, c.config.DefaultLoadBalancerClass) {
		return serviceAddresses(svc)
	}
	return c.nonNativeServiceIPs(svc, ingressIPs(svc))
}

// A class change can reach the endpoint worker before the old allocation
// has been withdrawn. Never adopt those entries through the legacy path.
func (c *Controller) nonNativeServiceIPs(svc *v1.Service, ips []string) []string {
	ips = withoutHandoffIP(svc, ips)
	if c.ovnLbSvcEnabled() && hasOvnLbSvcStatus(svc) {
		assigned, _ := serviceAssignment(svc)
		return slices.DeleteFunc(ips, func(ip string) bool { return containsServiceIP(assigned, ip) })
	}
	return ips
}

func getVipIps(svc *v1.Service) []string {
	return mergeServiceIPs(serviceAnnotationVips(svc), util.ServiceClusterIPs(*svc), serviceIngressIPs(svc))
}

func mergeServiceIPs(groups ...[]string) []string {
	var ips []string
	for _, group := range groups {
		for _, ip := range group {
			if !slices.Contains(ips, ip) {
				ips = append(ips, ip)
			}
		}
	}
	return ips
}

// serviceFrontendIPs restricts writes to allocated IPs. The broader list from
// getVipIps is also used to locate old records for UID-scoped cleanup.
func (c *Controller) serviceFrontendIPs(svc *v1.Service) (ips, checked, legacy []string) {
	cluster := util.ServiceClusterIPs(*svc)
	if c.ovnLbSvcEnabled() && isOvnLbSvc(svc, c.config.DefaultLoadBalancerClass) {
		// Status is published before its annotation mirror. A requester can
		// set, change or remove that mirror at any time.
		checked = serviceAddresses(svc)
		return mergeServiceIPs(checked, cluster), checked, nil
	}

	ingress := c.nonNativeServiceIPs(svc, serviceIngressIPs(svc))
	for _, ip := range c.nonNativeServiceIPs(svc, serviceAnnotationVips(svc)) {
		if !slices.Contains(cluster, ip) && !slices.Contains(ingress, ip) {
			// Old rules used headless Services. Where tenants or the native
			// allocator manage addresses, require the exact OVN ownership record.
			if svc.Spec.ClusterIP != v1.ClusterIPNone {
				continue
			}
			if c.ovnLbSvcEnabled() || (c.publicAPI.reader != nil && !c.isPlatformNamespace(svc.Namespace)) {
				legacy = append(legacy, ip)
			}
		}
		checked = append(checked, ip)
	}
	return mergeServiceIPs(checked, cluster, ingress), checked, legacy
}

func (c *Controller) checkServiceLBIPBelongToSubnet(svc *v1.Service) error {
	desiredSubnet := ""
	if len(svc.Status.LoadBalancer.Ingress) > 0 {
		subnets, err := c.subnetsLister.List(labels.Everything())
		if err != nil {
			klog.Errorf("failed to list subnets: %v", err)
			return err
		}
		for _, subnet := range subnets {
			for _, ingress := range svc.Status.LoadBalancer.Ingress {
				if ingress.IP == "" {
					continue
				}
				if util.CIDRContainIP(subnet.Spec.CIDRBlock, ingress.IP) {
					desiredSubnet = subnet.Name
					break
				}
			}
		}
	}

	cur, ok := svc.Annotations[util.ServiceExternalIPFromSubnetAnnotation]
	if desiredSubnet == "" {
		if !ok {
			return nil
		}
	} else if cur == desiredSubnet {
		return nil
	}

	newSvc := svc.DeepCopy()
	if desiredSubnet != "" {
		if newSvc.Annotations == nil {
			newSvc.Annotations = map[string]string{}
		}
		newSvc.Annotations[util.ServiceExternalIPFromSubnetAnnotation] = desiredSubnet
	} else {
		delete(newSvc.Annotations, util.ServiceExternalIPFromSubnetAnnotation)
	}

	klog.Infof("update service %s/%s external IP subnet annotation: %q -> %q",
		svc.Namespace, svc.Name, cur, desiredSubnet)
	if _, err := c.config.KubeClient.CoreV1().Services(svc.Namespace).Update(context.TODO(), newSvc, metav1.UpdateOptions{}); err != nil {
		klog.Errorf("failed to update service %s/%s: %v", svc.Namespace, svc.Name, err)
		return err
	}

	return nil
}
