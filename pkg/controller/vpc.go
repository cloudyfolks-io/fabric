package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	v1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/retry"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

var externalGatewayNodeSelector = labels.Set{util.ExGatewayLabel: "true"}.AsSelector()

func (c *Controller) enqueueAddVpc(obj any) {
	vpc := obj.(*fabricv1.Vpc)
	key := cache.MetaObjectToName(vpc).String()
	klog.V(3).Infof("enqueue add vpc %s", key)
	c.addOrUpdateVpcQueue.Add(key)
}

func vpcBFDPortChanged(oldObj, newObj *fabricv1.BFDPort) bool {
	if oldObj == nil && newObj == nil {
		return false
	}
	if oldObj == nil || newObj == nil {
		return true
	}
	return oldObj.Enabled != newObj.Enabled || oldObj.IP != newObj.IP || !reflect.DeepEqual(oldObj.NodeSelector, newObj.NodeSelector)
}

func (c *Controller) enqueueUpdateVpc(oldObj, newObj any) {
	oldVpc := oldObj.(*fabricv1.Vpc)
	newVpc := newObj.(*fabricv1.Vpc)

	if !newVpc.DeletionTimestamp.IsZero() ||
		!slices.Equal(oldVpc.Spec.Namespaces, newVpc.Spec.Namespaces) ||
		!reflect.DeepEqual(oldVpc.Spec.StaticRoutes, newVpc.Spec.StaticRoutes) ||
		!reflect.DeepEqual(oldVpc.Spec.PolicyRoutes, newVpc.Spec.PolicyRoutes) ||
		!reflect.DeepEqual(oldVpc.Spec.VpcPeerings, newVpc.Spec.VpcPeerings) ||
		fabricAnnotationsChanged(oldVpc.Annotations, newVpc.Annotations) ||
		!slices.Equal(oldVpc.Spec.ExtraExternalSubnets, newVpc.Spec.ExtraExternalSubnets) ||
		oldVpc.Spec.EnableExternal != newVpc.Spec.EnableExternal ||
		oldVpc.Spec.EnableBfd != newVpc.Spec.EnableBfd ||
		vpcBFDPortChanged(oldVpc.Spec.BFDPort, newVpc.Spec.BFDPort) ||
		!reflect.DeepEqual(oldVpc.Spec.DynamicRouting, newVpc.Spec.DynamicRouting) ||
		!slices.Equal(oldVpc.Status.Subnets, newVpc.Status.Subnets) {
		c.vpcLastPoliciesMap.Store(newVpc.Name, convertPolicies(oldVpc.Spec.PolicyRoutes))

		key := cache.MetaObjectToName(newVpc).String()
		klog.Infof("enqueue update vpc %s", key)
		c.addOrUpdateVpcQueue.Add(key)
	}
}

func (c *Controller) enqueueDelVpc(obj any) {
	var vpc *fabricv1.Vpc
	switch t := obj.(type) {
	case *fabricv1.Vpc:
		vpc = t
	case cache.DeletedFinalStateUnknown:
		v, ok := t.Obj.(*fabricv1.Vpc)
		if !ok {
			klog.Warningf("unexpected object type: %T", t.Obj)
			return
		}
		vpc = v
	default:
		klog.Warningf("unexpected type: %T", obj)
		return
	}

	klog.V(3).Infof("enqueue delete vpc %s", vpc.Name)
	c.delVpcQueue.Add(vpc)
}

func (c *Controller) handleDelVpc(vpc *fabricv1.Vpc) error {
	c.vpcKeyMutex.LockKey(vpc.Name)
	defer func() { _ = c.vpcKeyMutex.UnlockKey(vpc.Name) }()
	klog.Infof("handle delete vpc %s", vpc.Name)

	var err error
	for _, subnet := range vpc.Status.Subnets {
		if _, err = c.subnetsLister.Get(subnet); err != nil {
			if k8serrors.IsNotFound(err) {
				continue
			}
			err = fmt.Errorf("failed to get subnet %s for vpc %s: %w", subnet, vpc.Name, err)
		} else {
			err = fmt.Errorf("failed to delete vpc %s, please delete subnet %s first", vpc.Name, subnet)
		}
		klog.Error(err)
		return err
	}

	c.vpcLastPoliciesMap.Delete(vpc.Name)

	if err := c.handleDelVpcExternalSubnet(vpc.Name, c.config.ExternalGatewaySwitch); err != nil {
		klog.Errorf("failed to delete external connection for vpc %s, error %v", vpc.Name, err)
		return err
	}

	for _, subnet := range vpc.Status.ExtraExternalSubnets {
		klog.Infof("disconnect external network %s to vpc %s", subnet, vpc.Name)
		if err := c.handleDelVpcExternalSubnet(vpc.Name, subnet); err != nil {
			klog.Error(err)
			return err
		}
	}

	if err := c.deleteVpcRouter(vpc.Status.Router); err != nil {
		klog.Error(err)
		return err
	}

	return c.deleteOrphanedU2OOverlayCIDRsAddressSets(vpc.Name)
}

func (c *Controller) handleUpdateVpcStatus(key string) error {
	c.vpcKeyMutex.LockKey(key)
	defer func() { _ = c.vpcKeyMutex.UnlockKey(key) }()
	klog.Infof("handle status update for vpc %s", key)

	cachedVpc, err := c.vpcsLister.Get(key)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		klog.Error(err)
		return err
	}
	vpc := cachedVpc.DeepCopy()

	subnets, defaultSubnet, err := c.getVpcSubnets(vpc)
	if err != nil {
		klog.Error(err)
		return err
	}

	change := vpc.Status.DefaultLogicalSwitch != defaultSubnet

	vpc.Status.DefaultLogicalSwitch = defaultSubnet
	vpc.Status.Subnets = subnets

	if !vpc.Spec.BFDPort.IsEnabled() && !vpc.Status.BFDPort.IsEmpty() {
		vpc.Status.BFDPort.Clear()
	}
	bytes, err := vpc.Status.Bytes()
	if err != nil {
		klog.Error(err)
		return err
	}

	vpc, err = c.config.FabricClient.FabricV1().Vpcs().Patch(context.Background(), vpc.Name, types.MergePatchType, bytes, metav1.PatchOptions{}, "status")
	if err != nil {
		klog.Error(err)
		return err
	}

	if len(vpc.Status.Subnets) == 0 {
		klog.Infof("vpc %s has no subnets, add to queue", vpc.Name)
		c.addOrUpdateVpcQueue.AddAfter(vpc.Name, 5*time.Second)
	}

	if change {
		for _, ns := range vpc.Spec.Namespaces {
			c.addNamespaceQueue.Add(ns)
		}
	}

	return nil
}

type VpcLoadBalancer struct {
	TCPLoadBalancer      string
	TCPSessLoadBalancer  string
	UDPLoadBalancer      string
	UDPSessLoadBalancer  string
	SctpLoadBalancer     string
	SctpSessLoadBalancer string
}

func (c *Controller) GenVpcLoadBalancer(vpcKey string) *VpcLoadBalancer {
	if vpcKey == c.config.ClusterRouter || vpcKey == "" {
		return &VpcLoadBalancer{
			TCPLoadBalancer:      c.config.ClusterTCPLoadBalancer,
			TCPSessLoadBalancer:  c.config.ClusterTCPSessionLoadBalancer,
			UDPLoadBalancer:      c.config.ClusterUDPLoadBalancer,
			UDPSessLoadBalancer:  c.config.ClusterUDPSessionLoadBalancer,
			SctpLoadBalancer:     c.config.ClusterSctpLoadBalancer,
			SctpSessLoadBalancer: c.config.ClusterSctpSessionLoadBalancer,
		}
	}
	return &VpcLoadBalancer{
		TCPLoadBalancer:      fmt.Sprintf("vpc-%s-tcp-load", vpcKey),
		TCPSessLoadBalancer:  fmt.Sprintf("vpc-%s-tcp-sess-load", vpcKey),
		UDPLoadBalancer:      fmt.Sprintf("vpc-%s-udp-load", vpcKey),
		UDPSessLoadBalancer:  fmt.Sprintf("vpc-%s-udp-sess-load", vpcKey),
		SctpLoadBalancer:     fmt.Sprintf("vpc-%s-sctp-load", vpcKey),
		SctpSessLoadBalancer: fmt.Sprintf("vpc-%s-sctp-sess-load", vpcKey),
	}
}

