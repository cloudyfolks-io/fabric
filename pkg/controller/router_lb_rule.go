package controller

import (
	"context"
	"fmt"
	"maps"
	"net"
	"slices"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"
	"k8s.io/utils/set"

	"github.com/ovn-kubernetes/libovsdb/ovsdb"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"

	"github.com/cloudyfolks-io/fabric/pkg/ovs"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

type RouterLBRuleInfo struct {
	Name       string
	Namespace  string
	OvnEip     string
	Vpc        string
	Ports      []int32
	IsRecreate bool
}

func generateRlrSvcName(name string) string {
	return "rlr-" + name
}

func newRouterLBRuleInfo(rlr *fabricv1.RouterLBRule) *RouterLBRuleInfo {
	namespace := rlr.Spec.Namespace
	if namespace == "" {
		namespace = metav1.NamespaceDefault
	}

	ports := make([]int32, 0, len(rlr.Spec.Ports))
	for _, p := range rlr.Spec.Ports {
		ports = append(ports, p.Port)
	}

	return &RouterLBRuleInfo{
		Name:      rlr.Name,
		Namespace: namespace,
		OvnEip:    rlr.Spec.OvnEip,
		Vpc:       rlr.Spec.Vpc,
		Ports:     ports,
	}
}

func (c *Controller) requeueRouterLBRulesForEip(eipName string, isRecreate bool) {
	if !c.config.EnableLb {
		return
	}
	rlrs, err := c.routerLBRuleLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("failed to list RouterLBRules for EIP %s: %v", eipName, err)
		return
	}
	for _, rlr := range rlrs {
		if rlr.Spec.OvnEip != eipName {
			continue
		}
		klog.Infof("re-queuing RouterLBRule %s due to EIP %s change", rlr.Name, eipName)
		if isRecreate {
			info := newRouterLBRuleInfo(rlr)
			info.IsRecreate = true
			c.updateRouterLBRuleQueue.Add(info)
		} else {
			c.addRouterLBRuleQueue.Add(rlr.Name)
		}
	}
}

func (c *Controller) enqueueAddRouterLBRule(obj any) {
	key := cache.MetaObjectToName(obj.(*fabricv1.RouterLBRule)).String()
	klog.Infof("enqueue add RouterLBRule %s", key)
	c.addRouterLBRuleQueue.Add(key)
}

func (c *Controller) enqueueUpdateRouterLBRule(oldObj, newObj any) {
	var (
		oldRlr = oldObj.(*fabricv1.RouterLBRule)
		newRlr = newObj.(*fabricv1.RouterLBRule)
		info   = newRouterLBRuleInfo(oldRlr)
	)

	if oldRlr.ResourceVersion == newRlr.ResourceVersion {
		return
	}

	if oldRlr.Spec.OvnEip != newRlr.Spec.OvnEip ||
		oldRlr.Spec.Vpc != newRlr.Spec.Vpc ||
		oldRlr.Spec.Namespace != newRlr.Spec.Namespace {
		info.IsRecreate = true
	}

	c.updateRouterLBRuleQueue.Add(info)
}

func (c *Controller) enqueueDeleteRouterLBRule(obj any) {
	var rlr *fabricv1.RouterLBRule
	switch t := obj.(type) {
	case *fabricv1.RouterLBRule:
		rlr = t
	case cache.DeletedFinalStateUnknown:
		r, ok := t.Obj.(*fabricv1.RouterLBRule)
		if !ok {
			klog.Warningf("unexpected object type: %T", t.Obj)
			return
		}
		rlr = r
	default:
		klog.Warningf("unexpected type: %T", obj)
		return
	}

	klog.Infof("enqueue del RouterLBRule %s", rlr.Name)
	c.delRouterLBRuleQueue.Add(newRouterLBRuleInfo(rlr))
}

