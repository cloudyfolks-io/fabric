package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"
	"k8s.io/utils/set"

	"github.com/ovn-kubernetes/libovsdb/ovsdb"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

const (
	ovnLbSvcReadyCondition = "fabric.cloudyfolks.io/LoadBalancerReady"

	reasonOvnLbSvcAllocated               = "Allocated"
	reasonOvnLbSvcAllocationFailed        = "AllocationFailed"
	reasonOvnLbSvcPortConflict            = "PortConflict"
	reasonOvnLbSvcAddressExhausted        = "AddressExhausted"
	reasonOvnLbSvcExternalNetworkNotReady = "ExternalNetworkNotReady"
	reasonOvnLbSvcNetworkSelectionFailed  = "ExternalNetworkSelectionFailed"
	reasonOvnLbSvcTrafficPolicyLocal      = "ExternalTrafficPolicyLocal"
	reasonOvnLbSvcDynamicRoutingNotReady  = "DynamicRoutingNotReady"
)

type ovnLbSvcRelease struct {
	key   string
	uid   types.UID
	vpc   string
	vips  []string
	ports []corev1.ServicePort
}

func (c *Controller) ovnLbSvcEnabled() bool {
	return c.config.EnableOvnLbSvc && c.config.EnableLb
}

func isOvnLbSvc(svc *corev1.Service, defaultLoadBalancerClass bool) bool {
	if svc == nil || svc.Spec.Type != corev1.ServiceTypeLoadBalancer {
		return false
	}
	if svc.Spec.LoadBalancerClass == nil {
		return defaultLoadBalancerClass
	}
	return *svc.Spec.LoadBalancerClass == util.LoadBalancerClass
}

func protocolOrDefault(protocol corev1.Protocol) corev1.Protocol {
	if protocol == "" {
		return corev1.ProtocolTCP
	}
	return protocol
}

func servicePortsOverlap(a, b []corev1.ServicePort) bool {
	for _, pa := range a {
		for _, pb := range b {
			if pa.Port == pb.Port && protocolOrDefault(pa.Protocol) == protocolOrDefault(pb.Protocol) {
				return true
			}
		}
	}
	return false
}

func splitRequestedLbIPs(annotation, cidrBlock string) (v4, v6 string, err error) {
	for ip := range strings.SplitSeq(annotation, ",") {
		ip = strings.TrimSpace(ip)
		if ip == "" {
			continue
		}
		proto := util.CheckProtocol(ip)
		if proto != fabricv1.ProtocolIPv4 && proto != fabricv1.ProtocolIPv6 {
			return "", "", fmt.Errorf("invalid requested ip %q", ip)
		}
		if !util.CIDRContainIP(cidrBlock, ip) {
			return "", "", fmt.Errorf("requested ip %s is not in pool subnet cidr %s", ip, cidrBlock)
		}
		switch proto {
		case fabricv1.ProtocolIPv4:
			if v4 != "" {
				return "", "", fmt.Errorf("multiple IPv4 addresses requested: %s, %s", v4, ip)
			}
			v4 = ip
		case fabricv1.ProtocolIPv6:
			if v6 != "" {
				return "", "", fmt.Errorf("multiple IPv6 addresses requested: %s, %s", v6, ip)
			}
			v6 = ip
		}
	}
	return v4, v6, nil
}

func splitAnnotationIPs(annotation string) []string {
	var ips []string
	for ip := range strings.SplitSeq(annotation, ",") {
		if ip = strings.TrimSpace(ip); ip != "" {
			ips = append(ips, ip)
		}
	}
	return ips
}

func newOvnLbSvcRelease(svc *corev1.Service, defaultVpc string) *ovnLbSvcRelease {
	vpc := svc.Annotations[util.VpcAnnotation]
	if vpc == "" {
		vpc = svc.Annotations[util.LogicalRouterAnnotation]
	}
	if vpc == "" {
		vpc = defaultVpc
	}
	return &ovnLbSvcRelease{
		key:   cache.MetaObjectToName(svc).String(),
		uid:   svc.UID,
		vpc:   vpc,
		vips:  serviceAddresses(svc),
		ports: svc.Spec.Ports,
	}
}