func (c *Controller) addLoadBalancer(vpc string) (*VpcLoadBalancer, error) {
	vpcLbConfig := c.GenVpcLoadBalancer(vpc)
	if err := c.initLB(vpcLbConfig.TCPLoadBalancer, string(v1.ProtocolTCP), false); err != nil {
		return nil, err
	}
	if err := c.initLB(vpcLbConfig.TCPSessLoadBalancer, string(v1.ProtocolTCP), true); err != nil {
		return nil, err
	}
	if err := c.initLB(vpcLbConfig.UDPLoadBalancer, string(v1.ProtocolUDP), false); err != nil {
		return nil, err
	}
	if err := c.initLB(vpcLbConfig.UDPSessLoadBalancer, string(v1.ProtocolUDP), true); err != nil {
		return nil, err
	}
	if err := c.initLB(vpcLbConfig.SctpLoadBalancer, string(v1.ProtocolSCTP), false); err != nil {
		return nil, err
	}
	if err := c.initLB(vpcLbConfig.SctpSessLoadBalancer, string(v1.ProtocolSCTP), true); err != nil {
		return nil, err
	}

	return vpcLbConfig, nil
}

func (c *Controller) handleAddOrUpdateVpc(key string) error {
	c.vpcKeyMutex.LockKey(key)
	defer func() { _ = c.vpcKeyMutex.UnlockKey(key) }()
	klog.Infof("handle add/update vpc %s", key)

	cachedVpc, err := c.vpcsLister.Get(key)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		klog.Error(err)
		return err
	}

	vpc, err := c.formatVpc(cachedVpc.DeepCopy())
	if err != nil {
		klog.Errorf("failed to format vpc %s: %v", key, err)
		return err
	}

	learnFromARPRequest := vpc.Spec.EnableExternal || len(vpc.Spec.VpcPeerings) != 0
	if !learnFromARPRequest {
		for _, subnetName := range vpc.Status.Subnets {
			subnet, err := c.subnetsLister.Get(subnetName)
			if err != nil {
				if k8serrors.IsNotFound(err) {
					continue
				}
				klog.Errorf("failed to get subnet %s for vpc %s: %v", subnetName, key, err)
				return err
			}
			if subnet.Spec.Vlan != "" && subnet.Spec.U2OInterconnection {
				learnFromARPRequest = true
				break
			}
		}
	}

	if err = c.createVpcRouter(vpc, learnFromARPRequest); err != nil {
		klog.Errorf("failed to create vpc router for vpc %s: %v", key, err)
		return err
	}

	var newPeers []string
	for _, peering := range vpc.Spec.VpcPeerings {
		if err = util.CheckCidrs(peering.LocalConnectIP); err != nil {
			klog.Errorf("invalid cidr %s", peering.LocalConnectIP)
			return err
		}

		newPeers = append(newPeers, peering.RemoteVpc)
		if err := c.OVNNbClient.CreatePeerRouterPort(vpc.Name, peering.RemoteVpc, peering.LocalConnectIP); err != nil {
			klog.Errorf("create peer router port for vpc %s, %v", vpc.Name, err)
			return err
		}
	}
	for _, oldPeer := range vpc.Status.VpcPeerings {
		if !slices.Contains(newPeers, oldPeer) {
			if err = c.OVNNbClient.DeleteLogicalRouterPort(fmt.Sprintf("%s-%s", vpc.Name, oldPeer)); err != nil {
				klog.Errorf("delete peer router port for vpc %s, %v", vpc.Name, err)
				return err
			}
		}
	}

	var (
		staticExistedRoutes []*ovnnb.LogicalRouterStaticRoute
		staticTargetRoutes  []*fabricv1.StaticRoute
		staticRouteMapping  map[string][]*fabricv1.StaticRoute
		externalIDs         = map[string]string{"vendor": util.VendorTag}
	)

	staticExistedRoutes, err = c.OVNNbClient.ListLogicalRouterStaticRoutes(vpc.Name, nil, nil, "", externalIDs)
	if err != nil {
		klog.Errorf("failed to get vpc %s static route list, %v", vpc.Name, err)
		return err
	}

	externalSubnetExist := false
	externalSubnetGW := ""
	externalSubnet, err := c.subnetsLister.Get(c.config.ExternalGatewaySwitch)
	if err != nil {
		klog.V(3).Infof("failed to get external subnet %s: %v", c.config.ExternalGatewaySwitch, err)
	} else {
		if !externalSubnet.Spec.LogicalGateway {
			externalSubnetExist = true
			externalSubnetGW = externalSubnet.Spec.Gateway
		} else {
			klog.Infof("default external subnet %s using logical gw", c.config.ExternalGatewaySwitch)
		}
	}

	staticRouteMapping = c.getRouteTablesByVpc(vpc)
	staticTargetRoutes = vpc.Spec.StaticRoutes
	if vpc.Name == c.config.ClusterRouter {
		if _, ok := staticRouteMapping[util.MainRouteTable]; !ok {
			staticRouteMapping[util.MainRouteTable] = nil
		}

		joinSubnet, err := c.subnetsLister.Get(c.config.NodeSwitch)
		if err != nil {
			if !k8serrors.IsNotFound(err) {
				klog.Errorf("failed to get node switch subnet %s: %v", c.config.NodeSwitch, err)
				return err
			}
			c.addOrUpdateVpcQueue.AddAfter(vpc.Name, 1*time.Second)
			return nil
		}

		if exist, err := c.OVNNbClient.LogicalSwitchExists(c.config.NodeSwitch); err != nil {
			klog.Errorf("failed to check logical switch %s existence: %v", c.config.NodeSwitch, err)
			return err
		} else if !exist {
			klog.Infof("logical switch %s not ready, requeue vpc %s", c.config.NodeSwitch, vpc.Name)
			c.addOrUpdateVpcQueue.AddAfter(vpc.Name, 1*time.Second)
			return nil
		}
		gatewayV4, gatewayV6 := util.SplitStringIP(joinSubnet.Spec.Gateway)
		if gatewayV4 != "" {
			for table := range staticRouteMapping {
				staticTargetRoutes = append(
					staticTargetRoutes,
					&fabricv1.StaticRoute{
						Policy:     fabricv1.PolicyDst,
						CIDR:       "0.0.0.0/0",
						NextHopIP:  gatewayV4,
						RouteTable: table,
					},
				)
			}
		}
		if gatewayV6 != "" {
			for table := range staticRouteMapping {
				staticTargetRoutes = append(
					staticTargetRoutes,
					&fabricv1.StaticRoute{
						Policy:     fabricv1.PolicyDst,
						CIDR:       "::/0",
						NextHopIP:  gatewayV6,
						RouteTable: table,
					},
				)
			}
		}
	} else {
		subnets, err := c.subnetsLister.List(labels.Everything())
		if err != nil {
			klog.Error(err)
			return err
		}

		for _, subnet := range subnets {
			if subnet.Spec.Vpc == key {
				v4Gw, v6Gw := util.SplitStringIP(subnet.Spec.Gateway)
				v4Cidr, v6Cidr := util.SplitStringIP(subnet.Spec.CIDRBlock)
				if v4Gw != "" && v4Cidr != "" {
					staticTargetRoutes = append(staticTargetRoutes, &fabricv1.StaticRoute{
						Policy:     fabricv1.PolicySrc,
						CIDR:       v4Cidr,
						NextHopIP:  v4Gw,
						RouteTable: subnet.Spec.RouteTable,
					})
				}
				if v6Gw != "" && v6Cidr != "" {
					staticTargetRoutes = append(staticTargetRoutes, &fabricv1.StaticRoute{
						Policy:     fabricv1.PolicySrc,
						CIDR:       v6Cidr,
						NextHopIP:  v6Gw,
						RouteTable: subnet.Spec.RouteTable,
					})
				}
			}
		}
	}

	routeNeedDel, routeNeedAdd := diffStaticRoute(staticExistedRoutes, staticTargetRoutes)

	for _, item := range routeNeedDel {
		klog.Infof("vpc %s del static route: %+v", vpc.Name, item)
		policy := convertPolicy(item.Policy)
		if err = c.OVNNbClient.DeleteLogicalRouterStaticRoute(vpc.Name, &item.RouteTable, &policy, item.CIDR, item.NextHopIP); err != nil {
			klog.Errorf("del vpc %s static route failed, %v", vpc.Name, err)
			return err
		}
	}

	for _, item := range routeNeedAdd {
		if item.BfdID != "" {
			klog.Infof("vpc %s add static ecmp route: %+v", vpc.Name, item)
			if err = c.OVNNbClient.AddLogicalRouterStaticRoute(
				vpc.Name, item.RouteTable, convertPolicy(item.Policy), item.CIDR, &item.BfdID, externalIDs, item.NextHopIP,
			); err != nil {
				klog.Errorf("failed to add bfd static route to vpc %s , %v", vpc.Name, err)
				return err
			}
		} else {
			klog.Infof("vpc %s add static route: %+v", vpc.Name, item)
			if err = c.OVNNbClient.AddLogicalRouterStaticRoute(
				vpc.Name, item.RouteTable, convertPolicy(item.Policy), item.CIDR, nil, externalIDs, item.NextHopIP,
			); err != nil {
				klog.Errorf("failed to add normal static route to vpc %s , %v", vpc.Name, err)
				return err
			}
		}
	}

	var (
		policyRouteExisted, policyRouteNeedDel, policyRouteNeedAdd []*fabricv1.PolicyRoute
		policyRouteLogical                                         []*ovnnb.LogicalRouterPolicy
	)

	if vpc.Name == c.config.ClusterRouter {
		lastPolicies, _ := c.vpcLastPoliciesMap.Load(vpc.Name)
		policyRouteExisted = reversePolicies(lastPolicies)

		policyRouteNeedDel, policyRouteNeedAdd = diffPolicyRouteWithExisted(policyRouteExisted, vpc.Spec.PolicyRoutes)
	} else {
		policyRouteLogical, err = c.OVNNbClient.ListLogicalRouterPolicies(vpc.Name, -1, nil, true)
		if err != nil {
			klog.Errorf("failed to get vpc %s policy route list, %v", vpc.Name, err)
			return err
		}

		policyRouteNeedDel, policyRouteNeedAdd = diffPolicyRouteWithLogical(policyRouteLogical, vpc.Spec.PolicyRoutes)
	}

	for _, item := range policyRouteNeedDel {
		klog.Infof("delete policy route for router: %s, priority: %d, match %s", vpc.Name, item.Priority, item.Match)
		if err = c.OVNNbClient.DeleteLogicalRouterPolicy(vpc.Name, item.Priority, item.Match); err != nil {
			klog.Errorf("del vpc %s policy route failed, %v", vpc.Name, err)
			return err
		}
	}

	for _, item := range policyRouteNeedAdd {
		klog.Infof("add policy route for router: %s, match %s, action %s, nexthop %s, externalID %v", vpc.Name, item.Match, string(item.Action), item.NextHopIP, externalIDs)
		if err = c.addPolicyRouteToVpc(vpc.Name, item, externalIDs); err != nil {
			return err
		}
	}

	vpcSubnets, defaultSubnet, err := c.getVpcSubnets(vpc)
	if err != nil {
		klog.Error(err)
		return err
	}

	vpc.Status.Subnets = vpcSubnets
	vpc.Status.DefaultLogicalSwitch = defaultSubnet
	vpc.Status.Router = key
	vpc.Status.Standby = true
	vpc.Status.VpcPeerings = newPeers
	if c.config.EnableLb {
		vpcLb, err := c.addLoadBalancer(key)
		if err != nil {
			klog.Error(err)
			return err
		}
		vpc.Status.TCPLoadBalancer = vpcLb.TCPLoadBalancer
		vpc.Status.TCPSessionLoadBalancer = vpcLb.TCPSessLoadBalancer
		vpc.Status.UDPLoadBalancer = vpcLb.UDPLoadBalancer
		vpc.Status.UDPSessionLoadBalancer = vpcLb.UDPSessLoadBalancer
		vpc.Status.SctpLoadBalancer = vpcLb.SctpLoadBalancer
		vpc.Status.SctpSessionLoadBalancer = vpcLb.SctpSessLoadBalancer
	}
	bytes, err := vpc.Status.Bytes()
	if err != nil {
		klog.Error(err)
		return err
	}
	vpc, err = c.config.FabricClient.FabricV1().Vpcs().Patch(context.Background(), vpc.Name, types.MergePatchType, bytes, metav1.PatchOptions{}, "status")
	if err != nil {
		klog.Error(err)
		return err
	}

	subnets, err := c.subnetsLister.List(labels.Everything())
	if err != nil {
		klog.Error(err)
		return err
	}
	custVpcEnableExternalEcmp := false
	for _, subnet := range subnets {
		if subnet.Spec.Vpc == key {
			if subnet.Status.IsNotReady() {
				c.addOrUpdateSubnetQueue.Add(subnet.Name)
			}
			if vpc.Name != util.DefaultVpc && vpc.Spec.EnableBfd && subnet.Spec.EnableEcmp {
				custVpcEnableExternalEcmp = true
			}
		}
	}

	if vpc.Spec.EnableExternal || vpc.Status.EnableExternal {
		if err = c.handleUpdateVpcExternal(cachedVpc, custVpcEnableExternalEcmp, externalSubnetExist, externalSubnetGW); err != nil {
			klog.Errorf("failed to handle update external subnet for vpc %s, %v", key, err)
			return err
		}
	}

	bfdPortName, bfdPortNodes, err := c.reconcileVpcBfdLRP(vpc)
	if err != nil {
		klog.Error(err)
		return err
	}
	if vpc.Spec.BFDPort == nil || !vpc.Spec.BFDPort.Enabled {
		vpc.Status.BFDPort = fabricv1.BFDPortStatus{}
	} else {
		vpc.Status.BFDPort = fabricv1.BFDPortStatus{
			Name:  bfdPortName,
			IP:    strings.Join(util.SplitTrimmed(vpc.Spec.BFDPort.IP, ","), ","),
			Nodes: bfdPortNodes,
		}
	}
	desiredStatus := vpc.Status
	err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current, err := c.config.FabricClient.FabricV1().Vpcs().Get(context.Background(), key, metav1.GetOptions{})
		if err != nil {
			return err
		}
		newVpc := current.DeepCopy()
		merged := desiredStatus
		merged.EnableExternal = newVpc.Status.EnableExternal
		merged.EnableBfd = newVpc.Status.EnableBfd
		merged.ExtraExternalSubnets = newVpc.Status.ExtraExternalSubnets
		newVpc.Status = merged
		_, err = c.config.FabricClient.FabricV1().Vpcs().UpdateStatus(context.Background(), newVpc, metav1.UpdateOptions{})
		return err
	})
	if err != nil {
		klog.Error(err)
		return err
	}

	return nil
}

