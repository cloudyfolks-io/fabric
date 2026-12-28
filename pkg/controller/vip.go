package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/ovs"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

func (c *Controller) enqueueAddVirtualIP(obj any) {
	vip := obj.(*fabricv1.Vip)
	key := cache.MetaObjectToName(vip).String()
	if !vip.DeletionTimestamp.IsZero() {
		klog.Infof("resume cleanup for vip %s", key)
		c.updateVirtualIPQueue.Add(key)
		return
	}
	klog.Infof("enqueue add vip %s", key)
	c.addVirtualIPQueue.Add(key)
}

func (c *Controller) enqueueUpdateVirtualIP(oldObj, newObj any) {
	oldVip := oldObj.(*fabricv1.Vip)
	newVip := newObj.(*fabricv1.Vip)
	key := cache.MetaObjectToName(newVip).String()
	if !newVip.DeletionTimestamp.IsZero() ||
		(newVip.Spec.Type == util.SwitchLBRuleVip &&
			(oldVip.Status.V4ip != newVip.Status.V4ip || oldVip.Status.V6ip != newVip.Status.V6ip)) ||
		oldVip.Spec.MacAddress != newVip.Spec.MacAddress ||
		oldVip.Spec.V4ip != newVip.Spec.V4ip ||
		oldVip.Spec.V6ip != newVip.Spec.V6ip {
		klog.Infof("enqueue update vip %s", key)
		c.updateVirtualIPQueue.Add(key)
	}
	// the virtual ports are made from the status
	if !slices.Equal(oldVip.Spec.Selector, newVip.Spec.Selector) ||
		oldVip.Status.Mac != newVip.Status.Mac ||
		oldVip.Status.V4ip != newVip.Status.V4ip ||
		oldVip.Status.V6ip != newVip.Status.V6ip {
		klog.Infof("enqueue update virtual parents for %s", key)
		c.updateVirtualParentsQueue.Add(key)
	}
}

func (c *Controller) enqueueDelVirtualIP(obj any) {
	var vip *fabricv1.Vip
	switch t := obj.(type) {
	case *fabricv1.Vip:
		vip = t
	case cache.DeletedFinalStateUnknown:
		v, ok := t.Obj.(*fabricv1.Vip)
		if !ok {
			klog.Warningf("unexpected object type: %T", t.Obj)
			return
		}
		vip = v
	default:
		klog.Warningf("unexpected type: %T", obj)
		return
	}

	key := cache.MetaObjectToName(vip).String()
	klog.Infof("enqueue del vip %s", key)
	c.delVirtualIPQueue.Add(vip)
}