func (c *Controller) requeueOvnLbServices() {
	svcs, err := c.servicesLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("failed to list services: %v", err)
		return
	}
	for _, svc := range svcs {
		if isOvnLbSvc(svc, c.config.DefaultLoadBalancerClass) {
			c.addOrUpdateOvnLbSvcQueue.Add(cache.MetaObjectToName(svc).String())
		}
	}
}

func (c *Controller) requeueOvnLbServicesIn(namespace string) {
	svcs, err := c.servicesLister.Services(namespace).List(labels.Everything())
	if err != nil {
		klog.Errorf("failed to list services of namespace %s: %v", namespace, err)
		return
	}
	for _, svc := range svcs {
		if isOvnLbSvc(svc, c.config.DefaultLoadBalancerClass) {
			c.addOrUpdateOvnLbSvcQueue.Add(cache.MetaObjectToName(svc).String())
		}
	}
}

func (c *Controller) handleAddOrUpdateOvnLbSvc(key string) error {
	if !c.ovnLbSvcEnabled() {
		return nil
	}
	namespace, name, err := cache.SplitMetaNamespaceKey(key)
	if err != nil {
		utilruntime.HandleError(fmt.Errorf("invalid resource key: %s", key))
		return nil
	}

	c.svcKeyMutex.LockKey(key)
	defer func() { _ = c.svcKeyMutex.UnlockKey(key) }()

	svc, err := c.servicesLister.Services(namespace).Get(name)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		klog.Error(err)
		return err
	}

	if !isOvnLbSvc(svc, c.config.DefaultLoadBalancerClass) {
		if servedByOvnLb(svc) {
			klog.Infof("service %s lost its ovn loadbalancer claim, releasing", key)
			return c.releaseOvnLbSvc(newOvnLbSvcRelease(svc, c.config.ClusterRouter))
		}
		return nil
	}
	klog.V(3).Infof("handle add/update ovn lb service %s", key)

	ctx := context.Background()
	network, err := c.serviceExternalNetwork(ctx, svc)
	if err != nil {
		if _, ok := errors.AsType[*netapi.Refusal](err); !ok {
			return err
		}
		// an address that is already served stays: nothing shows where it would have to go
		c.recorder.Event(svc, corev1.EventTypeWarning, reasonOvnLbSvcNetworkSelectionFailed, err.Error())
		c.setOvnLbSvcCondition(svc, metav1.ConditionFalse, reasonOvnLbSvcNetworkSelectionFailed, err.Error())
		return nil
	}
	pool := network.Status.OVNName
	if pool == "" {
		msg := fmt.Sprintf("external network %s is not ready", network.Name)
		c.recorder.Event(svc, corev1.EventTypeWarning, reasonOvnLbSvcExternalNetworkNotReady, msg)
		c.setOvnLbSvcCondition(svc, metav1.ConditionFalse, reasonOvnLbSvcExternalNetworkNotReady, msg)
		return fmt.Errorf("%s", msg)
	}

	endpointSlices, err := c.endpointSlicesLister.EndpointSlices(namespace).List(
		labels.Set{discoveryv1.LabelServiceName: name}.AsSelector(),
	)
	if err != nil {
		klog.Error(err)
		return err
	}
	if err = c.replaceEndpointAddressesWithVpcIPs(svc, endpointSlices); err != nil {
		klog.Error(err)
		return err
	}
	vpcName, _, err := c.getVpcAndSubnetForEndpoints(endpointSlices, svc)
	if err != nil {
		klog.Error(err)
		return err
	}

	reason, msg, err := c.checkNetworkAnnouncePath(network, vpcName)
	if err != nil {
		return err
	}
	if msg != "" {
		c.recorder.Event(svc, corev1.EventTypeWarning, reason, msg)
		c.setOvnLbSvcCondition(svc, metav1.ConditionFalse, reason, msg)
		return fmt.Errorf("%s", msg)
	}

	requestedV4, requestedV6, err := splitRequestedLbIPs(svc.Annotations[util.LoadBalancerIPsAnnotation], strings.Join(network.Spec.CIDRs, ","))
	if err != nil {
		c.recorder.Event(svc, corev1.EventTypeWarning, reasonOvnLbSvcAllocationFailed, err.Error())
		c.setOvnLbSvcCondition(svc, metav1.ConditionFalse, reasonOvnLbSvcAllocationFailed, err.Error())
		return nil
	}
	requested := slices.DeleteFunc([]string{requestedV4, requestedV6}, func(ip string) bool { return ip == "" })

	current := ingressIPs(svc)
	moved := slices.ContainsFunc(requested, func(ip string) bool { return !slices.Contains(current, ip) })
	if len(current) != 0 && (moved || !networkContains(network, current)) {
		// the old address goes only when the next one can be had
		if err = c.reserveServiceAddresses(ctx, svc, network, requested); err != nil {
			return c.refuseOvnLbSvcAddress(svc, err)
		}
		if err = c.withdrawOvnLbSvc(newOvnLbSvcRelease(svc, c.config.ClusterRouter)); err != nil {
			return err
		}
		return fmt.Errorf("service %s leaves %s for external network %s", key, strings.Join(current, ","), network.Name)
	}

	lbIPs, err := c.claimServiceAddresses(ctx, svc, network, requested)
	if err != nil {
		return c.refuseOvnLbSvcAddress(svc, err)
	}

	if err = c.attachVpcLBsToRouter(vpcName); err != nil {
		klog.Error(err)
		return err
	}

	if announceMode(network) == netv1.AnnounceL2 {
		lspName := fmt.Sprintf("%s-%s", pool, vpcName)
		if err = c.OVNNbClient.SetLogicalSwitchPortNatAddresses(lspName, "router"); err != nil {
			klog.Errorf("failed to set nat-addresses on lsp %s: %v", lspName, err)
			return err
		}
	}

	// the status goes first: its update needs the object that was read, the patch does not
	if err = c.updateOvnLbSvcStatus(svc, lbIPs, network.Name); err != nil {
		return err
	}

	vips := strings.Join(lbIPs, ",")
	if svc.Annotations[util.RouterLBRuleVipsAnnotation] != vips {
		patch := util.KVPatch{util.RouterLBRuleVipsAnnotation: vips}
		if err = util.PatchAnnotations(c.config.KubeClient.CoreV1().Services(namespace), name, patch); err != nil {
			klog.Errorf("failed to patch service %s: %v", key, err)
			return err
		}
		c.addOrUpdateEndpointSliceQueue.Add(key)
	}
	return nil
}