func (c *Controller) handleUpdateVpcExternal(vpc *fabricv1.Vpc, custVpcEnableExternalEcmp, defaultExternalSubnetExist bool, externalSubnetGW string) error {
	if !vpc.Spec.EnableExternal && !vpc.Status.EnableExternal {
		return nil
	}

	if vpc.Spec.EnableExternal && !defaultExternalSubnetExist && vpc.Spec.ExtraExternalSubnets == nil {
		err := fmt.Errorf("failed to get external subnet for enable external vpc %s", vpc.Name)
		klog.Error(err)
		return err
	}

	if err := c.reconcileVpcExternalSubnetConnections(vpc, defaultExternalSubnetExist); err != nil {
		return err
	}

	if err := c.reconcileVpcExternalGatewayChassis(vpc); err != nil {
		klog.Errorf("failed to reconcile external gateway chassis for vpc %s: %v", vpc.Name, err)
		return err
	}

	if err := c.reconcileVpcExternalGarp(vpc); err != nil {
		klog.Errorf("failed to reconcile gateway failover announcements for vpc %s: %v", vpc.Name, err)
		return err
	}

	if err := c.reconcileVpcDynamicRoutingLrpOptions(vpc); err != nil {
		klog.Errorf("failed to reconcile dynamic routing lrp options for vpc %s: %v", vpc.Name, err)
		return err
	}

	if vpc.Spec.EnableBfd && vpc.Name != util.DefaultVpc && defaultExternalSubnetExist {
		lrpEipName := fmt.Sprintf("%s-%s", vpc.Name, c.config.ExternalGatewaySwitch)
		v4ExtGw, _ := util.SplitStringIP(externalSubnetGW)

		if _, err := c.OVNNbClient.CreateBFD(lrpEipName, v4ExtGw, c.config.BfdMinRx, c.config.BfdMinTx, c.config.BfdDetectMult, nil); err != nil {
			klog.Error(err)
			return err
		}

		if custVpcEnableExternalEcmp {
			klog.Infof("remove normal static ecmp route for vpc %s", vpc.Name)

			if err := c.reconcileCustomVpcDelNormalStaticRoute(vpc.Name); err != nil {
				klog.Errorf("failed to reconcile del vpc %q normal static route", vpc.Name)
				return err
			}
		}
	}

	if !vpc.Spec.EnableBfd && vpc.Status.EnableBfd {
		lrpEipName := fmt.Sprintf("%s-%s", vpc.Name, c.config.ExternalGatewaySwitch)
		if err := c.OVNNbClient.DeleteBFDByDstIP(lrpEipName, ""); err != nil {
			klog.Error(err)
			return err
		}
		if err := c.handleDeleteVpcStaticRoute(vpc.Name); err != nil {
			klog.Errorf("failed to delete bfd route for vpc %s, error %v", vpc.Name, err)
			return err
		}
	}

	if err := c.updateVpcExternalStatus(vpc.Name); err != nil {
		klog.Errorf("failed to update vpc external subnets status, %v", err)
		return err
	}
	return nil
}