func (c *Controller) handleAddVirtualIP(key string) error {
	cachedVip, err := c.virtualIpsLister.Get(key)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		klog.Error(err)
		return err
	}
	if isManagedProbeVIP(cachedVip) && cachedVip.Status.Mac == "" {
		// Collection can start before allocation. Do not rely on the informer snapshot.
		c.subnetKeyMutex.LockKey(key)
		defer func() { _ = c.subnetKeyMutex.UnlockKey(key) }()
		cachedVip, err = c.liveProbeVIP(cachedVip)
		if err != nil || cachedVip == nil || !cachedVip.DeletionTimestamp.IsZero() {
			return err
		}
		cachedVip, err = c.ensureProbeVIPFinalizer(cachedVip)
		if err != nil {
			return err
		}
	}
	if handoffPolicy().switchReserved(cachedVip.Spec.Subnet) {
		return fmt.Errorf("VIP %s cannot attach to handoff switch %s", key, cachedVip.Spec.Subnet)
	}
	if cachedVip.Status.Mac != "" {
		// converge the virtual ports of existing Vips after a restart
		if cachedVip.Spec.Type == "" {
			c.updateVirtualParentsQueue.Add(key)
		}
		if cachedVip.Spec.Type == util.SwitchLBRuleVip {
			_, err := c.reconcileSwitchLBVipPort(cachedVip)
			return err
		}
		return nil
	}
	klog.V(3).Infof("handle add vip %s", key)

	vip := cachedVip.DeepCopy()
	var sourceV4Ip, sourceV6Ip, v4ip, v6ip, mac, subnetName string
	subnetName = vip.Spec.Subnet
	if subnetName == "" {
		return fmt.Errorf("failed to create vip '%s', subnet should be set", key)
	}
	subnet, err := c.subnetsLister.Get(subnetName)
	if err != nil {
		klog.Errorf("failed to get subnet %s: %v", subnetName, err)
		return err
	}
	portName := ovs.PodNameToPortName(vip.Name, vip.Spec.Namespace, subnet.Spec.Provider)
	sourceV4Ip = vip.Spec.V4ip
	sourceV6Ip = vip.Spec.V6ip

	if util.ContainsUppercase(vip.Spec.V6ip) {
		err := fmt.Errorf("vip %s v6 ip address %s can not contain upper case", vip.Name, vip.Spec.V6ip)
		klog.Error(err)
		return err
	}
	var macPointer *string
	ipStr := util.GetStringIP(sourceV4Ip, sourceV6Ip)
	if ipStr != "" || vip.Spec.MacAddress != "" {
		if vip.Spec.MacAddress != "" {
			macPointer = &vip.Spec.MacAddress
		}
		v4ip, v6ip, mac, err = c.acquireStaticIPAddress(subnet.Name, vip.Name, portName, ipStr, macPointer)
	} else {
		v4ip, v6ip, mac, err = c.acquireIPAddress(subnet.Name, vip.Name, portName)
	}
	if err != nil {
		klog.Error(err)
		return err
	}
	if vip.Spec.Type == util.SwitchLBRuleVip {
		// Only the router port may own its MAC. A VIF with that same MAC
		// makes OVN's L2 lookup nondeterministically blackhole gateway traffic.
		// Install the proxy before publishing Ready, including newly allocated
		// addresses which the informer has not observed yet.
		// Report the MAC that actually answers ARP/ND, not the internal
		// IPAM reservation's unique MAC. Do not assign it to a VIF.
		mac, err = c.reconcileSwitchLBVipPort(vip, v4ip, v6ip)
		if err != nil {
			return err
		}
	}

	if vip.Spec.Type == util.KubeHostVMVip {
		klog.Infof("create lsp for host network pod vm nic ip %s", vip.Name)
		ipStr := util.GetStringIP(v4ip, v6ip)
		if err := c.OVNNbClient.CreateLogicalSwitchPort(subnet.Name, portName, ipStr, mac, vip.Name, vip.Spec.Namespace, false, "", "", false, nil, subnet.Spec.Vpc); err != nil {
			err = fmt.Errorf("failed to create lsp %s: %w", portName, err)
			klog.Error(err)
			return err
		}
	}
	if err = c.createOrUpdateVipCR(key, vip.Spec.Namespace, subnet.Name, v4ip, v6ip, mac); err != nil {
		klog.Errorf("failed to create or update vip '%s', %v", vip.Name, err)
		return err
	}
	if vip.Spec.Type == util.KubeHostVMVip {
		klog.Infof("created host network pod vm ip %s", key)
		return nil
	}
	// Only queued: the lister may not have the status yet, and a second worker must not create
	// the same port.
	c.updateVirtualParentsQueue.Add(key)

	c.updateSubnetStatusQueue.Add(subnetName)
	return nil
}

