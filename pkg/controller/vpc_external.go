package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/handoff/route"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

func (c *Controller) handleUpdateVpcExternal(vpc *fabricv1.Vpc, defaultExternalSubnetExist bool, externalSubnetGW string) error {
	if !vpcHasExternal(vpc) {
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

	if err := c.ensureVpcExternalPorts(vpc); err != nil {
		klog.Errorf("failed to store the external ports of vpc %s: %v", vpc.Name, err)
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

// vpcHasExternal is true for a router that wants, has or still has to give back a port on
// an external subnet. A connect that failed leaves only the port in the status.
func vpcHasExternal(vpc *fabricv1.Vpc) bool {
	return vpc.Spec.EnableExternal || vpc.Status.EnableExternal || len(vpc.Status.ExternalPorts) != 0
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
	for _, port := range vpc.Status.ExternalPorts {
		wanted := slices.Contains(wantExtra, port.Subnet) || (wantDefault && port.Subnet == defaultSubnet)
		if !wanted && !slices.Contains(disconnect, port.Subnet) {
			disconnect = append(disconnect, port.Subnet)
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
	if err := c.checkHandoffAttachment(cachedSubnet, key); err != nil {
		return err
	}
	lrpName := fmt.Sprintf("%s-%s", key, subnet)
	vpc, err := c.config.FabricClient.FabricV1().Vpcs().Get(context.Background(), key, metav1.GetOptions{})
	if err != nil {
		klog.Error(err)
		return err
	}
	port, known, err := c.knownExternalPort(vpc, subnet)
	if err != nil {
		klog.Error(err)
		return err
	}
	if known {
		err = c.claimRouterPort(lrpName, subnet, port.IP, port.MAC)
	} else {
		var v4ip, v6ip string
		v4ip, v6ip, port.MAC, err = c.acquireIPAddress(subnet, lrpName, lrpName)
		port.Subnet, port.IP = subnet, util.GetStringIP(v4ip, v6ip)
	}
	if err != nil {
		klog.Errorf("failed to acquire ip address for lrp %s, %v", lrpName, err)
		return err
	}
	if port.IP == "" || port.MAC == "" {
		err := fmt.Errorf("lrp '%s' ip or mac should not be empty", lrpName)
		klog.Error(err)
		return err
	}
	// the address is stored before the port exists, so a restart between the two keeps it
	if err = c.recordVpcExternalPort(key, port); err != nil {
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

	ipCidr, err := util.GetIPAddrWithMask(port.IP, cachedSubnet.Spec.CIDRBlock)
	if err != nil {
		klog.Error(err)
		return err
	}
	lspName := fmt.Sprintf("%s-%s", subnet, key)

	if err := c.OVNNbClient.CreateLogicalPatchPort(subnet, key, lspName, lrpName, ipCidr, port.MAC, chassises...); err != nil {
		klog.Errorf("failed to connect router '%s' to external: %v", key, err)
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
	if err := c.deleteLegacyLrpEip(lrpName, subnet); err != nil {
		klog.Errorf("failed to delete ovn eip %s, %v", lrpName, err)
		return err
	}
	c.ipam.ReleaseAddressByPod(lrpName, subnet)
	// the Vpc may be gone, and then its status update queues nothing
	c.updateSubnetStatusQueue.Add(subnet)
	if err := c.removeVpcExternalPort(key, subnet); err != nil {
		klog.Errorf("failed to remove external port %s from vpc %s, %v", subnet, key, err)
		return err
	}
	if err := c.OVNNbClient.DeleteBFDByDstIP(lrpName, ""); err != nil {
		klog.Error(err)
		return err
	}
	return nil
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

func (c *Controller) natGatewayPort(vpcName, externalSubnet string) (string, error) {
	vpc, err := c.vpcsLister.Get(vpcName)
	if err != nil {
		klog.Errorf("failed to get vpc %s, %v", vpcName, err)
		return "", err
	}
	if target, ok := route.For(vpc.Name); ok {
		return c.handoffNATPort(vpc, externalSubnet, target)
	}
	routing := vpc.Spec.DynamicRouting
	if !routing.IsEnabled() || routing.ExternalSubnet == "" {
		return "", nil
	}
	if externalSubnet != "" && externalSubnet != routing.ExternalSubnet {
		lrp, err := c.OVNNbClient.GetLogicalRouterPort(fmt.Sprintf("%s-%s", vpc.Name, externalSubnet), true)
		if err != nil {
			klog.Errorf("failed to get gateway port of subnet %s for vpc %s, %v", externalSubnet, vpc.Name, err)
			return "", err
		}
		if lrp != nil {
			return lrp.UUID, nil
		}
		// Attached external legs reconcile asynchronously with NAT resources.
		// Falling back while this LRP is pending permanently scopes its SNAT
		// to the wrong leg, potentially conflicting with public-pool SNAT.
		if slices.Contains(vpc.Spec.ExtraExternalSubnets, externalSubnet) {
			return "", fmt.Errorf("gateway port %s-%s is not ready", vpc.Name, externalSubnet)
		}
	}
	lrpName := fmt.Sprintf("%s-%s", vpc.Name, routing.ExternalSubnet)
	lrp, err := c.OVNNbClient.GetLogicalRouterPort(lrpName, false)
	if err != nil {
		klog.Errorf("failed to get gateway port %s of vpc %s, %v", lrpName, vpc.Name, err)
		return "", err
	}
	return lrp.UUID, nil
}