// checkEipPortConflict rejects a port that a RouterLBRule, or an OvnDnatRule of the same protocol,
// already uses on the EIP. dnat is the OvnDnatRule being checked, nil for any other user.
func (c *Controller) checkEipPortConflict(eipName, portStr, protocol, excludeRlr string, dnat *fabricv1.OvnDnatRule) error {
	portStr = canonicalPort(portStr)

	rlrs, err := c.routerLBRuleLister.List(labels.Everything())
	if err != nil {
		return err
	}
	for _, r := range rlrs {
		if r.Name == excludeRlr || r.Spec.OvnEip != eipName {
			continue
		}
		for _, p := range r.Spec.Ports {
			if strconv.Itoa(int(p.Port)) == portStr {
				return fmt.Errorf("eip %s port %s already used by RouterLBRule %s", eipName, portStr, r.Name)
			}
		}
	}

	dnats, err := c.ovnDnatRulesLister.List(labels.Everything())
	if err != nil {
		return err
	}
	for _, d := range dnats {
		if d.Spec.OvnEip != eipName || canonicalPort(d.Spec.ExternalPort) != portStr ||
			!strings.EqualFold(portProtocol(d.Spec.Protocol), portProtocol(protocol)) {
			continue
		}
		if ovnDnatHoldsPort(d, dnat) {
			return fmt.Errorf("eip %s port %s/%s already used by OvnDnatRule %s", eipName, portStr, portProtocol(protocol), d.Name)
		}
	}
	return nil
}

func canonicalPort(port string) string {
	value, err := strconv.Atoi(port)
	if err != nil {
		return port
	}
	return strconv.Itoa(value)
}

func portProtocol(protocol string) string {
	if protocol == "" {
		return "tcp"
	}
	return strings.ToLower(protocol)
}

// ovnDnatHoldsPort reports whether other takes precedence over current for their EIP port. A
// ready rule holds it. Otherwise one that is partly programmed goes first, then the older one, then
// the lower name, so that exactly one is rejected. current is nil when the contender is not an
// OvnDnatRule.
func ovnDnatHoldsPort(other, current *fabricv1.OvnDnatRule) bool {
	if current != nil && other.Name == current.Name {
		return false
	}
	if other.Status.Ready {
		return true
	}
	started := other.Status.V4Eip != "" || other.Status.V6Eip != ""
	if current == nil {
		return started
	}
	if current.Status.Ready {
		return false
	}
	if currentStarted := current.Status.V4Eip != "" || current.Status.V6Eip != ""; started != currentStarted {
		return started
	}
	if !started && (!other.DeletionTimestamp.IsZero() || !ovnDnatSpecComplete(other)) {
		return false
	}
	if !other.CreationTimestamp.Equal(&current.CreationTimestamp) {
		return other.CreationTimestamp.Before(&current.CreationTimestamp)
	}
	return other.Name < current.Name
}

// ovnDnatSpecComplete reports whether the spec has all that programming the rule needs.
func ovnDnatSpecComplete(dnat *fabricv1.OvnDnatRule) bool {
	spec := dnat.Spec
	return spec.Protocol != "" && spec.InternalPort != "" &&
		(spec.IPName != "" || (spec.Vpc != "" && (spec.V4Ip != "" || spec.V6Ip != "")))
}

func backendSubnetGateway(subnets []*fabricv1.Subnet, backendIPs []string) string {
	if len(backendIPs) == 0 {
		return ""
	}
	for _, subnet := range subnets {
		if subnet.Spec.Gateway == "" {
			continue
		}
		holdsAll := true
		for _, ip := range backendIPs {
			if !util.CIDRContainIP(subnet.Spec.CIDRBlock, ip) {
				holdsAll = false
				break
			}
		}
		if holdsAll {
			return subnet.Spec.Gateway
		}
	}
	return ""
}

func (c *Controller) vpcSubnets(vpc *fabricv1.Vpc) []*fabricv1.Subnet {
	subnets := make([]*fabricv1.Subnet, 0, len(vpc.Status.Subnets))
	for _, name := range vpc.Status.Subnets {
		subnet, err := c.subnetsLister.Get(name)
		if err != nil {
			klog.Warningf("failed to get subnet %s of VPC %s: %v", name, vpc.Name, err)
			continue
		}
		subnets = append(subnets, subnet)
	}
	return subnets
}

func vpcLoadBalancerNames(vpc *fabricv1.Vpc) []string {
	names := make([]string, 0, 6)
	for _, lb := range []string{
		vpc.Status.TCPLoadBalancer, vpc.Status.TCPSessionLoadBalancer,
		vpc.Status.UDPLoadBalancer, vpc.Status.UDPSessionLoadBalancer,
		vpc.Status.SctpLoadBalancer, vpc.Status.SctpSessionLoadBalancer,
	} {
		if lb != "" {
			names = append(names, lb)
		}
	}
	return names
}

