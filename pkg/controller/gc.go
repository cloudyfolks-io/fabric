package controller

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"unicode"

	nadv1 "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"
	nadutils "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/utils"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"
	"github.com/scylladb/go-set/strset"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"
	"k8s.io/utils/set"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/ovs"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

var lastNoPodLSP = strset.New()

func (c *Controller) gc() error {
	if c.config.GCInterval == 0 {
		klog.Infof("gc is disabled")
		return nil
	}
	gcFunctions := []func() error{
		c.gcNode,
		c.gcChassis,
		c.gcLogicalSwitch,
		c.gcCustomLogicalRouter,

		c.gcLoadBalancer,
		c.gcDNSZones,
		c.gcNetworkPolicy,
		c.gcSecurityGroup,
		c.gcAddressSet,
		c.gcRoutePolicy,
		c.gcStaticRoute,
		c.gcLogicalRouterPort,
		c.gcIP,
		c.gcVip,
		c.gcLbSvcPods,
		c.gcRouterLBRules,
		c.gcOvnLbSvcEips,
	}
	for _, gcFunc := range gcFunctions {
		if err := gcFunc(); err != nil {
			klog.Error(err)
			return err
		}
	}
	return nil
}

func (c *Controller) gcLogicalRouterPort() error {
	klog.Infof("start to gc logical router port")
	vpcs, err := c.vpcsLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("failed to list vpc, %v", err)
		return err
	}

	exceptPeerPorts := strset.New()
	for _, vpc := range vpcs {
		for _, peer := range vpc.Status.VpcPeerings {
			exceptPeerPorts.Add(fmt.Sprintf("%s-%s", vpc.Name, peer))
		}
	}

	if err = c.OVNNbClient.DeleteLogicalRouterPorts(
		map[string]string{"vendor": util.VendorTag},
		logicalRouterPortFilter(exceptPeerPorts),
	); err != nil {
		klog.Errorf("delete non-existent peer logical router port: %v", err)
		return err
	}
	klog.Infof("finish to gc logical router port")
	return nil
}

func (c *Controller) gcLogicalSwitch() error {
	klog.Infof("start to gc logical switch")
	subnets, err := c.subnetsLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("failed to list subnet, %v", err)
		return err
	}

	lss, err := c.OVNNbClient.ListLogicalSwitchNames(false, func(ls *ovnnb.LogicalSwitch) bool {
		return !netapi.Owned(ls.ExternalIDs)
	})
	if err != nil {
		klog.Errorf("failed to list logical switch: %v", err)
		return err
	}

	subnetNames := set.New[string]()
	subnetMap := make(map[string]*fabricv1.Subnet, len(subnets))
	for _, s := range subnets {
		subnetMap[s.Name] = s
		subnetNames.Insert(s.Name)
	}

	klog.Infof("logical switch in ovn: %v", lss)
	klog.Infof("subnet in kubernetes: %v", subnetNames)
	for _, ls := range lss {
		if ls == util.InterconnectionSwitch ||
			ls == c.config.ExternalGatewaySwitch {
			continue
		}
		if s := subnetMap[ls]; s != nil && isOvnSubnet(s) {
			continue
		}

		klog.Infof("gc logical switch %s", ls)
		if err = c.handleDeleteLogicalSwitch(ls); err != nil {
			klog.Errorf("failed to gc logical switch %q: %v", ls, err)
			return err
		}
	}
	klog.Infof("finish to gc logical switch")

	return nil
}

func (c *Controller) gcCustomLogicalRouter() error {
	klog.Infof("start to gc logical router")
	vpcs, err := c.vpcsLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("failed to list vpc, %v", err)
		return err
	}

	lrs, err := c.OVNNbClient.ListLogicalRouterNames(false, func(lr *ovnnb.LogicalRouter) bool {
		return !netapi.Owned(lr.ExternalIDs)
	})
	if err != nil {
		klog.Errorf("failed to list logical router, %v", err)
		return err
	}

	vpcNames := set.New[string]()
	for _, v := range vpcs {
		vpcNames.Insert(v.Name)
	}

	klog.Infof("lr in ovn: %v", lrs)
	klog.Infof("vpc in kubernetes: %v", vpcNames)

	for _, lr := range lrs {
		if lr == c.config.ClusterRouter || vpcNames.Has(lr) {
			continue
		}

		klog.Infof("gc logical router %s", lr)
		if err = c.deleteVpcRouter(lr); err != nil {
			klog.Errorf("failed to gc logical router %q: %v", lr, err)
			return err
		}
	}
	klog.Infof("finish to gc logical router")
	return nil
}