func (c *Controller) handleUpdateVirtualIP(key string) error {
	cachedVip, err := c.virtualIpsLister.Get(key)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		klog.Error(err)
		return err
	}
	vip := cachedVip.DeepCopy()

	if !vip.DeletionTimestamp.IsZero() {
		if isManagedProbeVIP(vip) {
			return c.handleDelProbeVIP(vip)
		}
		klog.Infof("handle deleting vip %s", vip.Name)

		if vip.Spec.Type != "" {
			subnet, err := c.subnetsLister.Get(vip.Spec.Subnet)
			if err != nil {
				klog.Errorf("failed to get subnet %s: %v", vip.Spec.Subnet, err)
				return err
			}
			portName := ovs.PodNameToPortName(vip.Name, vip.Spec.Namespace, subnet.Spec.Provider)
			klog.Infof("delete vip lsp %s", portName)
			if err := c.OVNNbClient.DeleteLogicalSwitchPort(portName); err != nil {
				err = fmt.Errorf("failed to delete lsp %s: %w", vip.Name, err)
				klog.Error(err)
				return err
			}
		}

		for _, name := range []string{vip.Name, virtualVipIPv6PortName(vip.Name)} {
			if err := c.OVNNbClient.DeleteLogicalSwitchPort(name); err != nil {
				klog.Errorf("delete virtual logical switch port %s from logical switch %s: %v", name, vip.Spec.Subnet, err)
				return err
			}
		}

		c.ipam.ReleaseAddressByPod(vip.Name, vip.Spec.Subnet)
		if vip.Spec.Type == util.SwitchLBRuleVip {
			if _, err := c.syncSwitchLBVipArpProxy(vip.Spec.Subnet); err != nil {
				return err
			}
		}

		if err = c.handleDelVipFinalizer(key); err != nil {
			klog.Errorf("failed to handle vip finalizer %v", err)
			return err
		}
		return nil
	}

	if util.ContainsUppercase(vip.Spec.V6ip) {
		err := fmt.Errorf("vip %s v6 ip address %s can not contain upper case", vip.Name, vip.Spec.V6ip)
		klog.Error(err)
		return err
	}

	if vip.Status.Mac != "" && vip.Status.Mac != vip.Spec.MacAddress {
		err = errors.New("not support change mac of vip")
		klog.Errorf("%v", err)
		return err
	}
	if vip.Status.V4ip != "" && vip.Status.V4ip != vip.Spec.V4ip {
		err = errors.New("not support change v4 ip of vip")
		klog.Errorf("%v", err)
		return err
	}
	if vip.Status.V6ip != "" && vip.Status.V6ip != vip.Spec.V6ip {
		err = errors.New("not support change v6 ip of vip")
		klog.Errorf("%v", err)
		return err
	}

	if vip.Status.Mac == "" {
		mac := vip.Spec.MacAddress
		if vip.Spec.Type == util.SwitchLBRuleVip {
			mac, err = c.reconcileSwitchLBVipPort(vip)
			if err != nil {
				return err
			}
		}
		if err = c.createOrUpdateVipCR(key, vip.Spec.Namespace, vip.Spec.Subnet,
			vip.Spec.V4ip, vip.Spec.V6ip, mac); err != nil {
			klog.Error(err)
			return err
		}
	}

	if err = c.handleAddOrUpdateVipFinalizer(key); err != nil {
		klog.Errorf("failed to handle vip finalizer %v", err)
		return err
	}
	if vip.Spec.Type == util.SwitchLBRuleVip {
		_, err := c.reconcileSwitchLBVipPort(vip)
		return err
	}
	return nil
}

func (c *Controller) handleDelVirtualIP(vip *fabricv1.Vip) error {
	klog.V(3).Infof("vip %s cleanup already done in update handler", vip.Name)

	if vip.Spec.Subnet != "" {
		if vip.Spec.Type == util.SwitchLBRuleVip {
			if _, err := c.syncSwitchLBVipArpProxy(vip.Spec.Subnet); err != nil {
				return err
			}
		}
		c.updateSubnetStatusQueue.Add(vip.Spec.Subnet)
	}

	return nil
}

func vipIPAMAllocation(vip *fabricv1.Vip) (string, string) {
	mac := vip.Status.Mac
	if vip.Spec.Type == util.SwitchLBRuleVip {
		// Old status may contain the gateway MAC. There is no VIF to restore;
		// reserve both address families without importing that conflicting MAC.
		mac = ""
	}
	return util.GetStringIP(vip.Status.V4ip, vip.Status.V6ip), mac
}

// switchLBVipProxyIPs preserves every active VIP in the home subnet, including
// both IP families, while excluding terminating and unrelated VIP objects.
func switchLBVipProxyIPs(vips []*fabricv1.Vip, subnet string, extraIPs ...string) []string {
	ips := slices.Clone(extraIPs)
	for _, vip := range vips {
		if vip.Spec.Subnet != subnet || vip.Spec.Type != util.SwitchLBRuleVip || !vip.DeletionTimestamp.IsZero() {
			continue
		}
		ips = append(ips, vip.Status.V4ip, vip.Status.V6ip)
	}
	ips = slices.DeleteFunc(ips, func(ip string) bool { return ip == "" })
	slices.Sort(ips)
	return slices.Compact(ips)
}