func (c *Controller) reconcileVpcBfdLRP(vpc *fabricv1.Vpc) (string, []string, error) {
	portName := "bfd@" + vpc.Name
	if vpc.Spec.BFDPort == nil || !vpc.Spec.BFDPort.Enabled {
		if err := c.OVNNbClient.DeleteLogicalRouterPort(portName); err != nil {
			err = fmt.Errorf("failed to delete BFD LRP %s: %w", portName, err)
			klog.Error(err)
			return portName, nil, err
		}
		if err := c.OVNNbClient.DeleteHAChassisGroup(portName); err != nil {
			err = fmt.Errorf("failed to delete HA chassis group %s: %w", portName, err)
			klog.Error(err)
			return portName, nil, err
		}
		return portName, nil, nil
	}

	var err error
	chassisCount := 3
	selector := labels.Everything()
	if vpc.Spec.BFDPort.NodeSelector != nil {
		chassisCount = math.MaxInt
		if selector, err = metav1.LabelSelectorAsSelector(vpc.Spec.BFDPort.NodeSelector); err != nil {
			err = fmt.Errorf("failed to parse node selector %q: %w", vpc.Spec.BFDPort.NodeSelector.String(), err)
			klog.Error(err)
			return portName, nil, err
		}
	}

	nodes, err := c.nodesLister.List(selector)
	if err != nil {
		err = fmt.Errorf("failed to list nodes with selector %q: %w", vpc.Spec.BFDPort.NodeSelector, err)
		klog.Error(err)
		return portName, nil, err
	}
	// the order gives the priorities, and the lister has a random one
	slices.SortFunc(nodes, func(a, b *v1.Node) int { return strings.Compare(a.Name, b.Name) })
	if len(nodes) == 0 {
		klog.Warningf("no nodes found by selector %q for BFD LRP %s, clearing HA chassis group", selector.String(), portName)
	}

	nodeNames := make([]string, 0, len(nodes))
	chassisCount = min(chassisCount, len(nodes))
	chassisNames := make([]string, 0, chassisCount)
	// a node without a chassis must not block the others which can take its place
	var chassisErr error
	for _, node := range nodes {
		if len(chassisNames) == chassisCount {
			break
		}
		chassis, err := c.OVNSbClient.GetChassisByHost(node.Name)
		if err != nil {
			chassisErr = fmt.Errorf("failed to get chassis of node %s: %w", node.Name, err)
			klog.Error(chassisErr)
			// a selector names the members, without one another node takes the place
			if vpc.Spec.BFDPort.NodeSelector != nil {
				return portName, nil, chassisErr
			}
			continue
		}
		chassisNames = append(chassisNames, chassis.Name)
		nodeNames = append(nodeNames, node.Name)
	}
	if len(chassisNames) == 0 && chassisErr != nil {
		return portName, nil, chassisErr
	}

	networks := util.SplitTrimmed(vpc.Spec.BFDPort.IP, ",")
	if err = c.OVNNbClient.CreateLogicalRouterPort(vpc.Name, portName, "", networks); err != nil {
		klog.Error(err)
		return portName, nil, err
	}
	if err = c.OVNNbClient.UpdateLogicalRouterPortNetworks(portName, networks); err != nil {
		klog.Error(err)
		return portName, nil, err
	}
	if err = c.OVNNbClient.UpdateLogicalRouterPortOptions(portName, map[string]string{"bfd-only": "true"}); err != nil {
		klog.Error(err)
		return portName, nil, err
	}
	if err = c.OVNNbClient.CreateHAChassisGroup(portName, chassisNames, map[string]string{"lrp": portName}); err != nil {
		klog.Error(err)
		return portName, nil, err
	}
	if err = c.OVNNbClient.SetLogicalRouterPortHAChassisGroup(portName, portName); err != nil {
		klog.Error(err)
		return portName, nil, err
	}

	return portName, nodeNames, nil
}

func (c *Controller) addPolicyRouteToVpc(vpcName string, policy *fabricv1.PolicyRoute, externalIDs map[string]string) error {
	var (
		nextHops []string
		err      error
	)

	if policy.NextHopIP != "" {
		nextHops = util.SplitTrimmed(policy.NextHopIP, ",")
	}

	if err = c.OVNNbClient.AddLogicalRouterPolicy(vpcName, policy.Priority, policy.Match, string(policy.Action), nextHops, nil, externalIDs); err != nil {
		klog.Errorf("add policy route to vpc %s failed, %v", vpcName, err)
		return err
	}
	return nil
}

func buildExternalIDsMapKey(match, action string, priority int) string {
	return fmt.Sprintf("%s-%s-%d", match, action, priority)
}

func (c *Controller) batchAddPolicyRouteToVpc(name string, policies []*fabricv1.PolicyRoute, externalIDs map[string]map[string]string) error {
	if len(policies) == 0 {
		return nil
	}
	start := time.Now()
	routerPolicies := make([]*ovnnb.LogicalRouterPolicy, 0, len(policies))
	for _, policy := range policies {
		var nextHops []string
		if policy.NextHopIP != "" {
			nextHops = util.SplitTrimmed(policy.NextHopIP, ",")
		}
		routerPolicies = append(routerPolicies, &ovnnb.LogicalRouterPolicy{
			Priority:    policy.Priority,
			Nexthops:    nextHops,
			Action:      string(policy.Action),
			Match:       policy.Match,
			ExternalIDs: externalIDs[buildExternalIDsMapKey(policy.Match, string(policy.Action), policy.Priority)],
		})
	}

	if err := c.OVNNbClient.BatchAddLogicalRouterPolicy(name, routerPolicies...); err != nil {
		klog.Errorf("batch add policy route to vpc %s failed, %v", name, err)
		return err
	}
	klog.Infof("take to %v batch add policy route to vpc %s policies %d", time.Since(start), name, len(policies))
	return nil
}

func (c *Controller) deletePolicyRouteFromVpc(vpcName string, priority int, match string) error {
	if err := c.OVNNbClient.DeleteLogicalRouterPolicy(vpcName, priority, match); err != nil {
		klog.Error(err)
		return err
	}
	return nil
}

func (c *Controller) batchDeletePolicyRouteFromVpc(name string, policies []*fabricv1.PolicyRoute) error {
	start := time.Now()
	routerPolicies := make([]*ovnnb.LogicalRouterPolicy, 0, len(policies))
	for _, policy := range policies {
		routerPolicies = append(routerPolicies, &ovnnb.LogicalRouterPolicy{
			Priority: policy.Priority,
			Match:    policy.Match,
		})
	}

	if err := c.OVNNbClient.BatchDeleteLogicalRouterPolicy(name, routerPolicies); err != nil {
		return err
	}
	klog.V(3).Infof("take to %v batch delete policy route from vpc %s policies %d", time.Since(start), name, len(policies))
	return nil
}