func (c *Controller) gcNode() error {
	klog.Infof("start to gc nodes")
	nodes, err := c.nodesLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("failed to list node, %v", err)
		return err
	}
	nodeNames := strset.NewWithSize(len(nodes))
	for _, node := range nodes {
		nodeNames.Add(node.Name)
	}
	ips, err := c.ipsLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("failed to list ip, %v", err)
		return err
	}

	for _, ip := range ips {
		if strings.HasPrefix(ip.Name, util.NodeLspPrefix) && !strings.Contains(ip.Name, ".") {
			if node := ip.Name[len(util.NodeLspPrefix):]; !nodeNames.Has(node) {
				if err := c.gcStaleNode(node, func() error { return c.deleteNode(node) }); err != nil {
					klog.Errorf("failed to gc node %s: %v", node, err)
					return err
				}
			}
		}
	}

	policies, err := c.OVNNbClient.ListLogicalRouterPolicies(c.config.ClusterRouter, util.NodeRouterPolicyPriority, map[string]string{"vendor": util.VendorTag}, false)
	if err != nil {
		klog.Errorf("failed to list logical router policies on lr %s: %v", c.config.ClusterRouter, err)
		return err
	}
	gatewayRouterPolicies, err := c.OVNNbClient.ListLogicalRouterPolicies(c.config.ClusterRouter, util.GatewayRouterPolicyPriority, map[string]string{"vendor": util.VendorTag}, false)
	if err != nil {
		klog.Errorf("failed to list logical router policies priority %d on lr %s: %v", util.GatewayRouterPolicyPriority, c.config.ClusterRouter, err)
		return err
	}
	policies = append(policies, gatewayRouterPolicies...)
	for _, policy := range policies {
		owner, ok := policy.ExternalIDs["node"]
		if !ok || nodeNames.Has(owner) || netapi.Owned(policy.ExternalIDs) {
			continue
		}
		err = c.gcStaleNode(owner, func() error {
			klog.Infof("gc logical router policy %q priority %d on lr %s", policy.Match, policy.Priority, c.config.ClusterRouter)
			return c.OVNNbClient.DeleteLogicalRouterPolicyByUUID(c.config.ClusterRouter, policy.UUID)
		})
		if err != nil {
			klog.Errorf("failed to delete logical router policy %q on lr %s: %v", policy.Match, c.config.ClusterRouter, err)
			return err
		}
	}

	klog.Infof("finish to gc nodes")
	return nil
}

// gcStaleNode runs cleanup if the node is still gone. The node may have joined since gc listed
// the nodes, so it is read again under the lock that its handlers hold.
func (c *Controller) gcStaleNode(node string, cleanup func() error) error {
	c.nodeKeyMutex.LockKey(node)
	defer func() { _ = c.nodeKeyMutex.UnlockKey(node) }()

	if _, err := c.nodesLister.Get(node); !k8serrors.IsNotFound(err) {
		return err
	}
	klog.Infof("gc node %s", node)
	return cleanup()
}

func (c *Controller) gcVip() error {
	klog.Infof("start to gc vips")
	selector, err := util.LabelSelectorNotEmpty(util.IPReservedLabel)
	if err != nil {
		klog.Errorf("failed to generate selector for label %s: %v", util.IPReservedLabel, err)
		return err
	}
	vips, err := c.virtualIpsLister.List(selector)
	if err != nil {
		klog.Errorf("failed to list vips: %v", err)
		return err
	}
	for _, vip := range vips {
		portName := vip.Labels[util.IPReservedLabel]
		portNameSplits := strings.Split(portName, ".")
		if len(portNameSplits) >= 2 {
			podName := portNameSplits[0]
			namespace := portNameSplits[1]
			_, err := c.podsLister.Pods(namespace).Get(podName)
			if err != nil {
				if k8serrors.IsNotFound(err) {
					if err = c.releaseVip(vip.Name); err != nil {
						klog.Errorf("failed to clean label from vip %s, %v", vip.Name, err)
						return err
					}
					continue
				}
				klog.Error(err)
				return err
			}
		}
	}
	klog.Infof("finish to gc vips")
	return nil
}

func (c *Controller) checkIPOwnerExists(ip *fabricv1.IP) (bool, error) {
	if _, ok := c.ipam.GetSubnet(ip.Spec.Subnet); !ok {
		return false, nil
	}

	if ip.Spec.Namespace == metav1.NamespaceNone && ip.Spec.NodeName == ip.Spec.PodName {
		_, err := c.nodesLister.Get(ip.Spec.NodeName)
		if err != nil && k8serrors.IsNotFound(err) {
			return false, nil
		}
		return true, err
	}

	if ip.Spec.PodType == util.KindVirtualMachine {
		_, err := c.config.KubevirtClient.VirtualMachine(ip.Spec.Namespace).Get(context.Background(), ip.Spec.PodName, metav1.GetOptions{})
		if k8serrors.IsNotFound(err) {
			return c.standaloneVMIExists(ip.Spec.Namespace, ip.Spec.PodName)
		}
		return true, err
	}

	if ip.Spec.PodType == util.KindStatefulSet {
		stsName := ip.Spec.PodName
		if lastDash := strings.LastIndex(stsName, "-"); lastDash != -1 {
			stsName = stsName[:lastDash]
		}

		_, err := c.config.KubeClient.AppsV1().StatefulSets(ip.Spec.Namespace).Get(context.Background(), stsName, metav1.GetOptions{})
		if err != nil && k8serrors.IsNotFound(err) {
			return false, nil
		}
		return true, err
	}

	if owners := ip.GetOwnerReferences(); len(owners) != 0 {
		var err error
		var ownerExists bool
		for owner := range slices.Values(owners) {
			switch owner.Kind {
			case util.KindNode:
				_, err = c.nodesLister.Get(owner.Name)
			case util.KindSubnet:
				_, err = c.subnetsLister.Get(owner.Name)
			default:
				klog.Errorf("unsupported owner kind %s for ip %s", owner.Kind, ip.Name)
				continue
			}
			if err == nil {
				ownerExists = true
				break
			}
			if !k8serrors.IsNotFound(err) {
				klog.Errorf("failed to get owner %s %s for ip %s: %v", owner.Kind, owner.Name, ip.Name, err)
			}
		}
		return ownerExists, nil
	}

	if ip.Spec.PodType == "" {
		pod, err := c.podsLister.Pods(ip.Spec.Namespace).Get(ip.Spec.PodName)
		if err != nil && k8serrors.IsNotFound(err) {
			return false, nil
		}
		return !pod.Spec.HostNetwork, err
	}

	return true, nil
}

