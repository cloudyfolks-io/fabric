package controller

import (
	"context"
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/util/retry"
	"k8s.io/klog/v2"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/ovs"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

// An OvnEip of type lrp kept the address of a router port before the status of the Vpc
// did. It is read without its Go type, to move the address over and to keep the ports
// of the others.
var ovnEipResource = fabricv1.SchemeGroupVersion.WithResource("ovn-eips")

// Read the spec, since the type label may be absent or stale on older objects.
func (c *Controller) legacyEips(ctx context.Context) ([]unstructured.Unstructured, error) {
	eips, err := c.config.DynamicClient.Resource(ovnEipResource).List(ctx, metav1.ListOptions{})
	if k8serrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list ovn eips: %w", err)
	}
	return eips.Items, nil
}

func vpcExternalPort(vpc *fabricv1.Vpc, subnet string) (fabricv1.VpcExternalPort, bool) {
	i := slices.IndexFunc(vpc.Status.ExternalPorts, func(p fabricv1.VpcExternalPort) bool { return p.Subnet == subnet })
	if i < 0 {
		return fabricv1.VpcExternalPort{}, false
	}
	return vpc.Status.ExternalPorts[i], true
}

// Keep restoreRouterPorts' precedence on every sync. A marked port can
// already be in use while Vpc status and the old EIP have yet to catch up.
func (c *Controller) knownExternalPort(vpc *fabricv1.Vpc, subnet string) (fabricv1.VpcExternalPort, bool, error) {
	if port, ok := vpcExternalPort(vpc, subnet); ok {
		return port, true, nil
	}
	name := vpc.Name + "-" + subnet
	lrp, err := c.OVNNbClient.GetLogicalRouterPort(name, true)
	if err != nil {
		return fabricv1.VpcExternalPort{}, false, err
	}
	if lrp != nil && lrp.ExternalIDs[util.RouterPortKey] != "" {
		if lrp.ExternalIDs[util.RouterPortKey] != subnet {
			return fabricv1.VpcExternalPort{}, false, fmt.Errorf("router port %s belongs to a different subnet", name)
		}
		return fabricv1.VpcExternalPort{Subnet: subnet, IP: lrpIPs(lrp), MAC: lrp.MAC}, true, nil
	}
	eip, err := c.legacyLrpEip(name, subnet)
	if err != nil {
		return fabricv1.VpcExternalPort{}, false, err
	}
	if eip != nil {
		if ip, mac := legacyEipAddress(eip); ip != "" && mac != "" {
			return fabricv1.VpcExternalPort{Subnet: subnet, IP: ip, MAC: mac}, true, nil
		}
	}

	if lrp == nil {
		return fabricv1.VpcExternalPort{}, false, nil
	}
	return fabricv1.VpcExternalPort{Subnet: subnet, IP: lrpIPs(lrp), MAC: lrp.MAC}, true, nil
}

func legacyEipAddress(eip *unstructured.Unstructured) (ip, mac string) {
	// The old controller rejected edits to an assigned address. Status still
	// records the port's actual address if such an edit reached the API.
	field := func(name string) string {
		if value, _, _ := unstructured.NestedString(eip.Object, "status", name); value != "" {
			return value
		}
		value, _, _ := unstructured.NestedString(eip.Object, "spec", name)
		return value
	}
	return util.GetStringIP(field("v4Ip"), field("v6Ip")), field("macAddress")
}

func legacyEipType(eip *unstructured.Unstructured) string {
	kind, _, _ := unstructured.NestedString(eip.Object, "spec", "type")
	return kind
}

func legacyLrpSubnet(eip *unstructured.Unstructured) string {
	if legacyEipType(eip) != util.OvnEipTypeLRP || eip.GetDeletionTimestamp() != nil {
		return ""
	}
	subnet, _, _ := unstructured.NestedString(eip.Object, "spec", "externalSubnet")
	return subnet
}