func (c *Controller) setVpcLBHairpinSNATIP(vpc *fabricv1.Vpc, lbNames []string) error {
	subnets := c.vpcSubnets(vpc)
	for _, lbName := range lbNames {
		lb, err := c.OVNNbClient.GetLoadBalancer(lbName, true)
		if err != nil {
			klog.Errorf("failed to get LB %s: %v", lbName, err)
			return err
		}
		if lb == nil {
			continue
		}

		backendIPs := set.New[string]()
		for _, backends := range lb.Vips {
			for backend := range strings.SplitSeq(backends, ",") {
				if host, _, e := net.SplitHostPort(strings.TrimSpace(backend)); e == nil {
					backendIPs.Insert(host)
				}
			}
		}

		gateway := backendSubnetGateway(subnets, backendIPs.SortedList())
		if err = c.OVNNbClient.SetLoadBalancerHairpinSNATIP(lbName, gateway); err != nil {
			klog.Errorf("failed to set hairpin snat ip of LB %s: %v", lbName, err)
			return err
		}
	}
	return nil
}

func (c *Controller) attachVpcLBsToRouter(vpcName string) error {
	vpc, err := c.vpcsLister.Get(vpcName)
	if err != nil {
		klog.Errorf("failed to get VPC %s: %v", vpcName, err)
		return err
	}

	nonEmptyVpcLBs := vpcLoadBalancerNames(vpc)
	if len(nonEmptyVpcLBs) > 0 {
		if err = c.OVNNbClient.LogicalRouterUpdateLoadBalancers(vpcName, ovsdb.MutateOperationInsert, nonEmptyVpcLBs...); err != nil {
			klog.Errorf("failed to attach LBs to router %s: %v", vpcName, err)
			return err
		}
		if err = c.setVpcLBHairpinSNATIP(vpc, nonEmptyVpcLBs); err != nil {
			klog.Error(err)
			return err
		}
	}
	return nil
}

// releaseServiceFrontends withdraws one Service from the given frontends. With
// lbNames it looks at those rows only; without, at every row that carries a
// record of this Service for one of the frontends. Nothing is deleted by
// address and port alone: rows of other protocols, other VPCs or other users
// hold no record of this Service and stay as they are.
func (c *Controller) releaseServiceFrontends(lbNames set.Set[string], vips []string, owner string, uid types.UID) error {
	if len(vips) == 0 || owner == "" || uid == "" {
		return nil
	}

	if lbNames == nil {
		lbs, err := c.OVNNbClient.ListLoadBalancers(func(lb *ovnnb.LoadBalancer) bool {
			owners := ovs.LoadBalancerVipOwners(lb)
			return slices.ContainsFunc(vips, func(vip string) bool {
				return slices.ContainsFunc(owners[vip], func(recorded ovs.LoadBalancerVipOwner) bool {
					return recorded.Owner == owner && recorded.UID == string(uid)
				})
			})
		})
		if err != nil && !k8serrors.IsNotFound(err) {
			klog.Errorf("failed to list LBs used by %s: %v", owner, err)
			return err
		}
		lbNames = set.New[string]()
		for _, lb := range lbs {
			lbNames.Insert(lb.Name)
		}
	}

	for _, lbName := range lbNames.SortedList() {
		for _, vip := range vips {
			if _, err := c.OVNNbClient.LoadBalancerReleaseVip(lbName, vip, owner, string(uid)); err != nil && !k8serrors.IsNotFound(err) {
				klog.Errorf("failed to release vip %s on LB %s for %s: %v", vip, lbName, owner, err)
				return err
			}
		}
	}
	return nil
}