func (c *Controller) addStaticRouteToVpc(name string, route *fabricv1.StaticRoute) error {
	externalIDs := map[string]string{"vendor": util.VendorTag}
	if route.BfdID != "" {
		klog.Infof("vpc %s add static ecmp route: %+v", name, route)
		if err := c.OVNNbClient.AddLogicalRouterStaticRoute(
			name, route.RouteTable, convertPolicy(route.Policy), route.CIDR, &route.BfdID, externalIDs, route.NextHopIP,
		); err != nil {
			klog.Errorf("failed to add bfd static route to vpc %s , %v", name, err)
			return err
		}
	} else {
		klog.Infof("vpc %s add static route: %+v", name, route)
		if err := c.OVNNbClient.AddLogicalRouterStaticRoute(
			name, route.RouteTable, convertPolicy(route.Policy), route.CIDR, nil, externalIDs, route.NextHopIP,
		); err != nil {
			klog.Errorf("failed to add normal static route to vpc %s , %v", name, err)
			return err
		}
	}
	return nil
}

func (c *Controller) deleteStaticRouteFromVpc(name, table, cidr, nextHop string, policy fabricv1.RoutePolicy) error {
	var (
		policyStr string
		err       error
	)

	policyStr = convertPolicy(policy)
	if err = c.OVNNbClient.DeleteLogicalRouterStaticRoute(name, &table, &policyStr, cidr, nextHop); err != nil {
		klog.Errorf("del vpc %s static route failed, %v", name, err)
		return err
	}

	return nil
}

func (c *Controller) batchDeleteStaticRouteFromVpc(name string, staticRoutes []*fabricv1.StaticRoute) error {
	start := time.Now()
	routeCount := len(staticRoutes)
	delRoutes := make([]*ovnnb.LogicalRouterStaticRoute, 0, routeCount)
	for _, sr := range staticRoutes {
		policyStr := convertPolicy(sr.Policy)
		newRoute := &ovnnb.LogicalRouterStaticRoute{
			RouteTable: sr.RouteTable,
			Nexthop:    sr.NextHopIP,
			Policy:     &policyStr,
			IPPrefix:   sr.CIDR,
		}
		delRoutes = append(delRoutes, newRoute)
	}
	if err := c.OVNNbClient.BatchDeleteLogicalRouterStaticRoute(name, delRoutes); err != nil {
		klog.Errorf("batch del vpc %s static route %d failed, %v", name, routeCount, err)
		return err
	}
	klog.V(3).Infof("take to %v batch delete static route from vpc %s static routes %d", time.Since(start), name, len(delRoutes))
	return nil
}

func diffPolicyRouteWithExisted(exists, target []*fabricv1.PolicyRoute) ([]*fabricv1.PolicyRoute, []*fabricv1.PolicyRoute) {
	var (
		dels, adds []*fabricv1.PolicyRoute
		existsMap  map[string]*fabricv1.PolicyRoute
		key        string
		ok         bool
	)

	existsMap = make(map[string]*fabricv1.PolicyRoute, len(exists))
	for _, item := range exists {
		existsMap[getPolicyRouteItemKey(item)] = item
	}

	for _, item := range target {
		key = getPolicyRouteItemKey(item)

		if _, ok = existsMap[key]; ok {
			delete(existsMap, key)
		} else {
			adds = append(adds, item)
		}
	}

	for _, item := range existsMap {
		dels = append(dels, item)
	}
	return dels, adds
}

func diffPolicyRouteWithLogical(exists []*ovnnb.LogicalRouterPolicy, target []*fabricv1.PolicyRoute) ([]*fabricv1.PolicyRoute, []*fabricv1.PolicyRoute) {
	var (
		dels, adds []*fabricv1.PolicyRoute
		existsMap  map[string]*fabricv1.PolicyRoute
		key        string
		ok         bool
	)
	existsMap = make(map[string]*fabricv1.PolicyRoute, len(exists))

	for _, item := range exists {
		if item.ExternalIDs["subnet"] != "" || netapi.Owned(item.ExternalIDs) ||
			item.ExternalIDs["isU2ORoutePolicy"] == "true" {
			continue
		}
		policy := &fabricv1.PolicyRoute{
			Priority:  item.Priority,
			Match:     item.Match,
			Action:    fabricv1.PolicyRouteAction(item.Action),
			NextHopIP: getLogicalPolicyNextHopKey(item),
		}
		existsMap[getPolicyRouteItemKey(policy)] = policy
	}

	for _, item := range target {
		key = getPolicyRouteItemKey(item)

		if _, ok = existsMap[key]; ok {
			delete(existsMap, key)
		} else {
			adds = append(adds, item)
		}
	}

	for _, item := range existsMap {
		dels = append(dels, item)
	}
	return dels, adds
}

func getPolicyRouteItemKey(item *fabricv1.PolicyRoute) (key string) {
	return fmt.Sprintf("%d:%s:%s:%s", item.Priority, item.Match, item.Action, normalizePolicyRouteNextHops(item.NextHopIP))
}

func getLogicalPolicyNextHopKey(item *ovnnb.LogicalRouterPolicy) string {
	if len(item.Nexthops) > 0 {
		return normalizePolicyRouteNextHops(strings.Join(item.Nexthops, ","))
	}
	if item.Nexthop != nil {
		return normalizePolicyRouteNextHops(*item.Nexthop)
	}
	return ""
}

func normalizePolicyRouteNextHops(nextHopIP string) string {
	if nextHopIP == "" {
		return ""
	}

	nextHops := make([]string, 0)
	for nextHop := range strings.SplitSeq(nextHopIP, ",") {
		nextHop = strings.TrimSpace(nextHop)
		if nextHop != "" {
			nextHops = append(nextHops, nextHop)
		}
	}
	if len(nextHops) == 0 {
		return ""
	}

	slices.Sort(nextHops)
	return strings.Join(nextHops, ",")
}

func diffStaticRoute(exist []*ovnnb.LogicalRouterStaticRoute, target []*fabricv1.StaticRoute) (routeNeedDel, routeNeedAdd []*fabricv1.StaticRoute) {
	existRouteMap := make(map[string]*fabricv1.StaticRoute, len(exist))
	for _, item := range exist {
		if netapi.Owned(item.ExternalIDs) {
			continue
		}
		policy := fabricv1.PolicyDst
		if item.Policy != nil && *item.Policy == ovnnb.LogicalRouterStaticRoutePolicySrcIP {
			policy = fabricv1.PolicySrc
		}
		route := &fabricv1.StaticRoute{
			Policy:     policy,
			CIDR:       item.IPPrefix,
			NextHopIP:  item.Nexthop,
			RouteTable: item.RouteTable,
			ECMPMode:   util.StaticRouteBfdEcmp,
		}
		if item.BFD != nil {
			route.BfdID = *item.BFD
		}
		existRouteMap[getStaticRouteItemKey(route)] = route
	}

	for _, item := range target {
		key := getStaticRouteItemKey(item)
		if _, ok := existRouteMap[key]; ok {
			delete(existRouteMap, key)
		} else {
			routeNeedAdd = append(routeNeedAdd, item)
		}
	}
	for _, item := range existRouteMap {
		routeNeedDel = append(routeNeedDel, item)
	}
	return routeNeedDel, routeNeedAdd
}

func getStaticRouteItemKey(item *fabricv1.StaticRoute) string {
	var key string
	if item.Policy == fabricv1.PolicyDst {
		key = fmt.Sprintf("%s:dst:%s=>%s", item.RouteTable, item.CIDR, item.NextHopIP)
	} else {
		key = fmt.Sprintf("%s:src:%s=>%s", item.RouteTable, item.CIDR, item.NextHopIP)
	}
	return key
}