// refuseOvnLbSvcAddress shows on the Service why it cannot have an address.
func (c *Controller) refuseOvnLbSvcAddress(svc *corev1.Service, err error) error {
	var refusal *netapi.Refusal
	if !errors.As(err, &refusal) {
		return err
	}
	reason := reasonOvnLbSvcAllocationFailed
	switch refusal.Reason {
	case netv1.ReasonAddressExhausted:
		reason = reasonOvnLbSvcAddressExhausted
	case netv1.ReasonConflict:
		reason = reasonOvnLbSvcPortConflict
	}
	c.recorder.Event(svc, corev1.EventTypeWarning, reason, refusal.Message)
	c.setOvnLbSvcCondition(svc, metav1.ConditionFalse, reason, refusal.Message)
	return err
}

func vpcAdvertisesLoadBalancerVips(vpc *fabricv1.Vpc) bool {
	dr := vpc.Spec.DynamicRouting
	return dr.IsEnabled() && slices.Contains(dr.Redistribute, fabricv1.RedistributeLB)
}

func (c *Controller) checkEipAnnouncePath(eip *fabricv1.OvnEip, vpcName string) string {
	if vpc, err := c.vpcsLister.Get(vpcName); err == nil && vpcAdvertisesLoadBalancerVips(vpc) {
		return ""
	}
	network, err := c.bgpNetworkOnSubnet(context.Background(), eip.Spec.ExternalSubnet)
	if err != nil {
		return err.Error()
	}
	if network != nil {
		return c.checkBgpAnnouncePath(network.Name, vpcName)
	}
	return c.checkLrpAnnouncePath(vpcName, eip.Spec.ExternalSubnet)
}