func (c *Controller) handleAddOrUpdateRouterLBRule(key string) error {
	klog.V(3).Infof("handleAddOrUpdateRouterLBRule %s", key)

	rlr, err := c.routerLBRuleLister.Get(key)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		klog.Error(err)
		return err
	}

	if rlr.Spec.OvnEip == "" {
		klog.Warningf("RouterLBRule %s has empty OvnEip, skipping", key)
		return nil
	}
	if rlr.Spec.Vpc == "" {
		err = fmt.Errorf("RouterLBRule %s has empty Vpc", key)
		klog.Error(err)
		return err
	}
	if len(rlr.Spec.Ports) == 0 {
		err = fmt.Errorf("RouterLBRule %s has no ports", key)
		klog.Error(err)
		return err
	}

	eip, err := c.GetOvnEip(rlr.Spec.OvnEip)
	if err != nil {
		klog.Errorf("failed to get OvnEip %s for RouterLBRule %s: %v", rlr.Spec.OvnEip, key, err)
		return err
	}
	if eip.Spec.Type == util.OvnEipTypeLSP {
		err = fmt.Errorf("RouterLBRule %s cannot use LSP-type EIP %s", key, eip.Name)
		klog.Error(err)
		return err
	}

	v4Ip := eip.Status.V4Ip
	v6Ip := eip.Status.V6Ip
	if v4Ip == "" && v6Ip == "" {
		err = fmt.Errorf("RouterLBRule %s: EIP %s has no IP", key, eip.Name)
		klog.Error(err)
		return err
	}
	if eip.Spec.ExternalSubnet == "" {
		err = fmt.Errorf("RouterLBRule %s: EIP %s has no external subnet", key, eip.Name)
		klog.Error(err)
		return err
	}
	if msg := c.checkEipAnnouncePath(eip, rlr.Spec.Vpc); msg != "" {
		err = fmt.Errorf("RouterLBRule %s: %s", key, msg)
		klog.Error(err)
		return err
	}

	vipParts := make([]string, 0, 2)
	if v4Ip != "" {
		vipParts = append(vipParts, v4Ip)
	}
	if v6Ip != "" {
		vipParts = append(vipParts, v6Ip)
	}
	vip := strings.Join(vipParts, ",")

	namespace := rlr.Spec.Namespace
	if namespace == "" {
		namespace = metav1.NamespaceDefault
	}

	for _, port := range rlr.Spec.Ports {
		if err = c.checkEipPortConflict(rlr.Spec.OvnEip, strconv.Itoa(int(port.Port)), port.Protocol, rlr.Name, nil); err != nil {
			klog.Errorf("RouterLBRule %s port conflict: %v", key, err)
			return err
		}
	}

	svcName := generateRlrSvcName(rlr.Name)

	var (
		oldSvc          *corev1.Service
		oldEps          *corev1.Endpoints
		needToCreateSvc bool
		needToCreateEps bool
	)

	if oldSvc, err = c.servicesLister.Services(namespace).Get(svcName); err != nil {
		if k8serrors.IsNotFound(err) {
			needToCreateSvc = true
			needToCreateEps = true
		} else {
			klog.Errorf("failed to get service %s: %v", svcName, err)
			return err
		}
	}

	if oldEps, err = c.config.KubeClient.CoreV1().Endpoints(namespace).Get(context.Background(), svcName, metav1.GetOptions{}); err != nil {
		if k8serrors.IsNotFound(err) {
			needToCreateEps = true
		} else {
			klog.Errorf("failed to get endpoints %s: %v", svcName, err)
			return err
		}
	}

	rlrCopy := rlr.DeepCopy()
	if len(rlrCopy.Spec.Endpoints) > 0 {
		eps := generateRlrEndpoints(rlrCopy, oldEps, svcName, namespace)
		if needToCreateEps {
			if _, err = c.config.KubeClient.CoreV1().Endpoints(namespace).Create(context.Background(), eps, metav1.CreateOptions{}); err != nil {
				klog.Errorf("failed to create endpoints %s: %v", svcName, err)
				return err
			}
		} else {
			if _, err = c.config.KubeClient.CoreV1().Endpoints(namespace).Update(context.Background(), eps, metav1.UpdateOptions{}); err != nil {
				klog.Errorf("failed to update endpoints %s: %v", svcName, err)
				return err
			}
		}
		rlrCopy.Spec.Selector = nil
	}

	svc := generateRlrHeadlessService(rlrCopy, oldSvc, svcName, namespace, vip)
	if needToCreateSvc {
		if _, err = c.config.KubeClient.CoreV1().Services(namespace).Create(context.Background(), svc, metav1.CreateOptions{}); err != nil {
			klog.Errorf("failed to create service %s: %v", svcName, err)
			return err
		}
	} else {
		if _, err = c.config.KubeClient.CoreV1().Services(namespace).Update(context.Background(), svc, metav1.UpdateOptions{}); err != nil {
			klog.Errorf("failed to update service %s: %v", svcName, err)
			return err
		}
	}

	if err = c.attachVpcLBsToRouter(rlr.Spec.Vpc); err != nil {
		klog.Error(err)
		return err
	}

	newRlr := rlr.DeepCopy()
	newRlr.Status.Service = fmt.Sprintf("%s/%s", namespace, svcName)

	formatPorts := ""
	for _, port := range newRlr.Spec.Ports {
		protocol := port.Protocol
		if protocol == "" {
			protocol = "TCP"
		}
		formatPorts = fmt.Sprintf("%s,%d/%s", formatPorts, port.Port, protocol)
	}
	newRlr.Status.Ports = strings.TrimPrefix(formatPorts, ",")

	if _, err = c.config.FabricClient.FabricV1().RouterLBRules().UpdateStatus(context.Background(), newRlr, metav1.UpdateOptions{}); err != nil {
		err = fmt.Errorf("failed to update RouterLBRule status: %w", err)
		klog.Error(err)
		return err
	}
	return nil
}