func (c *Controller) reconcileSwitchLBVipPort(vip *fabricv1.Vip, extraIPs ...string) (string, error) {
	subnet, err := c.subnetsLister.Get(vip.Spec.Subnet)
	if err != nil {
		return "", err
	}
	ips := append(slices.Clone(extraIPs), vip.Spec.V4ip, vip.Spec.V6ip, vip.Status.V4ip, vip.Status.V6ip)
	mac, err := c.syncSwitchLBVipArpProxy(subnet.Name, ips...)
	if err != nil {
		return "", err
	}
	// Remove the pre-fix VIF only after its responder has a replacement.
	return mac, c.OVNNbClient.DeleteLogicalSwitchPort(ovs.PodNameToPortName(vip.Name, vip.Spec.Namespace, subnet.Spec.Provider))
}

func (c *Controller) syncSwitchLBVipArpProxy(subnetName string, extraIPs ...string) (string, error) {
	if handoffPolicy().switchReserved(subnetName) {
		return "", fmt.Errorf("cannot announce a VIP on handoff switch %s", subnetName)
	}
	c.subnetKeyMutex.LockKey(subnetName)
	defer func() { _ = c.subnetKeyMutex.UnlockKey(subnetName) }()
	subnet, err := c.subnetsLister.Get(subnetName)
	if k8serrors.IsNotFound(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	vpc, err := c.vpcsLister.Get(subnet.Spec.Vpc)
	if err != nil {
		return "", err
	}
	vips, err := c.virtualIpsLister.List(labels.Everything())
	if err != nil {
		return "", err
	}
	ips := switchLBVipProxyIPs(vips, subnetName, extraIPs...)
	lspName := fmt.Sprintf("%s-%s", subnetName, vpc.Status.Router)
	mac := ""
	if len(ips) == 0 {
		exists, err := c.OVNNbClient.LogicalSwitchPortExists(lspName)
		if err != nil || !exists {
			return "", err
		}
	} else {
		lrpName := fmt.Sprintf("%s-%s", vpc.Status.Router, subnetName)
		lrp, err := c.OVNNbClient.GetLogicalRouterPort(lrpName, false)
		if err != nil {
			return "", err
		}
		if lrp == nil || lrp.MAC == "" {
			return "", fmt.Errorf("logical router port %s must have a MAC for VIP proxy", lrpName)
		}
		mac = lrp.MAC
	}
	return mac, c.OVNNbClient.SetLogicalSwitchPortArpProxyIPs(lspName, mac, ips)
}

func (c *Controller) handleUpdateVirtualParents(key string) error {
	cachedVip, err := c.virtualIpsLister.Get(key)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		klog.Error(err)
		return err
	}
	if handoffPolicy().switchReserved(cachedVip.Spec.Subnet) {
		return fmt.Errorf("VIP %s cannot attach to handoff switch %s", key, cachedVip.Spec.Subnet)
	}
	if cachedVip.Spec.Type == util.KubeHostVMVip {
		klog.Infof("created host network pod vm ip %s", key)
		return nil
	}

	// the delete handler removes the ports: they must not come back
	if !cachedVip.DeletionTimestamp.IsZero() {
		return nil
	}

	if (cachedVip.Status.V4ip == "" && cachedVip.Status.V6ip == "") || cachedVip.Spec.Namespace == "" {
		return nil
	}

	virtualPorts := virtualVipPorts(cachedVip)
	for _, port := range virtualPorts {
		if err = c.OVNNbClient.CreateVirtualLogicalSwitchPort(port.name, cachedVip.Spec.Subnet, port.ip); err != nil {
			klog.Errorf("create virtual port %s with vip %s on logical switch %s: %v", port.name, port.ip, cachedVip.Spec.Subnet, err)
			return err
		}
	}

	if cachedVip.Spec.Type == util.SwitchLBRuleVip {
		return nil
	}

	matchLabels := make(map[string]string)
	for _, v := range cachedVip.Spec.Selector {
		parts := strings.Split(strings.TrimSpace(v), ":")
		if len(parts) != 2 {
			continue
		}
		matchLabels[strings.TrimSpace(parts[0])] = strings.TrimSpace(parts[1])
	}
	selector, err := metav1.LabelSelectorAsSelector(&metav1.LabelSelector{MatchLabels: matchLabels})
	if err != nil {
		klog.Errorf("failed to convert label selector %v: %v", matchLabels, err)
		return err
	}
	pods, err := c.podsLister.Pods(cachedVip.Spec.Namespace).List(selector)
	if err != nil {
		klog.Errorf("failed to list pods that meet selector requirements, %v", err)
		return err
	}

	var virtualParents []string
	parentNodes := make(map[string]bool)
	for _, pod := range pods {
		if pod.Annotations == nil || !isPodAlive(pod) {
			continue
		}
		if aaps := strings.Split(pod.Annotations[util.AAPsAnnotation], ","); !slices.Contains(aaps, cachedVip.Name) {
			continue
		}
		podName := c.getNameByPod(pod)
		podNets, err := c.getPodFabricNets(pod)
		if err != nil {
			klog.Errorf("failed to get pod nets %v", err)
			return err
		}
		for _, podNet := range podNets {
			if !isOvnSubnet(podNet.Subnet) {
				continue
			}

			if podNet.Subnet.Name == cachedVip.Spec.Subnet {
				portName := ovs.PodNameToPortName(podName, pod.Namespace, podNet.ProviderName)
				virtualParents = append(virtualParents, portName)
				if pod.Spec.NodeName != "" {
					parentNodes[pod.Spec.NodeName] = true
				}
				key := cache.MetaObjectToName(pod).String()
				klog.Infof("enqueue update pod security for %s", key)
				c.updatePodSecurityQueue.Add(key)
				break
			}
		}
	}

	parents := strings.Join(virtualParents, ",")
	for _, port := range virtualPorts {
		if err = c.OVNNbClient.SetVirtualLogicalSwitchPortVirtualParents(port.name, parents); err != nil {
			klog.Errorf("set vip %s virtual parents %s: %v", port.name, parents, err)
			return err
		}
	}

	return c.syncVirtualVipPortGroups(cachedVip, virtualPorts, parentNodes)
}