// standaloneVMIExists reports whether a VMI without a VirtualMachine, or one of its launcher pods,
// still uses the address of the VMI.
func (c *Controller) standaloneVMIExists(namespace, name string) (bool, error) {
	vmi, err := c.config.KubevirtClient.VirtualMachineInstance(namespace).Get(context.Background(), name, metav1.GetOptions{})
	if err != nil && !k8serrors.IsNotFound(err) {
		return false, err
	}
	if err == nil && vmi.DeletionTimestamp.IsZero() {
		return true, nil
	}
	pods, err := c.podsLister.Pods(namespace).List(labels.Everything())
	if err != nil {
		return false, err
	}
	return hasAliveSiblingVMPod(pods, name, ""), nil
}

func (c *Controller) gcIP() error {
	klog.Infof("start to gc ips")
	ips, err := c.ipsLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("failed to list ip, %v", err)
		return err
	}
	for _, ip := range ips {
		exist, err := c.checkIPOwnerExists(ip)
		if err != nil {
			klog.Errorf("failed to check ip owner exists, %v", err)
			continue
		}
		if !exist {
			klog.Infof("gc ip %s", ip.Name)
			if err := c.config.FabricClient.FabricV1().IPs().Delete(context.Background(), ip.Name, metav1.DeleteOptions{}); err != nil {
				klog.Errorf("failed to gc ip %s, %v", ip.Name, err)
			}
		}
	}
	klog.Infof("finish to gc ips")
	return nil
}

func (c *Controller) markAndCleanLSP() error {
	klog.V(4).Infof("start to gc logical switch ports")
	pods, err := c.podsLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("failed to list ip, %v", err)
		return err
	}
	nodes, err := c.nodesLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("failed to list node, %v", err)
		return err
	}
	ipMap := strset.NewWithSize(len(pods) + len(nodes))
	for _, pod := range pods {
		if pod.Spec.HostNetwork {
			continue
		}

		if isStsPod, stsName, stsUID := isStatefulSetPod(pod); isStsPod {
			if isStatefulSetPodToGC(c.config.KubeClient, pod, stsName, stsUID) {
				continue
			}
		} else if !isPodAlive(pod) {
			continue
		}
		podName := c.getNameByPod(pod)

		for k, v := range pod.Annotations {
			if !strings.Contains(k, util.AllocatedAnnotationSuffix) || v != "true" {
				continue
			}
			providerName := strings.ReplaceAll(k, util.AllocatedAnnotationSuffix, "")
			isProviderOvn, err := c.isOVNProvided(providerName, pod)
			if err != nil {
				klog.Errorf("determine if provider is ovn failed %v", err)
			}
			if !isProviderOvn {
				continue
			}
			ipMap.Add(ovs.PodNameToPortName(podName, pod.Namespace, providerName))
		}
	}
	for _, node := range nodes {
		if node.Annotations[util.AllocatedAnnotation] == "true" {
			ipMap.Add(util.NodeLspName(node.Name))
		}

		if _, err := c.ovnEipsLister.Get(node.Name); err == nil {
			ipMap.Add(node.Name)
		}
	}

	vmLsps, err := c.getVMLsps()
	if err != nil {
		klog.Errorf("failed to get vm lsps, %v", err)
		return err
	}
	ipMap.Add(vmLsps...)

	vips, err := c.virtualIpsLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("failed to list virtual ip, %v", err)
		return err
	}
	vipsMap := strset.NewWithSize(len(vips))
	for _, vip := range vips {
		if vip.Spec.Type != "" {
			subnetName := vip.Spec.Subnet
			if subnetName == "" {
				klog.Errorf("failed to gc vip '%s', subnet should be set", vip.Name)
				continue
			}

			subnet, err := c.subnetsLister.Get(subnetName)
			if err != nil {
				klog.Errorf("failed to get subnet %s: %v", subnetName, err)
				continue
			}

			portName := ovs.PodNameToPortName(vip.Name, vip.Spec.Namespace, subnet.Spec.Provider)
			vipsMap.Add(portName)
		}
	}
	lsps, err := c.OVNNbClient.ListNormalLogicalSwitchPorts(false, nil)
	if err != nil {
		klog.Errorf("failed to list logical switch port, %v", err)
		return err
	}

	noPodLSP := strset.New()
	lspMap := strset.NewWithSize(len(lsps))
	for _, lsp := range lsps {
		lspMap.Add(lsp.Name)
		if ipMap.Has(lsp.Name) || netapi.Owned(lsp.ExternalIDs) {
			continue
		}
		if vipsMap.Has(lsp.Name) {
			continue
		}
		if !lastNoPodLSP.Has(lsp.Name) {
			noPodLSP.Add(lsp.Name)
			continue
		}

		klog.Infof("gc logical switch port %s", lsp.Name)
		if err := c.OVNNbClient.DeleteLogicalSwitchPort(lsp.Name); err != nil {
			klog.Errorf("failed to delete lsp %s: %v", lsp.Name, err)
			return err
		}
		ipCR, err := c.config.FabricClient.FabricV1().IPs().Get(context.Background(), lsp.Name, metav1.GetOptions{})
		if err != nil {
			if k8serrors.IsNotFound(err) {
				continue
			}
			klog.Errorf("failed to get ip %s, %v", lsp.Name, err)
			return err
		}
		if ipCR.Labels[util.IPReservedLabel] != "true" {
			klog.Infof("gc ip %s", ipCR.Name)
			if err := c.config.FabricClient.FabricV1().IPs().Delete(context.Background(), ipCR.Name, metav1.DeleteOptions{}); err != nil {
				if k8serrors.IsNotFound(err) {
					continue
				}
				klog.Errorf("failed to delete ip %s, %v", ipCR.Name, err)
				return err
			}
			if ipCR.Spec.Subnet == "" {
				klog.Errorf("ip %s has no subnet", ipCR.Name)

				continue
			}
			if key := lsp.ExternalIDs["pod"]; key != "" {
				// only this NIC: the pod's other attachments in the subnet are still in use
				c.ipam.ReleaseAddressByNic(key, lsp.Name, ipCR.Spec.Subnet)
			}
		} else {
			klog.Infof("gc skip reserved ip %s", ipCR.Name)
		}
	}
	lastNoPodLSP = noPodLSP

	// The add handler creates the port of an allocated node again; nothing else does before a restart.
	for _, node := range nodes {
		portName := util.NodeLspName(node.Name)
		if node.Annotations[util.AllocatedAnnotation] == "true" && !lspMap.Has(portName) {
			klog.Warningf("logical switch port %s of node %s is missing, enqueue the node", portName, node.Name)
			c.addNodeQueue.Add(node.Name)
			ipMap.Remove(portName)
		}
	}

	ipMap.Each(func(ipName string) bool {
		if !lspMap.Has(ipName) {
			klog.Errorf("lsp lost for pod %s, please delete the pod and retry", ipName)
		}
		return true
	})

	klog.V(4).Infof("finish to gc logical switch ports")
	return nil
}