func (c *Controller) formatVpc(vpc *fabricv1.Vpc) (*fabricv1.Vpc, error) {
	var changed bool
	for _, item := range vpc.Spec.StaticRoutes {
		if item.Policy == "" {
			item.Policy = fabricv1.PolicyDst
			changed = true
		}
		if item.Policy != fabricv1.PolicyDst && item.Policy != fabricv1.PolicySrc {
			return nil, fmt.Errorf("unknown policy type: %q", item.Policy)
		}

		if strings.Contains(item.CIDR, "/") {
			if _, _, err := net.ParseCIDR(item.CIDR); err != nil {
				return nil, fmt.Errorf("invalid cidr %q: %w", item.CIDR, err)
			}
		} else if ip := net.ParseIP(item.CIDR); ip == nil {
			return nil, fmt.Errorf("invalid ip %q", item.CIDR)
		}

		if ip := net.ParseIP(item.NextHopIP); ip == nil {
			return nil, fmt.Errorf("invalid next hop ip %q", item.NextHopIP)
		}
	}

	for _, route := range vpc.Spec.PolicyRoutes {
		if route.Action != fabricv1.PolicyRouteActionReroute {
			if route.NextHopIP != "" {
				route.NextHopIP = ""
				changed = true
			}
		} else {
			for ipStr := range strings.SplitSeq(route.NextHopIP, ",") {
				if ip := net.ParseIP(ipStr); ip == nil {
					err := fmt.Errorf("invalid next hop ips: %s", route.NextHopIP)
					klog.Error(err)
					return nil, err
				}
			}
		}
	}

	if vpc.DeletionTimestamp.IsZero() && !slices.Contains(vpc.GetFinalizers(), util.FabricControllerFinalizer) {
		controllerutil.AddFinalizer(vpc, util.FabricControllerFinalizer)
		changed = true
	}

	if !vpc.DeletionTimestamp.IsZero() && len(vpc.Status.Subnets) == 0 {
		controllerutil.RemoveFinalizer(vpc, util.LegacyControllerFinalizer)
		controllerutil.RemoveFinalizer(vpc, util.FabricControllerFinalizer)
		changed = true
	}

	if changed {
		newVpc, err := c.config.FabricClient.FabricV1().Vpcs().Update(context.Background(), vpc, metav1.UpdateOptions{})
		if err != nil {
			klog.Errorf("failed to update vpc %s: %v", vpc.Name, err)
			return nil, err
		}
		return newVpc, nil
	}

	return vpc, nil
}

func convertPolicies(list []*fabricv1.PolicyRoute) string {
	if list == nil {
		return ""
	}

	var (
		res []byte
		err error
	)

	if res, err = json.Marshal(list); err != nil {
		klog.Errorf("failed to serialize policy routes %v , reason : %v", list, err)
		return ""
	}
	return string(res)
}

func reversePolicies(origin string) []*fabricv1.PolicyRoute {
	if origin == "" {
		return nil
	}

	var (
		list []*fabricv1.PolicyRoute
		err  error
	)

	if err = json.Unmarshal([]byte(origin), &list); err != nil {
		klog.Errorf("failed to deserialize policy routes %v , reason : %v", list, err)
		return nil
	}
	return list
}

func convertPolicy(origin fabricv1.RoutePolicy) string {
	if origin == fabricv1.PolicyDst {
		return ovnnb.LogicalRouterStaticRoutePolicyDstIP
	}
	return ovnnb.LogicalRouterStaticRoutePolicySrcIP
}

func reversePolicy(origin ovnnb.LogicalRouterStaticRoutePolicy) fabricv1.RoutePolicy {
	if origin == ovnnb.LogicalRouterStaticRoutePolicyDstIP {
		return fabricv1.PolicyDst
	}
	return fabricv1.PolicySrc
}

func (c *Controller) getVpcSubnets(vpc *fabricv1.Vpc) (subnets []string, defaultSubnet string, err error) {
	subnets = []string{}
	allSubnets, err := c.subnetsLister.List(labels.Everything())
	if err != nil {
		klog.Error(err)
		return nil, "", err
	}

	for _, subnet := range allSubnets {
		if subnet.Spec.Vpc != vpc.Name || !subnet.DeletionTimestamp.IsZero() || !isOvnSubnet(subnet) {
			continue
		}

		subnets = append(subnets, subnet.Name)
		if subnet.Spec.Default {
			defaultSubnet = subnet.Name
		}

		if vpc.Name != util.DefaultVpc && vpc.Spec.DefaultSubnet != "" && vpc.Spec.DefaultSubnet == subnet.Name {
			defaultSubnet = vpc.Spec.DefaultSubnet
		}
	}
	sort.Strings(subnets)
	return subnets, defaultSubnet, err
}

func (c *Controller) createVpcRouter(vpc *fabricv1.Vpc, learnFromARPRequest bool) error {
	lr := vpc.Name
	if err := c.OVNNbClient.CreateLogicalRouter(lr); err != nil {
		klog.Errorf("create logical router %s failed: %v", lr, err)
		return err
	}

	vpcRouter, err := c.OVNNbClient.GetLogicalRouter(lr, false)
	if err != nil {
		klog.Errorf("get logical router %s failed: %v", lr, err)
		return err
	}

	lrOptions := map[string]string{
		"mac_binding_age_threshold": "300",
		"dynamic_neigh_routers":     "true",
	}
	if !learnFromARPRequest {
		lrOptions["always_learn_from_arp_request"] = "false"
	}
	if dr := vpc.Spec.DynamicRouting; dr.IsEnabled() {
		lrOptions["dynamic-routing"] = "true"
		if dr.LocalOnly {
			lrOptions["dynamic-routing-redistribute-local-only"] = "true"
		}
		if dr.VrfName != "" {
			lrOptions["dynamic-routing-vrf-name"] = dr.VrfName
		}
		if dr.VrfID != 0 {
			lrOptions["dynamic-routing-vrf-id"] = strconv.FormatUint(uint64(dr.VrfID), 10)
		}
	}
	if !maps.Equal(vpcRouter.Options, lrOptions) {
		vpcRouter.Options = lrOptions
		if err = c.OVNNbClient.UpdateLogicalRouter(vpcRouter, &vpcRouter.Options); err != nil {
			klog.Errorf("failed to update options of logical router %s: %v", lr, err)
			return err
		}
	}

	return nil
}

func (c *Controller) deleteVpcRouter(lr string) error {
	return c.OVNNbClient.DeleteLogicalRouter(lr)
}

func vpcDynamicRoutingLrpOptions(vpc *fabricv1.Vpc, externalGatewaySwitch, lrpName string) map[string]string {
	options := map[string]string{
		"dynamic-routing-maintain-vrf": "",
		"dynamic-routing-redistribute": "",
	}

	dr := vpc.Spec.DynamicRouting
	if !dr.IsEnabled() {
		return options
	}

	subnet, ownedByVpc := strings.CutPrefix(lrpName, vpc.Name+"-")
	if dr.MaintainVrf && ownedByVpc && slices.Contains(vpcExternalSubnets(vpc, externalGatewaySwitch), subnet) {
		options["dynamic-routing-maintain-vrf"] = "true"
	}

	onVpcSubnet := ownedByVpc && slices.Contains(vpc.Status.Subnets, subnet)
	redistribute := make([]string, 0, len(dr.Redistribute))
	for _, t := range dr.Redistribute {
		if onVpcSubnet || (t != fabricv1.RedistributeNAT && t != fabricv1.RedistributeLB) {
			redistribute = append(redistribute, string(t))
		}
	}
	options["dynamic-routing-redistribute"] = strings.Join(redistribute, ",")

	return options
}

func (c *Controller) reconcileVpcDynamicRoutingLrpOptions(vpc *fabricv1.Vpc) error {
	lrps, err := c.OVNNbClient.ListLogicalRouterPorts(map[string]string{logicalRouterKey: vpc.Name}, nil)
	if err != nil {
		klog.Errorf("failed to list logical router ports of vpc %s: %v", vpc.Name, err)
		return err
	}

	for _, lrp := range lrps {
		options := vpcDynamicRoutingLrpOptions(vpc, c.config.ExternalGatewaySwitch, lrp.Name)
		if err := c.OVNNbClient.UpdateLogicalRouterPortOptions(lrp.Name, options); err != nil {
			klog.Errorf("failed to update dynamic routing options of lrp %s: %v", lrp.Name, err)
			return err
		}
	}

	return nil
}

func vpcExternalSubnets(vpc *fabricv1.Vpc, defaultSubnet string) []string {
	subnets := make([]string, 0, len(vpc.Spec.ExtraExternalSubnets)+1)
	if defaultSubnet != "" {
		subnets = append(subnets, defaultSubnet)
	}
	return append(subnets, vpc.Spec.ExtraExternalSubnets...)
}

// gatewayCandidate is a chassis of an external gateway node and whether the
// node lost the uplink of the provider network of the external subnet.
type gatewayCandidate struct {
	chassis    string
	uplinkDown bool
}

// orderGatewayChassises returns the gateway chassis of an external subnet
// of a VPC from the highest priority down. The order spreads the VPCs over
// the gateway nodes; a node whose provider uplink is down goes last, so OVN,
// whose gateway priorities are preemptive, moves the gateway to a node that
// still reaches the provider network. The node stays a member: when every
// node lost its uplink the order is the usual one.
func orderGatewayChassises(vpcName string, candidates []gatewayCandidate) []string {
	sorted := slices.Clone(candidates)
	sort.Slice(sorted, func(i, j int) bool {
		return util.Sha256Hash([]byte(vpcName+sorted[i].chassis)) < util.Sha256Hash([]byte(vpcName+sorted[j].chassis))
	})
	sort.SliceStable(sorted, func(i, j int) bool {
		return !sorted[i].uplinkDown && sorted[j].uplinkDown
	})
	chassises := make([]string, 0, len(sorted))
	for _, candidate := range sorted {
		chassises = append(chassises, candidate.chassis)
	}
	return chassises
}