type virtualVipPort struct {
	name string
	ip   string
}

func virtualVipIPv6PortName(vipName string) string {
	return "vip:" + vipName + ":ipv6"
}

// virtualVipPorts returns one virtual port per address, as OVN takes one virtual-ip per port. The
// first is named after the Vip, so only dual stack has a second port.
func virtualVipPorts(vip *fabricv1.Vip) []virtualVipPort {
	switch v4ip, v6ip := vip.Status.V4ip, vip.Status.V6ip; {
	case v4ip != "" && v6ip != "":
		return []virtualVipPort{{name: vip.Name, ip: v4ip}, {name: virtualVipIPv6PortName(vip.Name), ip: v6ip}}
	default:
		return []virtualVipPort{{name: vip.Name, ip: v4ip + v6ip}}
	}
}

// syncVirtualVipPortGroups puts the virtual ports in the port groups that the parents' nodes have
// for a distributed subnet, so that the policy routes of those nodes cover the VIP.
func (c *Controller) syncVirtualVipPortGroups(vip *fabricv1.Vip, virtualPorts []virtualVipPort, parentNodes map[string]bool) error {
	if vip.Status.Mac == "" {
		return nil
	}
	subnet, err := c.subnetsLister.Get(vip.Spec.Subnet)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("get subnet %s: %w", vip.Spec.Subnet, err)
	}
	if subnet.Spec.GatewayType != fabricv1.GWDistributedType || subnet.Spec.Vpc != c.config.ClusterRouter ||
		(subnet.Spec.Vlan != "" && !subnet.Spec.LogicalGateway) || subnet.Name == c.config.NodeSwitch {
		return nil
	}

	portGroups, err := c.OVNNbClient.ListPortGroups(map[string]string{"subnet": subnet.Name, "node": "", networkPolicyKey: ""})
	if err != nil {
		return fmt.Errorf("list port groups of subnet %s: %w", subnet.Name, err)
	}

	for _, port := range virtualPorts {
		if err = c.OVNNbClient.SetVirtualLogicalSwitchPortAddresses(port.name, vip.Status.Mac+" "+port.ip); err != nil {
			return err
		}
		var others []string
		for _, pg := range portGroups {
			if !parentNodes[pg.ExternalIDs["node"]] {
				others = append(others, pg.Name)
				continue
			}
			if err = c.OVNNbClient.PortGroupAddPorts(pg.Name, port.name); err != nil {
				return fmt.Errorf("add virtual port %s to port group %s: %w", port.name, pg.Name, err)
			}
		}
		if len(others) != 0 {
			if err = c.OVNNbClient.RemovePortFromPortGroups(port.name, others...); err != nil {
				return fmt.Errorf("remove virtual port %s from port groups: %w", port.name, err)
			}
		}
	}
	return nil
}