// A NAT address or a port of another subnet can have the same name.
func (c *Controller) legacyLrpEip(name, subnet string) (*unstructured.Unstructured, error) {
	eip, err := c.config.DynamicClient.Resource(ovnEipResource).Get(context.Background(), name, metav1.GetOptions{})
	if k8serrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get ovn eip %s: %w", name, err)
	}
	if external := legacyLrpSubnet(eip); external == "" || external != subnet {
		return nil, nil
	}
	return eip, nil
}

func (c *Controller) deleteLegacyLrpEip(name, subnet string) error {
	eip, err := c.legacyLrpEip(name, subnet)
	if err != nil || eip == nil {
		return err
	}
	options := metav1.NewRVDeletionPrecondition(eip.GetResourceVersion())
	err = c.config.DynamicClient.Resource(ovnEipResource).Delete(context.Background(), name, *options)
	if k8serrors.IsNotFound(err) {
		return nil
	}
	return err
}

// lrpIPs returns the addresses of a router port without their prefix lengths.
func lrpIPs(lrp *ovnnb.LogicalRouterPort) string {
	ips := make([]string, 0, len(lrp.Networks))
	for _, network := range lrp.Networks {
		ip, _, _ := strings.Cut(network, "/")
		ips = append(ips, ip)
	}
	return strings.Join(ips, ",")
}

func (c *Controller) claimRouterPort(port, subnet, ip, mac string) error {
	if _, _, _, err := c.ipam.GetStaticAddress(port, port, ip, &mac, subnet, true); err != nil {
		return fmt.Errorf("claim address %s of subnet %s for router port %s: %w", ip, subnet, port, err)
	}
	return nil
}

// ensureVpcExternalPorts stores the address of every external port that the router has,
// so that a router of an earlier release keeps it.
func (c *Controller) ensureVpcExternalPorts(vpc *fabricv1.Vpc) error {
	if !vpc.Spec.EnableExternal {
		return nil
	}
	// as planVpcExternalSubnetChanges connects them
	subnets := vpc.Spec.ExtraExternalSubnets
	if len(subnets) == 0 {
		subnets = []string{c.config.ExternalGatewaySwitch}
	}
	for _, subnet := range subnets {
		if subnet == "" {
			continue
		}
		if _, ok := vpcExternalPort(vpc, subnet); ok {
			continue
		}
		port, known, err := c.knownExternalPort(vpc, subnet)
		if err != nil {
			return err
		}
		if !known {
			continue
		}
		// A claim that fails does so on every retry, and must not stop the steps that
		// move the gateway.
		if err := c.claimRouterPort(vpc.Name+"-"+subnet, subnet, port.IP, port.MAC); err != nil {
			klog.Error(err)
			c.recorder.Event(vpc, corev1.EventTypeWarning, "ClaimRouterPortFailed", err.Error())
			continue
		}
		if err := c.recordVpcExternalPort(vpc.Name, port); err != nil {
			return err
		}
	}
	return nil
}

func (c *Controller) recordVpcExternalPort(name string, port fabricv1.VpcExternalPort) error {
	return c.updateVpcExternalPorts(name, port.Subnet, func(ports []fabricv1.VpcExternalPort) []fabricv1.VpcExternalPort {
		return append(ports, port)
	})
}

func (c *Controller) removeVpcExternalPort(name, subnet string) error {
	err := c.updateVpcExternalPorts(name, subnet, func(ports []fabricv1.VpcExternalPort) []fabricv1.VpcExternalPort {
		return ports
	})
	if k8serrors.IsNotFound(err) {
		return nil
	}
	return err
}