// externalSubnetProviderNetwork returns the provider network that carries an
// external subnet, or "" when it is not known.
func (c *Controller) externalSubnetProviderNetwork(subnetName string) string {
	subnet, err := c.subnetsLister.Get(subnetName)
	if err != nil || subnet.Spec.Vlan == "" {
		return ""
	}
	vlan, err := c.vlansLister.Get(subnet.Spec.Vlan)
	if err != nil {
		return ""
	}
	return vlan.Spec.Provider
}

func (c *Controller) externalGatewayChassises(vpcName, subnet string) ([]string, error) {
	gwNodes, err := c.nodesLister.List(externalGatewayNodeSelector)
	if err != nil {
		return nil, fmt.Errorf("failed to list external gw nodes: %w", err)
	}

	uplinkLabel := ""
	if pn := c.externalSubnetProviderNetwork(subnet); pn != "" {
		uplinkLabel = fmt.Sprintf(util.ProviderNetworkUplinkDownTemplate, pn)
	}
	candidates := make([]gatewayCandidate, 0, len(gwNodes))
	for _, gwNode := range gwNodes {
		annoChassisName := gwNode.Annotations[util.ChassisAnnotation]
		if annoChassisName == "" {
			klog.Warningf("node %s has no chassis annotation, fabric-cni not ready", gwNode.Name)
			continue
		}
		chassis, err := c.OVNSbClient.GetChassis(annoChassisName, false)
		if err != nil {
			return nil, fmt.Errorf("failed to get chassis %s of node %s: %w", annoChassisName, gwNode.Name, err)
		}
		uplinkDown := uplinkLabel != "" && gwNode.Labels[uplinkLabel] == "true"
		if uplinkDown {
			klog.Warningf("node %s lost the provider uplink of external subnet %s, lowering its gateway priority for vpc %s", gwNode.Name, subnet, vpcName)
		}
		held := gwNode.Labels[util.GatewayHoldLabel] != ""
		if held {
			klog.Infof("node %s has the gateway hold %q, lowering its gateway priority for vpc %s", gwNode.Name, gwNode.Labels[util.GatewayHoldLabel], vpcName)
		}
		if gwNode.Labels[util.BGPIsolatedLabel] == "true" {
			klog.Warningf("node %s has no established BGP session, lowering its gateway priority for vpc %s", gwNode.Name, vpcName)
			held = true
		}
		candidates = append(candidates, gatewayCandidate{chassis: chassis.Name, uplinkDown: uplinkDown || held})
	}
	return orderGatewayChassises(vpcName, candidates), nil
}

// bfdOwnsGatewayPriorities reports whether the BFD status handler manages
// the gateway chassis priorities of an external router port: only a port
// with BFD sessions. Fabric creates them on the port of the default external
// subnet; a VPC with enableBfd whose port has none (the transit port of a
// VPC with dynamic routing) gets the priorities of the gateway order, so a
// node with uplink_down, the gateway hold or bgp-isolated goes last.
func (c *Controller) bfdOwnsGatewayPriorities(vpc *fabricv1.Vpc, lrpName string) (bool, error) {
	if !vpc.Spec.EnableBfd {
		return false, nil
	}
	bfds, err := c.OVNNbClient.ListBFDs(lrpName, "")
	if err != nil {
		return false, fmt.Errorf("failed to list the BFD sessions of lrp %s: %w", lrpName, err)
	}
	return len(bfds) != 0, nil
}

func (c *Controller) reconcileVpcExternalGatewayChassis(vpc *fabricv1.Vpc) error {
	if !vpc.Spec.EnableExternal {
		return nil
	}

	gwNodes, err := c.nodesLister.List(externalGatewayNodeSelector)
	if err != nil {
		klog.Errorf("failed to list external gw nodes: %v", err)
		return err
	}
	for _, subnet := range vpcExternalSubnets(vpc, c.config.ExternalGatewaySwitch) {
		chassises, err := c.externalGatewayChassises(vpc.Name, subnet)
		if err != nil {
			klog.Error(err)
			return err
		}
		if len(chassises) == 0 {
			if len(gwNodes) != 0 {
				klog.Warningf("no external gw node of vpc %s has a chassis yet, keeping the current gateway chassis", vpc.Name)
				return nil
			}
			klog.Warningf("no node carries the %s label, clearing the gateway chassis of vpc %s", util.ExGatewayLabel, vpc.Name)
		}
		lrpName := fmt.Sprintf("%s-%s", vpc.Name, subnet)
		exists, err := c.OVNNbClient.LogicalRouterPortExists(lrpName)
		if err != nil {
			klog.Error(err)
			return err
		}
		if !exists {
			continue
		}
		membersOnly, err := c.bfdOwnsGatewayPriorities(vpc, lrpName)
		if err != nil {
			return err
		}
		if membersOnly {
			err = c.OVNNbClient.UpdateGatewayChassisMembers(lrpName, chassises)
		} else {
			err = c.OVNNbClient.UpdateGatewayChassises(lrpName, chassises)
		}
		if err != nil {
			klog.Errorf("failed to update gateway chassis of lrp %s: %v", lrpName, err)
			return err
		}
	}
	return nil
}

// vpcAnnouncesNatAddressesOnFailover reports whether the switch ports that
// peer with the external gateway ports of a VPC send gratuitous ARPs for the
// VPC's NAT addresses. That is the case in l2 mode: the EIP, FIP and SNAT
// addresses live on the external VLAN, and after a gateway failover the ToR
// switches must learn their new location at once instead of after their FDB
// ages out. A VPC with dynamic routing announces its addresses with BGP and is
// left alone.
func vpcAnnouncesNatAddressesOnFailover(vpc *fabricv1.Vpc) bool {
	return !vpc.Spec.DynamicRouting.IsEnabled()
}

// reconcileVpcExternalGarp sets the failover announcement on every external
// switch port of the VPC. It runs on every VPC sync, so routers created by an
// older release get the option at the first sync after the upgrade.
func (c *Controller) reconcileVpcExternalGarp(vpc *fabricv1.Vpc) error {
	if !vpc.Spec.EnableExternal {
		return nil
	}
	announce := vpcAnnouncesNatAddressesOnFailover(vpc)
	for _, subnet := range vpcExternalSubnets(vpc, c.config.ExternalGatewaySwitch) {
		lspName := fmt.Sprintf("%s-%s", subnet, vpc.Name)
		if err := c.OVNNbClient.SetGatewayLogicalSwitchPortGarp(lspName, announce); err != nil {
			klog.Errorf("failed to set gateway announcement on lsp %s: %v", lspName, err)
			return err
		}
	}
	return nil
}

func (c *Controller) reconcileVpcExternalSubnetConnections(vpc *fabricv1.Vpc, defaultExternalSubnetExist bool) error {
	defaultSubnet := c.config.ExternalGatewaySwitch
	defaultConnected, err := c.OVNNbClient.LogicalRouterPortExists(fmt.Sprintf("%s-%s", vpc.Name, defaultSubnet))
	if err != nil {
		klog.Error(err)
		return err
	}
	connect, disconnect := planVpcExternalSubnetChanges(vpc, defaultSubnet, defaultExternalSubnetExist, defaultConnected)
	for _, subnet := range disconnect {
		klog.Infof("disconnect external subnet %s from vpc %s", subnet, vpc.Name)
		if err := c.handleDelVpcExternalSubnet(vpc.Name, subnet); err != nil {
			klog.Errorf("failed to delete external subnet %s connection for vpc %s, error %v", subnet, vpc.Name, err)
			return err
		}
	}
	for _, subnet := range connect {
		klog.Infof("connect external subnet %s with vpc %s", subnet, vpc.Name)
		if err := c.handleAddVpcExternalSubnet(vpc.Name, subnet); err != nil {
			klog.Errorf("failed to add external subnet %s connection for vpc %s, error %v", subnet, vpc.Name, err)
			return err
		}
	}
	return nil
}