func (c *Controller) handleDelRouterLBRule(info *RouterLBRuleInfo) error {
	klog.V(3).Infof("handleDelRouterLBRule %s", info.Name)

	svcName := generateRlrSvcName(info.Name)

	var (
		vips     []string
		ownerUID types.UID
	)
	vpcForRlr := ""
	if svc, e := c.servicesLister.Services(info.Namespace).Get(svcName); e == nil {
		ownerUID = svc.UID
		if vipAnnotation := svc.Annotations[util.RouterLBRuleVipsAnnotation]; vipAnnotation != "" {
			for ip := range strings.SplitSeq(vipAnnotation, ",") {
				ip = strings.TrimSpace(ip)
				if ip == "" {
					continue
				}
				for _, port := range info.Ports {
					vips = append(vips, util.JoinHostPort(ip, port))
				}
			}
		}
		if vpcForRlr = svc.Annotations[util.VpcAnnotation]; vpcForRlr == "" {
			vpcForRlr = svc.Annotations[util.LogicalRouterAnnotation]
		}
	} else if !k8serrors.IsNotFound(e) {
		klog.Warningf("failed to get service %s for cleanup enrichment: %v", svcName, e)
	}

	var vpcLBNames set.Set[string]
	if vpcForRlr != "" {
		vpc, e := c.vpcsLister.Get(vpcForRlr)
		switch {
		case e == nil:
			vpcLBNames = set.New(
				vpc.Status.TCPLoadBalancer, vpc.Status.UDPLoadBalancer,
				vpc.Status.SctpLoadBalancer, vpc.Status.TCPSessionLoadBalancer,
				vpc.Status.UDPSessionLoadBalancer, vpc.Status.SctpSessionLoadBalancer,
			)
			vpcLBNames.Delete("")
		case k8serrors.IsNotFound(e):
			klog.Warningf("VPC %s not found for RLR %s, falling back to unscoped deletion", vpcForRlr, info.Name)
		default:
			klog.Errorf("failed to get VPC %s for RLR %s: %v", vpcForRlr, info.Name, e)
			return e
		}
	}

	if vpcForRlr != "" && vpcLBNames != nil {
		remaining, err := c.routerLBRuleLister.List(labels.Everything())
		if err != nil {
			klog.Errorf("failed to list RouterLBRules: %v", err)
			return err
		}
		if !slices.ContainsFunc(remaining, func(r *fabricv1.RouterLBRule) bool {
			return r.Spec.Vpc == vpcForRlr && r.Name != info.Name
		}) && !c.hasOvnLbSvcInVpc(vpcForRlr, "") {
			lbs := vpcLBNames.UnsortedList()
			if err = c.OVNNbClient.LogicalRouterUpdateLoadBalancers(vpcForRlr, ovsdb.MutateOperationDelete, lbs...); err != nil {
				klog.Errorf("failed to detach LBs from router %s: %v", vpcForRlr, err)
				return err
			}
			for _, lbName := range lbs {
				if err = c.OVNNbClient.SetLoadBalancerHairpinSNATIP(lbName, ""); err != nil {
					klog.Errorf("failed to clear hairpin snat ip of LB %s: %v", lbName, err)
					return err
				}
			}
			klog.Infof("detached LBs from router %s after last RouterLBRule %s deleted", vpcForRlr, info.Name)
		}
	}

	// Without the generated Service there is no owner to release for. Its own
	// deletion event releases whatever it recorded.
	if err := c.releaseServiceFrontends(vpcLBNames, vips, info.Namespace+"/"+svcName, ownerUID); err != nil {
		klog.Errorf("failed to release LB vips for RLR %s: %v", info.Name, err)
		return err
	}

	if err := c.config.KubeClient.CoreV1().Services(info.Namespace).Delete(context.Background(), svcName, metav1.DeleteOptions{}); err != nil {
		if !k8serrors.IsNotFound(err) {
			klog.Errorf("failed to delete service %s: %v", svcName, err)
			return err
		}
	}

	return nil
}