// updateVpcExternalPorts replaces the entry of the subnet with what add appends to the others.
func (c *Controller) updateVpcExternalPorts(name, subnet string, add func([]fabricv1.VpcExternalPort) []fabricv1.VpcExternalPort) error {
	changed := false
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		vpc, err := c.config.FabricClient.FabricV1().Vpcs().Get(context.Background(), name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		ports := add(slices.DeleteFunc(slices.Clone(vpc.Status.ExternalPorts), func(p fabricv1.VpcExternalPort) bool { return p.Subnet == subnet }))
		slices.SortFunc(ports, func(a, b fabricv1.VpcExternalPort) int { return strings.Compare(a.Subnet, b.Subnet) })
		if changed = !slices.Equal(ports, vpc.Status.ExternalPorts); !changed {
			return nil
		}
		vpc.Status.ExternalPorts = ports
		_, err = c.config.FabricClient.FabricV1().Vpcs().UpdateStatus(context.Background(), vpc, metav1.UpdateOptions{})
		return err
	})
	if err == nil && changed {
		c.updateSubnetStatusQueue.Add(subnet)
	}
	return err
}

// The name of a legacy switch port can also name an unrelated router port.
func legacyLspKey(name string) string { return "OvnEip//" + name }

func (c *Controller) restoreLegacyLsp(eip *unstructured.Unstructured) error {
	subnet, _, _ := unstructured.NestedString(eip.Object, "spec", "externalSubnet")
	if subnet == "" {
		subnet = c.config.ExternalGatewaySwitch
	}
	if subnet == "" {
		return nil
	}
	name := eip.GetName()
	ip, mac := legacyEipAddress(eip)
	if ip == "" || eip.GetDeletionTimestamp() != nil {
		port, err := c.OVNNbClient.GetLogicalSwitchPort(name, true)
		if err != nil || port == nil {
			return err
		}
		if ip == "" {
			// The old engine created the bare port before recording its address.
			if port.ExternalIDs[ovs.LogicalSwitchKey] != subnet || len(port.Addresses) != 1 {
				return nil
			}
			fields := strings.Fields(port.Addresses[0])
			if len(fields) < 2 {
				return nil
			}
			mac, ip = fields[0], strings.Join(fields[1:], ",")
		}
	}
	key := legacyLspKey(name)
	if _, _, _, err := c.ipam.GetStaticAddress(key, key, ip, &mac, subnet, true); err != nil {
		return fmt.Errorf("reserve address %s of legacy switch port %s on %s: %w", ip, name, subnet, err)
	}
	c.heldLspEips.Store(name, subnet)
	return nil
}

// restoreRouterPorts reserves external router ports and legacy switch ports in IPAM.
func (c *Controller) restoreRouterPorts(ctx context.Context) error {
	// Prefer a successfully restored Vpc, then a marked OVN port. An older
	// EIP can have the same name on a different external network.
	recorded := make(map[string]bool)
	claim := func(port, subnet, ip, mac string) error {
		if recorded[port] {
			return nil
		}
		if err := c.claimRouterPort(port, subnet, ip, mac); err != nil {
			return err
		}
		recorded[port] = true
		return nil
	}

	vpcs, err := c.vpcsLister.List(labels.Everything())
	if err != nil {
		return fmt.Errorf("list vpcs: %w", err)
	}
	for _, vpc := range vpcs {
		for _, port := range vpc.Status.ExternalPorts {
			if err := claim(vpc.Name+"-"+port.Subnet, port.Subnet, port.IP, port.MAC); err != nil {
				klog.Error(err)
			}
		}
	}

	lrps, err := c.OVNNbClient.ListLogicalRouterPorts(nil, func(lrp *ovnnb.LogicalRouterPort) bool {
		return lrp.ExternalIDs[util.RouterPortKey] != ""
	})
	if err != nil {
		return fmt.Errorf("list router ports: %w", err)
	}
	for _, lrp := range lrps {
		if err := claim(lrp.Name, lrp.ExternalIDs[util.RouterPortKey], lrpIPs(&lrp), lrp.MAC); err != nil {
			return err
		}
	}

	eips, err := c.legacyEips(ctx)
	if err != nil {
		return err
	}
	for i := range eips {
		eip := &eips[i]
		if legacyEipType(eip) == util.OvnEipTypeLSP {
			if err := c.restoreLegacyLsp(eip); err != nil {
				return err
			}
			continue
		}
		if subnet := legacyLrpSubnet(eip); subnet != "" {
			if ip, mac := legacyEipAddress(eip); ip != "" {
				if err := claim(eip.GetName(), subnet, ip, mac); err != nil {
					klog.Error(err)
				}
			}
		}
	}

	return nil
}