func (c *Controller) gcLoadBalancer() error {
	klog.Infof("start to gc load balancers")

	dnats, err := c.ovnDnatRulesLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("failed to list dnats, %v", err)
		return err
	}

	vpcLbs := strset.NewWithSize(len(dnats))
	for _, dnat := range dnats {
		vpcLbs.Add(dnat.Name)
	}

	if !c.config.EnableLb {
		vpcs, err := c.vpcsLister.List(labels.Everything())
		if err != nil {
			klog.Error(err)
			return err
		}
		for _, cachedVpc := range vpcs {
			vpc := cachedVpc.DeepCopy()
			for _, subnetName := range vpc.Status.Subnets {
				subnet, err := c.subnetsLister.Get(subnetName)
				if err != nil {
					if k8serrors.IsNotFound(err) {
						continue
					}
					klog.Error(err)
					return err
				}
				if !isOvnSubnet(subnet) {
					continue
				}
				lbs := []string{vpc.Status.TCPLoadBalancer, vpc.Status.TCPSessionLoadBalancer, vpc.Status.UDPLoadBalancer, vpc.Status.UDPSessionLoadBalancer, vpc.Status.SctpLoadBalancer, vpc.Status.SctpSessionLoadBalancer}
				if err := c.OVNNbClient.LogicalSwitchUpdateLoadBalancers(subnetName, ovsdb.MutateOperationDelete, lbs...); err != nil {
					klog.Error(err)
					return err
				}
			}

			vpc.Status.TCPLoadBalancer = ""
			vpc.Status.TCPSessionLoadBalancer = ""
			vpc.Status.UDPLoadBalancer = ""
			vpc.Status.UDPSessionLoadBalancer = ""
			vpc.Status.SctpLoadBalancer = ""
			vpc.Status.SctpSessionLoadBalancer = ""
			bytes, err := vpc.Status.Bytes()
			if err != nil {
				klog.Error(err)
				return err
			}
			_, err = c.config.FabricClient.FabricV1().Vpcs().Patch(context.Background(), vpc.Name, types.MergePatchType, bytes, metav1.PatchOptions{}, "status")
			if err != nil {
				klog.Error(err)
				return err
			}
		}

		if err = c.OVNNbClient.DeleteLoadBalancers(func(lb *ovnnb.LoadBalancer) bool {
			if lb.ExternalIDs["vendor"] != util.VendorTag || netapi.Owned(lb.ExternalIDs) {
				return false
			}
			return !vpcLbs.Has(lb.Name)
		}); err != nil {
			klog.Errorf("delete all load balancers: %v", err)
			return err
		}
		klog.Infof("finish to gc load balancers")
		return nil
	}

	svcs, err := c.servicesLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("failed to list svc, %v", err)
		return err
	}

	// Frontends are collected by their ownership records only. A record goes
	// when its Service is gone, was replaced under the same name, or no longer
	// declares the frontend on that row; the frontend follows its last record.
	// Frontends without a record predate the records or belong to someone
	// else: an address and port alone is no reason to delete them.
	owners := make(map[string]*corev1.Service, len(svcs))
	for _, svc := range svcs {
		owners[cache.MetaObjectToName(svc).String()] = svc
	}
	vpcs, err := c.vpcsLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("failed to list vpc, %v", err)
		return err
	}

	for _, vpc := range vpcs {
		expected := c.GenVpcLoadBalancer(vpc.Name)
		vpcLbs.Add(expected.TCPLoadBalancer, expected.TCPSessLoadBalancer,
			expected.UDPLoadBalancer, expected.UDPSessLoadBalancer,
			expected.SctpLoadBalancer, expected.SctpSessLoadBalancer)
		recorded := recordedServiceLoadBalancers(vpc)
		for _, protocol := range []corev1.Protocol{corev1.ProtocolTCP, corev1.ProtocolUDP, corev1.ProtocolSCTP} {
			fallback := serviceLoadBalancers(*expected, protocol)
			for index, name := range serviceLoadBalancers(recorded, protocol) {
				if name == "" {
					name = fallback[index]
				}
				if name == "" {
					continue
				}
				vpcLbs.Add(name)
				lb, err := c.OVNNbClient.GetLoadBalancer(name, true)
				if err != nil {
					return fmt.Errorf("get load balancer %s: %w", name, err)
				}
				if lb == nil {
					continue
				}
				if len(lb.HealthCheck) > 1 {
					// v1.2.7 crashes in its startup GC on a frontend with two
					// checks; do not leave that state behind for a rollback.
					if _, err := c.OVNNbClient.LoadBalancerDetachDuplicateHealthChecks(name); err != nil {
						return fmt.Errorf("detach duplicate health checks from load balancer %s: %w", name, err)
					}
				}
				recorded := ovs.LoadBalancerVipOwners(lb)
				for socket := range lb.Vips {
					if len(recorded[socket]) == 0 {
						klog.V(3).Infof("leaving VIP %s on load balancer %s: it has no ownership record", socket, name)
					}
				}
				for socket, users := range recorded {
					vip := serviceVIP{vpc: vpc.Name, protocol: protocol, session: index == 1, socket: socket}
					for _, user := range users {
						svc := owners[user.Owner]
						if svc != nil && string(svc.UID) == user.UID && svc.DeletionTimestamp == nil &&
							serviceVIPActive(activeServiceVIPs([]*corev1.Service{svc}), vip) {
							continue
						}
						klog.Infof("release stale record of %s (%s) for VIP %s on load balancer %s", user.Owner, user.UID, socket, name)
						if _, err := c.OVNNbClient.LoadBalancerReleaseVip(name, socket, user.Owner, user.UID); err != nil {
							return fmt.Errorf("release VIP %s on load balancer %s for %s: %w", socket, name, user.Owner, err)
						}
					}
				}
			}
		}
	}

	// A row is only ours to delete when it carries the vendor tag that
	// CreateLoadBalancer sets: an unexpected name alone proves nothing.
	if err = c.OVNNbClient.DeleteLoadBalancers(
		func(lb *ovnnb.LoadBalancer) bool {
			return lb.ExternalIDs["vendor"] == util.VendorTag && !vpcLbs.Has(lb.Name) && !netapi.Owned(lb.ExternalIDs)
		},
	); err != nil {
		klog.Errorf("delete load balancers: %v", err)
		return err
	}
	klog.Infof("finish to gc load balancers")
	return nil
}

