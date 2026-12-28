package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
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
	"github.com/cloudyfolks-io/fabric/pkg/ovs"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

const (
	ovnLbSvcReadyCondition     = "fabric.cloudyfolks.io/LoadBalancerReady"
	ovnLbSvcAllocatedCondition = "fabric.cloudyfolks.io/LoadBalancerAllocated"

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
	serviceOwner
	resourceVersion string
	vpc             string
	addresses       []string
	clusterIPs      []string
	ports           []corev1.ServicePort
	unknownPorts    bool
}

func (c *Controller) ovnLbSvcEnabled() bool {
	return c.config.EnableOvnLbSvc && c.config.EnableLb
}

func isOvnLbSvc(svc *corev1.Service, defaultLoadBalancerClass bool) bool {
	if svc == nil || svc.Spec.Type != corev1.ServiceTypeLoadBalancer {
		return false
	}
	if svc.Spec.LoadBalancerClass == nil {
		return defaultLoadBalancerClass && handoffServiceIP(svc) == ""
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
	vpc := serviceAllocationVpc(svc)
	if vpc == "" {
		vpc = defaultVpc
	}
	assigned, _ := serviceAssignment(svc)
	return &ovnLbSvcRelease{
		serviceOwner:    serviceOwnerOf(svc),
		resourceVersion: svc.ResourceVersion,
		vpc:             vpc,
		addresses:       assigned,
		clusterIPs:      util.ServiceClusterIPs(*svc),
		ports:           serviceReleasePorts(svc),
		unknownPorts:    len(assigned) != 0 && len(acceptedServiceListeners(svc).ports) == 0,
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

	// Endpoint changes also enqueue ordinary Services. Only make a live read
	// for a Service that can acquire or relinquish a native allocation.
	cached, err := c.servicesLister.Services(namespace).Get(name)
	if k8serrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !isOvnLbSvc(cached, c.config.DefaultLoadBalancerClass) && !hasOvnLbSvcStatus(cached) {
		return nil
	}
	ctx := context.Background()
	svc, err := c.config.KubeClient.CoreV1().Services(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		klog.Error(err)
		return err
	}

	if svc.DeletionTimestamp != nil {
		return nil
	}
	if !isOvnLbSvc(svc, c.config.DefaultLoadBalancerClass) {
		if hasOvnLbSvcStatus(svc) {
			klog.Infof("service %s lost its ovn loadbalancer claim, releasing", key)
			return c.withdrawOvnLbSvc(newOvnLbSvcRelease(svc, c.config.ClusterRouter), false)
		}
		return nil
	}
	klog.V(3).Infof("handle add/update ovn lb service %s", key)

	if _, lost := serviceAssignment(svc); lost {
		// Retire the old OVN records before giving up the address. Updating
		// status queues a new reconcile with the remaining ingress entries.
		return c.withdrawOvnLbSvc(newOvnLbSvcRelease(svc, c.config.ClusterRouter), false)
	}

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

	// The separate deletion worker must not miss a borrower between the
	// IPAM decision and its status write. Always take the Service key first.
	c.serviceClaimMutex.Lock()
	defer c.serviceClaimMutex.Unlock()

	current := serviceAddresses(svc)
	moved := slices.ContainsFunc(requested, func(ip string) bool { return !containsServiceIP(current, ip) })
	if len(current) != 0 && (moved || !networkContains(network, current)) {
		// the old address goes only when the next one can be had
		if err = c.reserveServiceAddresses(ctx, svc, network, requested); err != nil {
			return c.refuseOvnLbSvcAddress(svc, err)
		}
		if err = c.withdrawOvnLbSvcLocked(newOvnLbSvcRelease(svc, c.config.ClusterRouter), true); err != nil {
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

	// Publish the allocation before mirroring it. Use the version returned by
	// UpdateStatus so a concurrent edit or replacement cannot receive this patch.
	allocated := !slices.Equal(current, lbIPs)
	if svc, err = c.updateOvnLbSvcStatus(svc, lbIPs, network.Name, vpcName); err != nil {
		return err
	}

	vips := strings.Join(lbIPs, ",")
	changed := svc.Annotations[util.RouterLBRuleVipsAnnotation] != vips
	if changed {
		if _, err = c.patchOvnLbSvcVIP(ctx, svc, &vips); err != nil {
			klog.Errorf("failed to patch service %s: %v", key, err)
			return err
		}
	}
	if allocated || changed {
		c.addOrUpdateEndpointSliceQueue.Add(key)
	}
	return nil
}

func (c *Controller) patchOvnLbSvcVIP(ctx context.Context, svc *corev1.Service, value *string) (*corev1.Service, error) {
	patch, err := json.Marshal(map[string]any{
		"metadata": map[string]any{
			"uid":             svc.UID,
			"resourceVersion": svc.ResourceVersion,
			"annotations":     map[string]*string{util.RouterLBRuleVipsAnnotation: value},
		},
	})
	if err != nil {
		return nil, err
	}
	return c.config.KubeClient.CoreV1().Services(svc.Namespace).Patch(ctx, svc.Name, types.MergePatchType, patch, metav1.PatchOptions{})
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

// The endpoint writer's annotation may have been removed or replaced since
// the grant. Cleanup and detachment follow the VPC of the actual allocation.
func serviceAllocationVpc(svc *corev1.Service) string {
	if ips, _ := serviceAssignment(svc); len(ips) != 0 {
		if vpc := acceptedServiceListeners(svc).vpc; vpc != "" {
			return vpc
		}
	}
	return serviceVIPVpc(svc)
}

func (c *Controller) ovnLbSvcVpc(svc *corev1.Service) string {
	vpc := serviceAllocationVpc(svc)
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

func setOvnLbSvcAllocation(svc *corev1.Service, ips []string, generation int64) {
	meta.SetStatusCondition(&svc.Status.Conditions, metav1.Condition{
		Type:               ovnLbSvcAllocatedCondition,
		Status:             metav1.ConditionTrue,
		Reason:             reasonOvnLbSvcAllocated,
		Message:            serviceAllocationPrefix(svc) + strings.Join(ips, ","),
		ObservedGeneration: generation,
	})
}

func (c *Controller) setOvnLbSvcCondition(svc *corev1.Service, status metav1.ConditionStatus, reason, message string) {
	newSvc := svc.DeepCopy()
	// Migrate a legacy assignment in the same write that replaces its only
	// evidence with a diagnostic. A refusal never establishes a new claim.
	if meta.FindStatusCondition(svc.Status.Conditions, ovnLbSvcAllocatedCondition) == nil {
		if ips := serviceAddresses(svc); len(ips) != 0 {
			ready := meta.FindStatusCondition(svc.Status.Conditions, ovnLbSvcReadyCondition)
			setOvnLbSvcAllocation(newSvc, ips, ready.ObservedGeneration)
		}
	}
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

// Change only Fabric's entries on a copy of the Service, before updating the
// conditions that identify them. Passing no IPs withdraws the allocation.
func setOvnLbSvcIngress(svc *corev1.Service, ips []string) {
	current, _ := serviceAssignment(svc)
	if slices.Equal(current, ips) {
		return
	}
	ingress := slices.DeleteFunc(svc.Status.LoadBalancer.Ingress, func(i corev1.LoadBalancerIngress) bool {
		return containsServiceIP(current, i.IP)
	})
	for _, ip := range ips {
		ingress = append(ingress, corev1.LoadBalancerIngress{IP: ip})
	}
	svc.Status.LoadBalancer.Ingress = ingress
}

func (c *Controller) updateOvnLbSvcStatus(svc *corev1.Service, lbIPs []string, network, vpcName string) (*corev1.Service, error) {
	if err := c.prepareServiceListeners(svc, lbIPs, vpcName); err != nil {
		return nil, c.refuseOvnLbSvcAddress(svc, err)
	}
	newSvc := svc.DeepCopy()
	setOvnLbSvcIngress(newSvc, lbIPs)
	setOvnLbSvcAllocation(newSvc, lbIPs, svc.Generation)
	allocation := meta.FindStatusCondition(newSvc.Status.Conditions, ovnLbSvcAllocatedCondition)
	allocation.Message += " on " + requestedServiceListeners(svc).String() + " in " + vpcName
	meta.SetStatusCondition(&newSvc.Status.Conditions, metav1.Condition{
		Type:               ovnLbSvcReadyCondition,
		Status:             metav1.ConditionTrue,
		Reason:             reasonOvnLbSvcAllocated,
		Message:            fmt.Sprintf("assigned %s from external network %s", strings.Join(lbIPs, ","), network),
		ObservedGeneration: svc.Generation,
	})
	if equality.Semantic.DeepEqual(newSvc.Status, svc.Status) {
		return svc, nil
	}
	updated, err := c.config.KubeClient.CoreV1().Services(svc.Namespace).UpdateStatus(context.Background(), newSvc, metav1.UpdateOptions{})
	if err != nil {
		klog.Errorf("failed to update status of service %s/%s: %v", svc.Namespace, svc.Name, err)
		return nil, err
	}
	if !equality.Semantic.DeepEqual(newSvc.Status.LoadBalancer, svc.Status.LoadBalancer) {
		c.recorder.Eventf(svc, corev1.EventTypeNormal, reasonOvnLbSvcAllocated, "assigned ip %s from external network %s", strings.Join(lbIPs, ","), network)
		if svc.Spec.ExternalTrafficPolicy == corev1.ServiceExternalTrafficPolicyTypeLocal {
			c.recorder.Event(svc, corev1.EventTypeNormal, reasonOvnLbSvcTrafficPolicyLocal,
				"externalTrafficPolicy Local behaves as Cluster with preserved client source ip")
		}
	}
	return updated, nil
}

func (c *Controller) handleDelOvnLbSvc(rel *ovnLbSvcRelease) error {
	if !c.ovnLbSvcEnabled() {
		return nil
	}

	c.svcKeyMutex.LockKey(rel.key)
	defer func() { _ = c.svcKeyMutex.UnlockKey(rel.key) }()

	return c.withdrawOvnLbSvc(rel, false)
}

// Only a move keeps the reservation for the next reconcile. Deletion,
// a class change or loss of ingress gives it back to the pool.
func (c *Controller) withdrawOvnLbSvc(rel *ovnLbSvcRelease, moving bool) error {
	c.serviceClaimMutex.Lock()
	defer c.serviceClaimMutex.Unlock()
	return c.withdrawOvnLbSvcLocked(rel, moving)
}

func (c *Controller) withdrawOvnLbSvcLocked(rel *ovnLbSvcRelease, moving bool) error {
	namespace, name, err := cache.SplitMetaNamespaceKey(rel.key)
	if err != nil {
		utilruntime.HandleError(fmt.Errorf("invalid resource key: %s", rel.key))
		return nil
	}

	ctx := context.Background()
	services := c.config.KubeClient.CoreV1().Services(namespace)
	svc, err := services.Get(ctx, name, metav1.GetOptions{})
	if err != nil && !k8serrors.IsNotFound(err) {
		return err
	}
	gone := k8serrors.IsNotFound(err)
	replaced := !gone && svc.UID != rel.uid
	if gone || replaced {
		moving = false
	} else {
		if !moving && isOvnLbSvc(svc, c.config.DefaultLoadBalancerClass) {
			assigned, lost := serviceAssignment(svc)
			if !lost || svc.ResourceVersion != rel.resourceVersion || !slices.Equal(assigned, rel.addresses) {
				return nil
			}
		}
		if moving && (svc.ResourceVersion != rel.resourceVersion || !isOvnLbSvc(svc, c.config.DefaultLoadBalancerClass) ||
			len(rel.addresses) == 0 || !slices.Equal(rel.addresses, serviceAddresses(svc))) {
			return fmt.Errorf("service %s changed before its address could be moved", rel.key)
		}
	}
	klog.Infof("release ovn lb service %s (%s)", rel.key, rel.uid)

	networks, err := addressNetworks(ctx, c.externalNetworks)
	if err != nil {
		return err
	}
	// A relist can jump from before a grant straight to a type change.
	// Use a surviving UID-bound assignment even when the departing Service
	// was a borrower and therefore has no IPAM reservation of its own.
	if !gone && !replaced && hasOvnLbSvcReservation(svc) {
		rel = newOvnLbSvcRelease(svc, c.config.ClusterRouter)
	}
	// Only the granted addresses can have been mirrored in the annotation.
	// Reservations recovered below may also include unpublished claims.
	mirror := strings.Join(rel.addresses, ",")
	held := c.serviceAddressClaims.Reservations(rel.claimKey())
	rel = rel.withReservations(networks, held)
	remaining, err := c.remainingOvnLbSvcClaimants(ctx, rel)
	if err != nil {
		klog.Error(err)
		return err
	}

	vips := rel.addresses
	if gone || replaced {
		vips = mergeServiceIPs(vips, rel.clusterIPs)
	}
	vipPorts := make([]string, 0, len(vips)*len(rel.ports))
	for _, ip := range vips {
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

	if err = c.releaseServiceFrontends(vpcLBNames, vipPorts, rel); err != nil {
		klog.Error(err)
		return err
	}
	if err = c.releaseStaleServiceRecords(ctx, rel, gone || replaced, remaining); err != nil {
		return err
	}

	// Detachment excludes a Service by name, which would also exclude its replacement.
	if !replaced && len(remaining) == 0 && len(rel.addresses) != 0 {
		if err = c.detachVpcLBsFromRouterIfUnused(rel.vpc, rel.key, vpcLBNames); err != nil {
			klog.Error(err)
			return err
		}
	}

	if len(remaining) != 0 {
		if err = c.retainServiceAddresses(networks, rel, remaining, held); err != nil {
			return err
		}
	}

	if !gone && !replaced && hasOvnLbSvcStatus(svc) {
		// On conflict leave the durable allocation and IPAM claim for a retry.
		// The patch response supplies the resource version for the status write.
		if mirror != "" && svc.Annotations[util.RouterLBRuleVipsAnnotation] == mirror {
			if svc, err = c.patchOvnLbSvcVIP(ctx, svc, nil); err != nil {
				return err
			}
		}
		newSvc := svc.DeepCopy()
		setOvnLbSvcIngress(newSvc, nil)
		meta.RemoveStatusCondition(&newSvc.Status.Conditions, ovnLbSvcAllocatedCondition)
		meta.RemoveStatusCondition(&newSvc.Status.Conditions, ovnLbSvcReadyCondition)
		if _, err = services.UpdateStatus(ctx, newSvc, metav1.UpdateOptions{}); err != nil {
			return err
		}
	}
	c.releaseServiceAddresses(networks, rel, moving)
	return nil
}

// A legacy grant does not record its router. An address and router can
// change together, so retire this UID's old external listeners everywhere
// before releasing the IP, even if a peer is staying. Only a departed UID
// can also lose its ClusterIP. On the last shared release check for peers
// that disappeared before either deletion was processed.
func (c *Controller) releaseStaleServiceRecords(ctx context.Context, rel *ovnLbSvcRelease, deleted bool, remaining []*corev1.Service) error {
	if !deleted && len(rel.addresses) == 0 {
		return nil
	}
	rows, err := c.OVNNbClient.ListLoadBalancers(c.isEngineLoadBalancer)
	if err != nil {
		return err
	}
	// A peer may survive on one address while another is being freed.
	shared := set.New[string]()
	for _, svc := range remaining {
		assigned, _ := serviceAssignment(svc)
		for _, ip := range assigned {
			shared.Insert(canonicalIP(ip))
		}
	}
	for i := range rows {
		for socket, owners := range ovs.LoadBalancerVipOwners(&rows[i]) {
			ip, _, err := net.SplitHostPort(socket)
			withdrawing := err == nil && containsServiceIP(rel.addresses, ip)
			for _, peer := range owners {
				if peer.Owner == rel.key && peer.UID == string(rel.uid) {
					if !deleted && !withdrawing {
						continue
					}
				} else {
					if !withdrawing || shared.Has(canonicalIP(ip)) {
						continue
					}
					namespace, name, err := cache.SplitMetaNamespaceKey(peer.Owner)
					if err != nil || namespace == "" || name == "" {
						continue
					}
					live, err := c.config.KubeClient.CoreV1().Services(namespace).Get(ctx, name, metav1.GetOptions{})
					if err != nil && !k8serrors.IsNotFound(err) {
						return err
					}
					if err == nil && string(live.UID) == peer.UID {
						continue
					}
				}
				if _, err = c.OVNNbClient.LoadBalancerReleaseVip(rows[i].Name, socket, peer.Owner, peer.UID); err != nil && !k8serrors.IsNotFound(err) {
					return err
				}
			}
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

func (c *Controller) remainingOvnLbSvcClaimants(ctx context.Context, rel *ovnLbSvcRelease) ([]*corev1.Service, error) {
	if len(rel.addresses) == 0 {
		return nil, nil
	}
	// A borrower may already be serving before its grant reaches the
	// informer. A missing ingress or a class change stops new writes, but
	// the UID-bound assignment remains reserved until OVN withdrawal.
	services, err := c.config.KubeClient.CoreV1().Services(metav1.NamespaceAll).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	var remaining []*corev1.Service
	for i := range services.Items {
		cand := &services.Items[i]
		if !isOvnLbSvc(cand, c.config.DefaultLoadBalancerClass) && meta.FindStatusCondition(cand.Status.Conditions, ovnLbSvcAllocatedCondition) == nil {
			continue
		}
		if serviceOwnerOf(cand) == rel.serviceOwner {
			continue
		}
		assigned, _ := serviceAssignment(cand)
		if intersects(rel.addresses, assigned) {
			remaining = append(remaining, cand)
		}
	}
	slices.SortFunc(remaining, func(a, b *corev1.Service) int {
		return strings.Compare(serviceOwnerOf(a).key, serviceOwnerOf(b).key)
	})
	return remaining, nil
}