func (c *Controller) checkBgpAnnouncePath(network, vpcName string) string {
	vpc, err := c.vpcsLister.Get(vpcName)
	if err != nil {
		return fmt.Sprintf("vpc %s of external network %s: %v", vpcName, network, err)
	}
	if !vpcAdvertisesLoadBalancerVips(vpc) {
		return fmt.Sprintf("vpc %s does not advertise loadbalancer vips: enable dynamicRouting and add lb to redistribute", vpcName)
	}
	return ""
}

func (c *Controller) checkLrpAnnouncePath(vpcName, subnet string) string {
	if vpc, err := c.vpcsLister.Get(vpcName); err == nil {
		if _, ok := vpcExternalPort(vpc, subnet); ok {
			return ""
		}
	}
	lrpEip, err := c.ovnEipsLister.Get(fmt.Sprintf("%s-%s", vpcName, subnet))
	if err != nil || !lrpEip.Status.Ready || lrpEip.Spec.Type != util.OvnEipTypeLRP {
		return fmt.Sprintf("vpc %s has no ready LRP on external subnet %s: ensure the subnet is in the vpc external subnets", vpcName, subnet)
	}
	return ""
}

func (c *Controller) ovnLbSvcVpc(svc *corev1.Service) string {
	vpc := svc.Annotations[util.VpcAnnotation]
	if vpc == "" {
		vpc = svc.Annotations[util.LogicalRouterAnnotation]
	}
	if vpc == "" {
		vpc = c.config.ClusterRouter
	}
	return vpc
}

func (c *Controller) hasOvnLbSvcInVpc(vpcName, excludeKey string) bool {
	if !c.ovnLbSvcEnabled() {
		return false
	}
	claimed, err := c.claimedOvnLbServices()
	if err != nil {
		klog.Errorf("failed to list services: %v", err)
		return true
	}
	for _, svc := range claimed {
		if cache.MetaObjectToName(svc).String() == excludeKey {
			continue
		}
		if c.ovnLbSvcVpc(svc) == vpcName {
			return true
		}
	}
	return false
}

func (c *Controller) claimedOvnLbServices() ([]*corev1.Service, error) {
	svcs, err := c.servicesLister.List(labels.Everything())
	if err != nil {
		return nil, err
	}
	var claimed []*corev1.Service
	for _, svc := range svcs {
		if isOvnLbSvc(svc, c.config.DefaultLoadBalancerClass) {
			claimed = append(claimed, svc)
		}
	}
	slices.SortFunc(claimed, func(a, b *corev1.Service) int {
		return strings.Compare(cache.MetaObjectToName(a).String(), cache.MetaObjectToName(b).String())
	})
	return claimed, nil
}

func (c *Controller) setOvnLbSvcCondition(svc *corev1.Service, status metav1.ConditionStatus, reason, message string) {
	newSvc := svc.DeepCopy()
	meta.SetStatusCondition(&newSvc.Status.Conditions, metav1.Condition{
		Type:               ovnLbSvcReadyCondition,
		Status:             status,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: svc.Generation,
	})
	if equality.Semantic.DeepEqual(newSvc.Status, svc.Status) {
		return
	}
	if _, err := c.config.KubeClient.CoreV1().Services(svc.Namespace).UpdateStatus(context.Background(), newSvc, metav1.UpdateOptions{}); err != nil {
		klog.Errorf("failed to update status of service %s/%s: %v", svc.Namespace, svc.Name, err)
	}
}