func (c *Controller) gcAddressSet() error {
	klog.Infof("start to gc address set")

	addressSets, err := c.OVNNbClient.ListAddressSets(map[string]string{"vendor": util.VendorTag})
	if err != nil {
		klog.Errorf("failed to list address set,%v", err)
		return err
	}

	asList := make([]string, 0)
	for _, as := range addressSets {
		if netapi.Owned(as.ExternalIDs) {
			continue
		}
		if vpc := as.ExternalIDs[u2oOverlayCIDRsVpcKey]; vpc != "" && as.ExternalIDs[u2oOverlayCIDRsKey] == "true" {
			if err := c.deleteOrphanedU2OOverlayCIDRsAddressSets(vpc); err != nil {
				return err
			}
			continue
		}

		sg := as.ExternalIDs[sgKey]
		if sg == "" {
			continue
		}

		if pg, err := c.OVNNbClient.GetPortGroup(ovs.GetSgPortGroupName(sg), true); err == nil && pg == nil {
			klog.Infof("ready to gc address set %s", as.Name)
			asList = append(asList, as.Name)
		}
	}
	if len(asList) == 0 {
		klog.Infof("finish to gc address set")
		return nil
	}

	if err = c.OVNNbClient.DeleteAddressSet(asList...); err != nil {
		klog.Errorf("failed to delete address set %v: %v", asList, err)
		return err
	}

	klog.Infof("finish to gc address set")
	return nil
}

func (c *Controller) gcSecurityGroup() error {
	klog.Infof("start to gc security group residual port groups")

	sgs, err := c.config.FabricClient.FabricV1().SecurityGroups().List(context.Background(), metav1.ListOptions{})
	if err != nil {
		klog.Errorf("failed to list security group,%v", err)
		return err
	}
	sgSet := strset.NewWithSize(len(sgs.Items))
	for _, sg := range sgs.Items {
		sgSet.Add(sg.Name)
	}

	pgs, err := c.OVNNbClient.ListPortGroups(map[string]string{"vendor": util.VendorTag})
	if err != nil {
		klog.Errorf("failed to list port group,%v", err)
		return err
	}

	needToDelPgs := make([]string, 0)
	denyAllPg := ovs.GetSgPortGroupName(util.DenyAllSecurityGroup)
	defaultPg := ovs.GetSgPortGroupName(util.DefaultSecurityGroupName)
	for _, pg := range pgs {
		if pg.Name == denyAllPg || pg.Name == defaultPg || pg.ExternalIDs[networkPolicyKey] != "" || netapi.Owned(pg.ExternalIDs) {
			continue
		}
		sg := pg.ExternalIDs[sgKey]
		if sg == "" {
			continue
		}

		if !sgSet.Has(sg) {
			klog.Infof("ready to gc port group %s", pg.Name)
			needToDelPgs = append(needToDelPgs, pg.Name)
		}
	}
	if len(needToDelPgs) == 0 {
		klog.Infof("finish to gc security group residual port groups")
		return nil
	}
	if err = c.OVNNbClient.DeletePortGroup(needToDelPgs...); err != nil {
		klog.Errorf("failed to gc port group list,%v", err)
		return err
	}
	klog.Infof("finish to gc security group residual port groups")
	return nil
}