// routerPortEngine is the engine under netapi.RouterPorts.
type routerPortEngine struct{ c *Controller }

func (e routerPortEngine) Lock(router string) func() {
	e.c.vpcKeyMutex.LockKey(router)
	return func() { _ = e.c.vpcKeyMutex.UnlockKey(router) }
}

func (e routerPortEngine) Allocate(port, subnet string) (string, string, error) {
	cachedSubnet, err := e.c.subnetsLister.Get(subnet)
	if err != nil {
		return "", "", fmt.Errorf("get subnet %s: %w", subnet, err)
	}
	v4ip, v6ip, mac, err := e.c.acquireIPAddress(subnet, port, port)
	if err != nil {
		return "", "", fmt.Errorf("allocate an address of subnet %s for router port %s: %w", subnet, port, err)
	}
	networks, err := util.GetIPAddrWithMask(util.GetStringIP(v4ip, v6ip), cachedSubnet.Spec.CIDRBlock)
	if err != nil {
		return "", "", err
	}
	e.c.updateSubnetStatusQueue.Add(subnet)
	return networks, mac, nil
}

func (e routerPortEngine) Release(port, subnet string) {
	e.c.ipam.ReleaseAddressByPod(port, subnet)
	e.c.updateSubnetStatusQueue.Add(subnet)
}

func (e routerPortEngine) SetGateways(router, port, subnet string) error {
	return e.c.setExternalPortGateways(router, port, subnet)
}

func (e routerPortEngine) Recorded(router, subnet string) (bool, error) {
	vpc, err := e.c.config.FabricClient.FabricV1().Vpcs().Get(context.Background(), router, metav1.GetOptions{})
	if k8serrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	_, ok := vpcExternalPort(vpc, subnet)
	return ok, nil
}

// setExternalPortGateways keeps the chassis of a port when no gateway node has one yet.
// A port with BFD sessions gets its priorities from them.
func (c *Controller) setExternalPortGateways(router, port, subnet string) error {
	chassises, err := c.externalGatewayChassises(router, subnet)
	if err != nil {
		return err
	}
	if len(chassises) == 0 {
		return fmt.Errorf("no external gateway node for router port %s", port)
	}
	bfds, err := c.OVNNbClient.ListBFDs(port, "")
	if err != nil {
		return fmt.Errorf("list the BFD sessions of router port %s: %w", port, err)
	}
	if len(bfds) != 0 {
		return c.OVNNbClient.UpdateGatewayChassisMembers(port, chassises)
	}
	return c.OVNNbClient.UpdateGatewayChassises(port, chassises)
}

// reconcileRouterPortGateways moves the ports of RouterPorts, which no Vpc names, when
// the gateway nodes change.
func (c *Controller) reconcileRouterPortGateways() {
	lrps, err := c.OVNNbClient.ListLogicalRouterPorts(nil, func(lrp *ovnnb.LogicalRouterPort) bool {
		return lrp.ExternalIDs[util.RouterPortKey] != ""
	})
	if err != nil {
		klog.Errorf("failed to list router ports: %v", err)
		return
	}
	for _, lrp := range lrps {
		subnet := lrp.ExternalIDs[util.RouterPortKey]
		router := strings.TrimSuffix(lrp.Name, "-"+subnet)
		if err := c.setExternalPortGateways(router, lrp.Name, subnet); err != nil {
			klog.Errorf("failed to set the gateway chassis of router port %s: %v", lrp.Name, err)
		}
	}
}