func (c *Controller) createOrUpdateVipCR(key, ns, subnet, v4ip, v6ip, mac string) error {
	vipCR, err := c.virtualIpsLister.Get(key)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			if _, err := c.config.FabricClient.FabricV1().Vips().Create(context.Background(), &fabricv1.Vip{
				ObjectMeta: metav1.ObjectMeta{
					Name:       key,
					Namespace:  ns,
					Finalizers: []string{util.FabricControllerFinalizer},
					Labels: map[string]string{
						util.SubnetNameLabel: subnet,
						util.IPReservedLabel: "",
					},
				},
				Spec: fabricv1.VipSpec{
					Namespace:  ns,
					Subnet:     subnet,
					V4ip:       v4ip,
					V6ip:       v6ip,
					MacAddress: mac,
				},
				Status: fabricv1.VipStatus{
					V4ip: v4ip,
					V6ip: v6ip,
					Mac:  mac,
				},
			}, metav1.CreateOptions{}); err != nil {
				err := fmt.Errorf("failed to create crd vip '%s', %w", key, err)
				klog.Error(err)
				return err
			}
		} else {
			err := fmt.Errorf("failed to get crd vip '%s', %w", key, err)
			klog.Error(err)
			return err
		}
	} else {
		vip := vipCR.DeepCopy()

		if vip.Labels == nil {
			vip.Labels = make(map[string]string)
		}
		vip.Labels[util.SubnetNameLabel] = subnet
		vip.Labels[util.IPReservedLabel] = ""

		if vip.Status.Mac == "" && mac != "" ||
			vip.Status.V4ip == "" && v4ip != "" ||
			vip.Status.V6ip == "" && v6ip != "" {
			vip.Spec.Namespace = ns
			vip.Spec.V4ip = v4ip
			vip.Spec.V6ip = v6ip
			vip.Spec.MacAddress = mac

			vip.Status.V4ip = v4ip
			vip.Status.V6ip = v6ip
			vip.Status.Mac = mac
			vip.Status.Type = vip.Spec.Type

			controllerutil.RemoveFinalizer(vip, util.DeprecatedFinalizerName)
			controllerutil.RemoveFinalizer(vip, util.LegacyControllerFinalizer)
			controllerutil.AddFinalizer(vip, util.FabricControllerFinalizer)

			if _, err := c.config.FabricClient.FabricV1().Vips().Update(context.Background(), vip, metav1.UpdateOptions{}); err != nil {
				err := fmt.Errorf("failed to update vip '%s', %w", key, err)
				klog.Error(err)
				return err
			}
		}
	}

	c.updateSubnetStatusQueue.AddAfter(subnet, 300*time.Millisecond)
	return nil
}

func (c *Controller) podReuseVip(vipName, portName string, keepVIP bool) error {
	oriVip, err := c.virtualIpsLister.Get(vipName)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		klog.Error(err)
		return err
	}
	vip := oriVip.DeepCopy()
	if vip.Labels == nil {
		vip.Labels = map[string]string{}
	}
	var op string

	if vip.Labels[util.IPReservedLabel] != "" {
		if keepVIP && vip.Labels[util.IPReservedLabel] == portName {
			return nil
		}
		return fmt.Errorf("vip '%s' is in use by pod %s", vip.Name, vip.Labels[util.IPReservedLabel])
	}
	op = "replace"
	vip.Labels[util.IPReservedLabel] = portName
	patchPayloadTemplate := `[{ "op": "%s", "path": "/metadata/labels", "value": %s }]`
	raw, _ := json.Marshal(vip.Labels)
	patchPayload := fmt.Sprintf(patchPayloadTemplate, op, raw)
	if _, err = c.config.FabricClient.FabricV1().Vips().Patch(context.Background(), vip.Name, types.JSONPatchType, []byte(patchPayload), metav1.PatchOptions{}); err != nil {
		klog.Errorf("failed to patch label for vip '%s', %v", vip.Name, err)
		return err
	}
	c.ipam.ReleaseAddressByPod(vipName, vip.Spec.Subnet)
	return nil
}