func (c *Controller) gcNetworkPolicy() error {
	klog.Infof("start to gc network policy")

	npNames := strset.New()
	delPgNames := strset.New()

	if c.config.EnableNP {
		nps, err := c.npsLister.List(labels.Everything())
		if err != nil {
			klog.Errorf("failed to list network policy, %v", err)
			return err
		}

		for _, np := range nps {
			npName := np.Name
			nameArray := []rune(np.Name)
			if !unicode.IsLetter(nameArray[0]) {
				npName = "np" + np.Name
			}

			npNames.Add(fmt.Sprintf("%s/%s", np.Namespace, npName))
		}
	}

	nodes, err := c.nodesLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("failed to list nodes, %v", err)
		return err
	}

	for _, node := range nodes {
		npNames.Add(fmt.Sprintf("%s/%s", "node", node.Name))
	}

	subnets, err := c.subnetsLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("failed to list subnets %v", err)
		return err
	}
	for _, subnet := range subnets {
		if subnet.Spec.Vpc != c.config.ClusterRouter || (subnet.Spec.Vlan != "" && !subnet.Spec.LogicalGateway) || subnet.Name == c.config.NodeSwitch || subnet.Spec.GatewayType != fabricv1.GWDistributedType {
			continue
		}

		for _, node := range nodes {
			npNames.Add(fmt.Sprintf("%s/%s", subnet.Name, node.Name))
		}
	}

	pgs, err := c.OVNNbClient.ListPortGroups(map[string]string{networkPolicyKey: ""})
	if err != nil {
		klog.Errorf("list np port group: %v", err)
		return err
	}

	for _, pg := range pgs {
		np := strings.Split(pg.ExternalIDs[networkPolicyKey], "/")
		if len(np) != 2 || netapi.Owned(pg.ExternalIDs) {
			continue
		}
		if !npNames.Has(pg.ExternalIDs[networkPolicyKey]) {
			klog.Infof("gc port group '%s' network policy '%s'", pg.Name, pg.ExternalIDs[networkPolicyKey])
			delPgNames.Add(pg.Name)
			if c.config.EnableNP {
				c.deleteNpQueue.Add(pg.ExternalIDs[networkPolicyKey])
			}
		}
	}

	if err := c.OVNNbClient.DeletePortGroup(delPgNames.List()...); err != nil {
		klog.Errorf("failed to gc port group %v: %v", delPgNames.List(), err)
		return err
	}

	klog.Infof("finish to gc network policy")
	return nil
}

func (c *Controller) gcRoutePolicy() error {
	klog.Infof("start to gc route policy")

	policies, err := c.OVNNbClient.ListLogicalRouterPolicies(c.config.ClusterRouter, util.NorthGatewayRoutePolicyPriority, nil, true)
	if err != nil {
		klog.Errorf("failed to list route policy, %v", err)
		return err
	}

	pods, err := c.podsLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("failed to list pods, %v", err)
		return err
	}
	podIPs := make(map[string]struct{})
	for _, pod := range pods {
		if pod.Annotations != nil && pod.Annotations[util.NorthGatewayAnnotation] != "" {
			for ip := range strings.SplitSeq(pod.Annotations[util.IPAddressAnnotation], ",") {
				podIPs[ip] = struct{}{}
			}
		}
	}

	for _, policy := range policies {
		parts := strings.Split(policy.Match, "==")
		if len(parts) != 2 || netapi.Owned(policy.ExternalIDs) {
			continue
		}
		srcIP := strings.TrimSpace(parts[1])
		if _, ok := podIPs[srcIP]; !ok {
			klog.Infof("gc route policy %s", policy.Match)
			if err := c.OVNNbClient.DeleteLogicalRouterPolicy(c.config.ClusterRouter, policy.Priority, policy.Match); err != nil {
				klog.Errorf("failed to delete route policy %s: %v", policy.Match, err)
				return err
			}
		}
	}

	klog.Infof("finish to gc route policy")
	return nil
}

func (c *Controller) gcStaticRoute() error {
	klog.Infof("start to gc static routes")
	routes, err := c.OVNNbClient.ListLogicalRouterStaticRoutes(c.config.ClusterRouter, nil, nil, "", nil)
	if err != nil {
		klog.Errorf("failed to list static route %v", err)
		return err
	}
	defaultVpc, err := c.vpcsLister.Get(c.config.ClusterRouter)
	if err != nil {
		klog.Errorf("failed to get default vpc, %v", err)
		return err
	}
	var keepStaticRoute bool
	for _, route := range routes {
		if netapi.Owned(route.ExternalIDs) {
			continue
		}
		keepStaticRoute = false
		for _, item := range defaultVpc.Spec.StaticRoutes {
			if route.IPPrefix == item.CIDR && route.Nexthop == item.NextHopIP && route.RouteTable == item.RouteTable {
				keepStaticRoute = true
				break
			}
		}
		if keepStaticRoute {
			continue
		}
		if route.IPPrefix != "0.0.0.0/0" && route.IPPrefix != "::/0" && c.ipam.ContainAddress(route.IPPrefix) {
			exist, err := c.OVNNbClient.NatExists(c.config.ClusterRouter, "", "", route.IPPrefix)
			if err != nil {
				klog.Errorf("failed to get NatRule by LogicalIP %s, %v", route.IPPrefix, err)
				continue
			}
			if exist {
				continue
			}

			policy := ovnnb.LogicalRouterStaticRoutePolicyDstIP
			if route.Policy != nil {
				policy = *route.Policy
			}
			klog.Infof("gc static route %s %v %s %s", route.RouteTable, policy, route.IPPrefix, route.Nexthop)
			if err = c.deleteStaticRouteFromVpc(
				c.config.ClusterRouter,
				route.RouteTable,
				route.IPPrefix,
				route.Nexthop,
				reversePolicy(policy),
			); err != nil {
				klog.Errorf("failed to delete stale route %s %v %s %s: %v", route.RouteTable, policy, route.IPPrefix, route.Nexthop, err)
			}
		}
	}
	klog.Infof("finish to gc static routes")
	return nil
}