func (c *Controller) updateOvnLbSvcStatus(svc *corev1.Service, lbIPs []string, network string) error {
	newSvc := svc.DeepCopy()
	ingress := make([]corev1.LoadBalancerIngress, 0, len(lbIPs))
	for _, ip := range lbIPs {
		ingress = append(ingress, corev1.LoadBalancerIngress{IP: ip})
	}
	newSvc.Status.LoadBalancer.Ingress = ingress
	meta.SetStatusCondition(&newSvc.Status.Conditions, metav1.Condition{
		Type:               ovnLbSvcReadyCondition,
		Status:             metav1.ConditionTrue,
		Reason:             reasonOvnLbSvcAllocated,
		Message:            fmt.Sprintf("assigned %s from external network %s", strings.Join(lbIPs, ","), network),
		ObservedGeneration: svc.Generation,
	})
	if equality.Semantic.DeepEqual(newSvc.Status, svc.Status) {
		return nil
	}
	if _, err := c.config.KubeClient.CoreV1().Services(svc.Namespace).UpdateStatus(context.Background(), newSvc, metav1.UpdateOptions{}); err != nil {
		klog.Errorf("failed to update status of service %s/%s: %v", svc.Namespace, svc.Name, err)
		return err
	}
	if !equality.Semantic.DeepEqual(newSvc.Status.LoadBalancer, svc.Status.LoadBalancer) {
		c.recorder.Eventf(svc, corev1.EventTypeNormal, reasonOvnLbSvcAllocated, "assigned ip %s from external network %s", strings.Join(lbIPs, ","), network)
		if svc.Spec.ExternalTrafficPolicy == corev1.ServiceExternalTrafficPolicyTypeLocal {
			c.recorder.Event(svc, corev1.EventTypeNormal, reasonOvnLbSvcTrafficPolicyLocal,
				"externalTrafficPolicy Local behaves as Cluster with preserved client source ip")
		}
	}
	return nil
}

func (c *Controller) handleDelOvnLbSvc(rel *ovnLbSvcRelease) error {
	if !c.ovnLbSvcEnabled() {
		return nil
	}

	c.svcKeyMutex.LockKey(rel.key)
	defer func() { _ = c.svcKeyMutex.UnlockKey(rel.key) }()

	return c.releaseOvnLbSvc(rel)
}

func (c *Controller) releaseOvnLbSvc(rel *ovnLbSvcRelease) error {
	namespace, name, err := cache.SplitMetaNamespaceKey(rel.key)
	if err != nil {
		utilruntime.HandleError(fmt.Errorf("invalid resource key: %s", rel.key))
		return nil
	}

	if svc, err := c.servicesLister.Services(namespace).Get(name); err == nil {
		if isOvnLbSvc(svc, c.config.DefaultLoadBalancerClass) && svc.UID == rel.uid {
			return nil
		}
	} else if !k8serrors.IsNotFound(err) {
		klog.Error(err)
		return err
	}
	if err := c.releaseServiceReservation(context.Background(), rel.key); err != nil {
		return err
	}
	return c.withdrawOvnLbSvc(rel)
}