func (c *Controller) releaseVip(key string) error {
	oriVip, err := c.virtualIpsLister.Get(key)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		klog.Error(err)
		return err
	}
	vip := oriVip.DeepCopy()
	var needUpdateLabel bool
	var op string
	if vip.Labels[util.IPReservedLabel] == "" {
		return nil
	}
	op = "replace"
	vip.Labels[util.IPReservedLabel] = ""
	needUpdateLabel = true
	if needUpdateLabel {
		klog.V(3).Infof("clean reserved label from vip %s", key)
		patchPayloadTemplate := `[{ "op": "%s", "path": "/metadata/labels", "value": %s }]`
		raw, _ := json.Marshal(vip.Labels)
		patchPayload := fmt.Sprintf(patchPayloadTemplate, op, raw)
		if _, err := c.config.FabricClient.FabricV1().Vips().Patch(context.Background(), vip.Name,
			types.JSONPatchType, []byte(patchPayload), metav1.PatchOptions{}); err != nil {
			klog.Errorf("failed to patch label for vip '%s', %v", vip.Name, err)
			return err
		}
		ips, macStr := vipIPAMAllocation(vip)
		mac := &macStr
		if macStr == "" {
			mac = nil
		}
		if _, _, _, err = c.ipam.GetStaticAddress(key, vip.Name, ips, mac, vip.Spec.Subnet, false); err != nil {
			klog.Errorf("failed to recover IPAM from vip CR %s: %v", vip.Name, err)
		}
	}
	return nil
}

func (c *Controller) handleAddOrUpdateVipFinalizer(key string) error {
	cachedVip, err := c.virtualIpsLister.Get(key)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		klog.Error(err)
		return err
	}
	if !cachedVip.DeletionTimestamp.IsZero() {
		return nil
	}
	newVip := cachedVip.DeepCopy()
	controllerutil.RemoveFinalizer(newVip, util.DeprecatedFinalizerName)
	controllerutil.RemoveFinalizer(newVip, util.LegacyControllerFinalizer)
	controllerutil.AddFinalizer(newVip, util.FabricControllerFinalizer)
	patch, err := util.GenerateMergePatchPayload(cachedVip, newVip)
	if err != nil {
		klog.Errorf("failed to generate patch payload for ovn eip '%s', %v", cachedVip.Name, err)
		return err
	}
	if _, err := c.config.FabricClient.FabricV1().Vips().Patch(context.Background(), cachedVip.Name,
		types.MergePatchType, patch, metav1.PatchOptions{}, ""); err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		klog.Errorf("failed to add finalizer for vip '%s', %v", cachedVip.Name, err)
		return err
	}

	c.updateSubnetStatusQueue.Add(cachedVip.Spec.Subnet)
	return nil
}

func (c *Controller) handleDelVipFinalizer(key string) error {
	cachedVip, err := c.virtualIpsLister.Get(key)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		klog.Error(err)
		return err
	}
	if len(cachedVip.GetFinalizers()) == 0 {
		return nil
	}
	newVip := cachedVip.DeepCopy()
	controllerutil.RemoveFinalizer(newVip, util.DeprecatedFinalizerName)
	controllerutil.RemoveFinalizer(newVip, util.LegacyControllerFinalizer)
	controllerutil.RemoveFinalizer(newVip, util.FabricControllerFinalizer)
	patch, err := util.GenerateMergePatchPayload(cachedVip, newVip)
	if err != nil {
		klog.Errorf("failed to generate patch payload for ovn eip '%s', %v", cachedVip.Name, err)
		return err
	}
	if _, err := c.config.FabricClient.FabricV1().Vips().Patch(context.Background(), cachedVip.Name,
		types.MergePatchType, patch, metav1.PatchOptions{}, ""); err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		klog.Errorf("failed to remove finalizer from vip '%s', %v", cachedVip.Name, err)
		return err
	}

	c.updateSubnetStatusQueue.AddAfter(cachedVip.Spec.Subnet, 300*time.Millisecond)
	return nil
}

func (c *Controller) syncVipFinalizer(cl client.Client) error {
	vips := &fabricv1.VipList{}
	return migrateFinalizers(cl, vips, func(i int) (client.Object, client.Object) {
		if i < 0 || i >= len(vips.Items) {
			return nil, nil
		}
		return vips.Items[i].DeepCopy(), vips.Items[i].DeepCopy()
	})
}