func (c *Controller) gcChassis() error {
	klog.Infof("start to gc chassis")
	chassises, err := c.OVNSbClient.ListChassis()
	if err != nil {
		klog.Errorf("failed to get all chassis, %v", err)
		return err
	}
	chassisNodes := make(map[string]string, len(*chassises))
	for _, chassis := range *chassises {
		chassisNodes[chassis.Name] = chassis.Hostname
	}
	nodes, err := c.nodesLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("failed to list nodes, %v", err)
		return err
	}
	for _, node := range nodes {
		chassisName := node.Annotations[util.ChassisAnnotation]
		if chassisName == "" {
			continue
		}
		if hostname, exist := chassisNodes[chassisName]; exist {
			if hostname == node.Name {
				delete(chassisNodes, chassisName)
				continue
			}

			klog.Infof("gc node %s chassis %s", node.Name, chassisName)
			if err := c.OVNNbClient.DeleteGatewayChassisByChassisName(chassisName); err != nil {
				klog.Errorf("failed to delete gateway chassis of chassis %s: %v", chassisName, err)
				return err
			}
			if err := c.OVNSbClient.DeleteChassis(chassisName); err != nil {
				klog.Errorf("failed to delete node %s chassis %s %v", node.Name, chassisName, err)
				return err
			}
		}
	}

	for chassisName, hostname := range chassisNodes {
		klog.Infof("gc node %s chassis %s", hostname, chassisName)
		if err := c.OVNNbClient.DeleteGatewayChassisByChassisName(chassisName); err != nil {
			klog.Errorf("failed to delete gateway chassis of chassis %s: %v", chassisName, err)
			return err
		}
		if err := c.OVNSbClient.DeleteChassis(chassisName); err != nil {
			klog.Errorf("failed to delete node %s chassis %s %v", hostname, chassisName, err)
			return err
		}
	}

	klog.Infof("finish to gc chassis")
	return nil
}

func (c *Controller) isOVNProvided(providerName string, pod *corev1.Pod) (bool, error) {
	if ls, ok := pod.Annotations[fmt.Sprintf(util.LogicalSwitchAnnotationTemplate, providerName)]; ok {
		subnet, err := c.subnetsLister.Get(ls)
		if err != nil {
			klog.Errorf("parse annotation logical switch %s error %v", ls, err)
			return false, err
		}
		if !isOvnSubnet(subnet) {
			return false, nil
		}
		return true, nil
	}
	return false, nil
}

func (c *Controller) getVMLsps() ([]string, error) {
	var vmLsps []string

	if !c.config.EnableKeepVMIP {
		return vmLsps, nil
	}

	vms, err := c.config.KubevirtClient.VirtualMachine(metav1.NamespaceAll).List(context.Background(), metav1.ListOptions{})
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return vmLsps, nil
		}
		return nil, fmt.Errorf("failed to list vms: %w", err)
	}

	for _, vm := range vms.Items {
		defaultMultus := false
		for _, network := range vm.Spec.Template.Spec.Networks {
			if network.Multus != nil && network.Multus.Default {
				defaultMultus = true
				break
			}
		}
		if !defaultMultus {
			vmLsp := ovs.PodNameToPortName(vm.Name, vm.Namespace, util.OvnProvider)
			vmLsps = append(vmLsps, vmLsp)
		}

		nadAnnotation := vm.Spec.Template.ObjectMeta.Annotations[nadv1.NetworkAttachmentAnnot]
		if nadAnnotation != "" {
			attachNets, err := nadutils.ParseNetworkAnnotation(nadAnnotation, vm.Namespace)
			if err != nil {
				klog.Errorf("failed to get attachment subnet of vm %s, %v", vm.Name, err)
				continue
			}
			for _, multiNet := range attachNets {
				provider := fmt.Sprintf("%s.%s.%s", multiNet.Name, multiNet.Namespace, util.OvnProvider)
				vmLsp := ovs.PodNameToPortName(vm.Name, vm.Namespace, provider)
				vmLsps = append(vmLsps, vmLsp)
			}
		}

		for _, network := range vm.Spec.Template.Spec.Networks {
			if network.Multus != nil && network.Multus.NetworkName != "" {
				items := strings.Split(network.Multus.NetworkName, "/")
				if len(items) != 2 {
					items = []string{vm.GetNamespace(), items[0]}
				}
				provider := fmt.Sprintf("%s.%s.%s", items[1], items[0], util.OvnProvider)
				vmLsp := ovs.PodNameToPortName(vm.Name, vm.Namespace, provider)
				vmLsps = append(vmLsps, vmLsp)
			}
		}
	}

	return vmLsps, nil
}