func planVpcExternalSubnetChanges(vpc *fabricv1.Vpc, defaultSubnet string, defaultExists, defaultConnected bool) (connect, disconnect []string) {
	wantDefault := vpc.Spec.EnableExternal && defaultExists && len(vpc.Spec.ExtraExternalSubnets) == 0
	hadDefault := vpc.Status.EnableExternal && len(vpc.Status.ExtraExternalSubnets) == 0
	if wantDefault && !hadDefault {
		connect = append(connect, defaultSubnet)
	}
	// A list may name the default subnet. The port that the router has then stays, so
	// that no address on it moves.
	listed := vpc.Spec.EnableExternal && slices.Contains(vpc.Spec.ExtraExternalSubnets, defaultSubnet)
	if !wantDefault && !listed && defaultConnected {
		disconnect = append(disconnect, defaultSubnet)
	}

	var wantExtra []string
	if vpc.Spec.EnableExternal {
		wantExtra = vpc.Spec.ExtraExternalSubnets
	}
	var haveExtra []string
	if vpc.Status.EnableExternal {
		haveExtra = vpc.Status.ExtraExternalSubnets
	}
	for _, subnet := range wantExtra {
		if !slices.Contains(haveExtra, subnet) && (subnet != defaultSubnet || !defaultConnected) {
			connect = append(connect, subnet)
		}
	}
	for _, subnet := range haveExtra {
		if !slices.Contains(wantExtra, subnet) {
			disconnect = append(disconnect, subnet)
		}
	}
	return connect, disconnect
}

func (c *Controller) handleAddVpcExternalSubnet(key, subnet string) error {
	cachedSubnet, err := c.subnetsLister.Get(subnet)
	if err != nil {
		klog.Error(err)
		return err
	}
	lrpEipName := fmt.Sprintf("%s-%s", key, subnet)
	cachedEip, err := c.ovnEipsLister.Get(lrpEipName)
	var needCreateEip bool
	if err != nil {
		if !k8serrors.IsNotFound(err) {
			klog.Error(err)
			return err
		}
		needCreateEip = true
	}
	var v4ip, v6ip, mac string
	klog.V(3).Infof("create vpc lrp eip %s", lrpEipName)
	if needCreateEip {
		if v4ip, v6ip, mac, err = c.acquireIPAddress(subnet, lrpEipName, lrpEipName); err != nil {
			klog.Errorf("failed to acquire ip address for lrp eip %s, %v", lrpEipName, err)
			return err
		}
		if err := c.createOrUpdateOvnEipCR(lrpEipName, subnet, v4ip, v6ip, mac, util.OvnEipTypeLRP); err != nil {
			klog.Errorf("failed to create ovn eip for lrp %s: %v", lrpEipName, err)
			return err
		}
	} else {
		v4ip = cachedEip.Spec.V4Ip
		v6ip = cachedEip.Spec.V6Ip
		mac = cachedEip.Spec.MacAddress
	}
	if (v4ip == "" && v6ip == "") || mac == "" {
		err := fmt.Errorf("lrp '%s' ip or mac should not be empty", lrpEipName)
		klog.Error(err)
		return err
	}
	chassises, err := c.externalGatewayChassises(key, subnet)
	if err != nil {
		klog.Error(err)
		return err
	}
	if len(chassises) == 0 {
		err := errors.New("no external gw nodes")
		klog.Error(err)
		return err
	}

	ipCidr, err := util.GetIPAddrWithMask(util.GetStringIP(v4ip, v6ip), cachedSubnet.Spec.CIDRBlock)
	if err != nil {
		klog.Error(err)
		return err
	}
	lspName := fmt.Sprintf("%s-%s", subnet, key)
	lrpName := fmt.Sprintf("%s-%s", key, subnet)

	if err := c.OVNNbClient.CreateLogicalPatchPort(subnet, key, lspName, lrpName, ipCidr, mac, chassises...); err != nil {
		klog.Errorf("failed to connect router '%s' to external: %v", key, err)
		return err
	}
	return nil
}

func (c *Controller) handleDeleteVpcStaticRoute(key string) error {
	vpc, err := c.vpcsLister.Get(key)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		klog.Errorf("failed to get vpc %s, %v", key, err)
		return err
	}
	needUpdate := false
	newStaticRoutes := make([]*fabricv1.StaticRoute, 0, len(vpc.Spec.StaticRoutes))
	for _, route := range vpc.Spec.StaticRoutes {
		if route.ECMPMode == util.StaticRouteBfdEcmp {
			needUpdate = true
			continue
		}
		newStaticRoutes = append(newStaticRoutes, route)
	}

	if needUpdate {
		vpc.Spec.StaticRoutes = newStaticRoutes
		if _, err = c.config.FabricClient.FabricV1().Vpcs().Update(context.Background(), vpc, metav1.UpdateOptions{}); err != nil {
			klog.Errorf("failed to update vpc spec static route %s, %v", vpc.Name, err)
			return err
		}
	}
	if err = c.patchVpcBfdStatus(vpc.Name); err != nil {
		klog.Errorf("failed to patch vpc %s, %v", vpc.Name, err)
		return err
	}
	return nil
}

func (c *Controller) handleDelVpcExternalSubnet(key, subnet string) error {
	lspName := fmt.Sprintf("%s-%s", subnet, key)
	lrpName := fmt.Sprintf("%s-%s", key, subnet)
	klog.Infof("delete vpc lrp %s", lrpName)
	if err := c.OVNNbClient.RemoveLogicalPatchPort(lspName, lrpName); err != nil {
		klog.Errorf("failed to disconnect router '%s' to external, %v", key, err)
		return err
	}
	if err := c.config.FabricClient.FabricV1().OvnEips().Delete(context.Background(), lrpName, metav1.DeleteOptions{}); err != nil {
		if !k8serrors.IsNotFound(err) {
			klog.Errorf("failed to delete ovn eip %s, %v", lrpName, err)
			return err
		}
	}
	if err := c.OVNNbClient.DeleteBFDByDstIP(lrpName, ""); err != nil {
		klog.Error(err)
		return err
	}
	return nil
}

func (c *Controller) patchVpcBfdStatus(key string) error {
	cachedVpc, err := c.vpcsLister.Get(key)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		klog.Errorf("failed to get vpc %s, %v", key, err)
		return err
	}

	if cachedVpc.Status.EnableBfd != cachedVpc.Spec.EnableBfd {
		status := cachedVpc.Status.DeepCopy()
		status.EnableExternal = cachedVpc.Spec.EnableExternal
		status.EnableBfd = cachedVpc.Spec.EnableBfd
		bytes, err := status.Bytes()
		if err != nil {
			klog.Errorf("failed to marshal vpc status: %v", err)
			return err
		}
		if _, err = c.config.FabricClient.FabricV1().Vpcs().Patch(context.Background(),
			cachedVpc.Name, types.MergePatchType, bytes, metav1.PatchOptions{}, "status"); err != nil {
			klog.Error(err)
			return err
		}
	}
	return nil
}

func (c *Controller) getRouteTablesByVpc(vpc *fabricv1.Vpc) map[string][]*fabricv1.StaticRoute {
	rtbs := make(map[string][]*fabricv1.StaticRoute)
	for _, route := range vpc.Spec.StaticRoutes {
		rtbs[route.RouteTable] = append(rtbs[route.RouteTable], route)
	}
	return rtbs
}

func (c *Controller) updateVpcExternalStatus(key string) error {
	cachedVpc, err := c.vpcsLister.Get(key)
	if err != nil {
		klog.Errorf("failed to get vpc %s, %v", key, err)
		return err
	}
	vpc := cachedVpc.DeepCopy()
	vpc.Status.EnableExternal = vpc.Spec.EnableExternal
	vpc.Status.EnableBfd = vpc.Spec.EnableBfd

	if vpc.Spec.EnableExternal {
		sort.Strings(vpc.Spec.ExtraExternalSubnets)
		vpc.Status.ExtraExternalSubnets = vpc.Spec.ExtraExternalSubnets
	} else {
		vpc.Status.ExtraExternalSubnets = nil
	}

	bytes, err := vpc.Status.Bytes()
	if err != nil {
		klog.Errorf("failed to get vpc bytes, %v", err)
		return err
	}
	if _, err = c.config.FabricClient.FabricV1().Vpcs().Patch(context.Background(),
		vpc.Name, types.MergePatchType, bytes, metav1.PatchOptions{}, "status"); err != nil {
		klog.Errorf("failed to patch vpc %s, %v", key, err)
		return err
	}

	return nil
}