func (c *Controller) handleUpdateRouterLBRule(info *RouterLBRuleInfo) error {
	klog.V(3).Infof("handleUpdateRouterLBRule %s", info.Name)
	if info.IsRecreate {
		if err := c.handleDelRouterLBRule(info); err != nil {
			klog.Errorf("failed to delete RouterLBRule %s during update: %v", info.Name, err)
			return err
		}
	}
	if err := c.handleAddOrUpdateRouterLBRule(info.Name); err != nil {
		klog.Errorf("failed to add/update RouterLBRule %s: %v", info.Name, err)
		return err
	}
	return nil
}

func generateRlrHeadlessService(rlr *fabricv1.RouterLBRule, oldSvc *corev1.Service, svcName, namespace, vip string) *corev1.Service {
	selectors := make(map[string]string)
	for _, s := range rlr.Spec.Selector {
		kv := strings.Split(strings.TrimSpace(s), ":")
		if len(kv) != 2 {
			continue
		}
		selectors[strings.TrimSpace(kv[0])] = strings.TrimSpace(kv[1])
	}

	var ports []corev1.ServicePort
	for _, port := range rlr.Spec.Ports {
		ports = append(ports, corev1.ServicePort{
			Name:     port.Name,
			Protocol: corev1.Protocol(port.Protocol),
			Port:     port.Port,
			TargetPort: intstr.IntOrString{
				Type:   intstr.Int,
				IntVal: port.TargetPort,
			},
		})
	}

	families, policy := getIPFamilies(vip)

	annotations := map[string]string{
		util.RouterLBRuleVipsAnnotation: vip,
		util.LogicalRouterAnnotation:    rlr.Spec.Vpc,
	}
	if rlr.Annotations != nil {
		if hc := rlr.Annotations[util.ServiceHealthCheck]; hc != "" {
			annotations[util.ServiceHealthCheck] = hc
		}
	}

	var svc *corev1.Service
	if oldSvc != nil {
		svc = oldSvc.DeepCopy()
		if svc.Annotations == nil {
			svc.Annotations = map[string]string{}
		}
		if _, configured := annotations[util.ServiceHealthCheck]; !configured {
			delete(svc.Annotations, util.ServiceHealthCheck)
		}
		maps.Copy(svc.Annotations, annotations)
		svc.Spec.Ports = ports
		svc.Spec.Selector = selectors
		svc.Spec.SessionAffinity = corev1.ServiceAffinity(rlr.Spec.SessionAffinity)
		svc.Spec.IPFamilies = families
		svc.Spec.IPFamilyPolicy = &policy
	} else {
		svc = &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{
				Name:        svcName,
				Namespace:   namespace,
				Annotations: annotations,
			},
			Spec: corev1.ServiceSpec{
				Ports:           ports,
				Selector:        selectors,
				ClusterIP:       corev1.ClusterIPNone,
				Type:            corev1.ServiceTypeClusterIP,
				SessionAffinity: corev1.ServiceAffinity(rlr.Spec.SessionAffinity),
				IPFamilies:      families,
				IPFamilyPolicy:  &policy,
			},
		}
	}
	return svc
}

func generateRlrEndpoints(rlr *fabricv1.RouterLBRule, oldEps *corev1.Endpoints, svcName, namespace string) *corev1.Endpoints {
	var ports []corev1.EndpointPort
	for _, port := range rlr.Spec.Ports {
		ports = append(ports, corev1.EndpointPort{
			Name:     port.Name,
			Protocol: corev1.Protocol(port.Protocol),
			Port:     port.TargetPort,
		})
	}

	var addrs []corev1.EndpointAddress
	for _, endpoint := range rlr.Spec.Endpoints {
		addrs = append(addrs, corev1.EndpointAddress{
			IP: endpoint,
			TargetRef: &corev1.ObjectReference{
				Namespace: namespace,
			},
		})
	}

	subsets := []corev1.EndpointSubset{{Addresses: addrs, Ports: ports}}

	if oldEps != nil {
		eps := oldEps.DeepCopy()
		eps.Name = svcName
		eps.Namespace = namespace
		eps.Subsets = subsets
		return eps
	}
	return &corev1.Endpoints{
		ObjectMeta: metav1.ObjectMeta{
			Name:      svcName,
			Namespace: namespace,
		},
		Subsets: subsets,
	}
}