func (c *Controller) gcLbSvcPods() error {
	klog.Infof("start to gc lb svc pods")
	nss, err := c.namespacesLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("failed to list namespaces, %v", err)
		return err
	}

	for _, ns := range nss {
		dps, err := c.config.KubeClient.AppsV1().Deployments(ns.Name).List(context.Background(), metav1.ListOptions{})
		if err != nil {
			if !k8serrors.IsNotFound(err) {
				klog.Errorf("failed to list lb svc deployment in namespace %s, %v", ns.Name, err)
			}
			continue
		}

		for _, dp := range dps.Items {
			if !strings.HasPrefix(dp.Name, "lb-svc-") {
				continue
			}
			if _, ok := dp.Spec.Template.Labels["service"]; !ok {
				continue
			}

			svcName := strings.TrimPrefix(dp.Name, "lb-svc-")
			_, err := c.servicesLister.Services(ns.Name).Get(svcName)
			if err != nil && k8serrors.IsNotFound(err) {
				klog.Infof("gc lb svc deployment %s in ns %s", dp.Name, ns.Name)
				if err := c.config.KubeClient.AppsV1().Deployments(ns.Name).Delete(context.Background(), dp.Name, metav1.DeleteOptions{}); err != nil {
					if !k8serrors.IsNotFound(err) {
						klog.Errorf("failed to delete lb svc deployment in namespace %s, %v", ns.Name, err)
					}
				}
			}
		}
	}
	klog.Infof("finish to gc lb svc pods")
	return nil
}

func (c *Controller) gcRouterLBRules() error {
	if !c.config.EnableLb {
		return nil
	}

	klog.Infof("start to gc router lb rules")

	rlrs, err := c.routerLBRuleLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("failed to list RouterLBRules: %v", err)
		return err
	}

	expectedSvcs := make(map[string]struct{}, len(rlrs))
	for _, rlr := range rlrs {
		namespace := rlr.Spec.Namespace
		if namespace == "" {
			namespace = metav1.NamespaceDefault
		}
		expectedSvcs[namespace+"/"+generateRlrSvcName(rlr.Name)] = struct{}{}
	}

	svcs, err := c.servicesLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("failed to list services for RouterLBRule gc: %v", err)
		return err
	}

	for _, svc := range svcs {
		if svc.Annotations[util.RouterLBRuleVipsAnnotation] == "" {
			continue
		}
		if _, ok := expectedSvcs[svc.Namespace+"/"+svc.Name]; ok {
			continue
		}

		klog.Infof("gc: cleaning up orphaned RouterLBRule service %s/%s", svc.Namespace, svc.Name)
		ports := make([]int32, 0, len(svc.Spec.Ports))
		for _, p := range svc.Spec.Ports {
			ports = append(ports, p.Port)
		}
		info := &RouterLBRuleInfo{
			Name:      strings.TrimPrefix(svc.Name, "rlr-"),
			Namespace: svc.Namespace,
			Ports:     ports,
		}
		if err = c.handleDelRouterLBRule(info); err != nil {
			klog.Errorf("gc: failed to cleanup orphaned RouterLBRule service %s/%s: %v", svc.Namespace, svc.Name, err)
			return err
		}
	}

	klog.Infof("finish to gc router lb rules")
	return nil
}

func logicalRouterPortFilter(exceptPeerPorts *strset.Set) func(lrp *ovnnb.LogicalRouterPort) bool {
	return func(lrp *ovnnb.LogicalRouterPort) bool {
		if lrp.ExternalIDs["vendor"] != util.VendorTag || netapi.Owned(lrp.ExternalIDs) {
			return false
		}

		if exceptPeerPorts.Has(lrp.Name) {
			return false
		}

		return lrp.Peer != nil && len(*lrp.Peer) != 0
	}
}

func (c *Controller) gcOvnLbSvcEips() error {
	if !c.ovnLbSvcEnabled() {
		return nil
	}

	klog.Infof("start to gc ovn loadbalancer service eips")

	requirement, err := labels.NewRequirement(util.LoadBalancerServiceLabel, selection.Exists, nil)
	if err != nil {
		klog.Error(err)
		return err
	}
	eips, err := c.ovnEipsLister.List(labels.NewSelector().Add(*requirement))
	if err != nil {
		klog.Errorf("failed to list ovn eips: %v", err)
		return err
	}

	for _, eip := range eips {
		claimants, err := c.remainingOvnLbSvcClaimants("", ovnEipIPs(eip))
		if err != nil {
			klog.Error(err)
			return err
		}
		if len(claimants) != 0 {
			continue
		}
		if c.ovnLbSvcEipHasOwner(eip) {
			continue
		}

		klog.Infof("gc: releasing orphaned ovn loadbalancer service eip %s", eip.Name)
		if err = c.config.FabricClient.FabricV1().OvnEips().Delete(context.Background(), eip.Name, metav1.DeleteOptions{}); err != nil && !k8serrors.IsNotFound(err) {
			klog.Errorf("gc: failed to delete ovn eip %s: %v", eip.Name, err)
			return err
		}
	}

	klog.Infof("finish to gc ovn loadbalancer service eips")
	return nil
}

func (c *Controller) ovnLbSvcEipHasOwner(eip *fabricv1.OvnEip) bool {
	namespace, name, ok := parseOvnLbSvcLabelValue(eip.Labels[util.LoadBalancerServiceLabel])
	if !ok {
		return false
	}
	svc, err := c.servicesLister.Services(namespace).Get(name)
	if err != nil {
		return false
	}
	return isOvnLbSvc(svc, c.config.DefaultLoadBalancerClass) && ovnLbSvcEipName(svc.UID) == eip.Name
}