// withdrawOvnLbSvc takes the frontends and the addresses away from a Service,
// also from one that still asks to be served.
func (c *Controller) withdrawOvnLbSvc(rel *ovnLbSvcRelease) error {
	namespace, name, err := cache.SplitMetaNamespaceKey(rel.key)
	if err != nil {
		utilruntime.HandleError(fmt.Errorf("invalid resource key: %s", rel.key))
		return nil
	}
	klog.Infof("release ovn lb service %s", rel.key)

	remaining, err := c.remainingOvnLbSvcClaimants(rel.key, rel.vips)
	if err != nil {
		klog.Error(err)
		return err
	}

	vipPorts := make([]string, 0, len(rel.vips)*len(rel.ports))
	for _, ip := range rel.vips {
		for _, port := range rel.ports {
			vipPorts = append(vipPorts, util.JoinHostPort(ip, port.Port))
		}
	}

	var vpcLBNames set.Set[string]
	vpc, err := c.vpcsLister.Get(rel.vpc)
	switch {
	case err == nil:
		vpcLBNames = set.New(
			vpc.Status.TCPLoadBalancer, vpc.Status.UDPLoadBalancer,
			vpc.Status.SctpLoadBalancer, vpc.Status.TCPSessionLoadBalancer,
			vpc.Status.UDPSessionLoadBalancer, vpc.Status.SctpSessionLoadBalancer,
		)
		vpcLBNames.Delete("")
	case k8serrors.IsNotFound(err):
		klog.Warningf("vpc %s not found for service %s, falling back to unscoped cleanup", rel.vpc, rel.key)
	default:
		klog.Error(err)
		return err
	}

	if err = c.releaseServiceFrontends(vpcLBNames, vipPorts, rel.key, rel.uid); err != nil {
		klog.Error(err)
		return err
	}

	if err = c.releaseServiceAddresses(context.Background(), rel, remaining); err != nil {
		klog.Error(err)
		return err
	}
	if len(remaining) == 0 {
		if err = c.detachVpcLBsFromRouterIfUnused(rel.vpc, rel.key, vpcLBNames); err != nil {
			klog.Error(err)
			return err
		}
	}

	svc, err := c.servicesLister.Services(namespace).Get(name)
	if k8serrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		klog.Error(err)
		return err
	}
	newSvc := svc.DeepCopy()
	newSvc.Status.LoadBalancer.Ingress = nil
	meta.RemoveStatusCondition(&newSvc.Status.Conditions, ovnLbSvcReadyCondition)
	if !equality.Semantic.DeepEqual(newSvc.Status, svc.Status) {
		if _, err = c.config.KubeClient.CoreV1().Services(namespace).UpdateStatus(context.Background(), newSvc, metav1.UpdateOptions{}); err != nil {
			klog.Errorf("failed to update status of service %s: %v", rel.key, err)
			return err
		}
	}
	if svc.Annotations[util.RouterLBRuleVipsAnnotation] != "" {
		patch := util.KVPatch{util.RouterLBRuleVipsAnnotation: nil}
		if err = util.PatchAnnotations(c.config.KubeClient.CoreV1().Services(namespace), name, patch); err != nil {
			klog.Errorf("failed to patch service %s: %v", rel.key, err)
			return err
		}
	}
	return nil
}

func (c *Controller) detachVpcLBsFromRouterIfUnused(vpcName, excludeKey string, vpcLBNames set.Set[string]) error {
	// The cluster router's LBs are shared with ordinary Kubernetes Services,
	// including legacy externally announced VIPs. Releasing the last native
	// Service does not release those router attachments.
	if vpcName == c.config.ClusterRouter {
		return nil
	}
	if vpcLBNames == nil || vpcLBNames.Len() == 0 || c.hasOvnLbSvcInVpc(vpcName, excludeKey) {
		return nil
	}
	// The headless Service of an old RouterLBRule keeps its address on these rows.
	svcs, err := c.servicesLister.List(labels.Everything())
	if err != nil {
		return err
	}
	if slices.ContainsFunc(svcs, func(svc *corev1.Service) bool {
		return svc.Annotations[util.RouterLBRuleVipsAnnotation] != "" && c.ovnLbSvcVpc(svc) == vpcName &&
			cache.MetaObjectToName(svc).String() != excludeKey
	}) {
		return nil
	}
	klog.Infof("detach LBs from router %s after last ovn lb service released", vpcName)
	return c.OVNNbClient.LogicalRouterUpdateLoadBalancers(vpcName, ovsdb.MutateOperationDelete, vpcLBNames.UnsortedList()...)
}

func (c *Controller) remainingOvnLbSvcClaimants(excludeKey string, ips []string) ([]string, error) {
	claimed, err := c.claimedOvnLbServices()
	if err != nil {
		return nil, err
	}
	var remaining []string
	for _, cand := range claimed {
		candKey := cache.MetaObjectToName(cand).String()
		if candKey == excludeKey {
			continue
		}
		candIPs := serviceAddresses(cand)
		if slices.ContainsFunc(candIPs, func(ip string) bool { return slices.Contains(ips, ip) }) {
			remaining = append(remaining, candKey)
		}
	}
	return remaining, nil
}
