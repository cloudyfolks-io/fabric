package daemon

import (
	"context"
	"fmt"
	"net"
	"slices"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"

	"github.com/cloudyfolks-io/fabric/pkg/ovs"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

func InitOVSBridges() (map[string]string, error) {
	bridges, err := ovs.Bridges()
	if err != nil {
		return nil, err
	}

	mappings := make(map[string]string)
	for _, brName := range bridges {
		if err = util.SetLinkUp(brName); err != nil {
			klog.Error(err)
			return nil, err
		}

		output, err := ovs.Exec("list-ports", brName)
		if err != nil {
			return nil, fmt.Errorf("failed to list ports of OVS bridge %s, %w: %q", brName, err, output)
		}

		if output != "" {
			for port := range strings.SplitSeq(output, "\n") {
				ok, err := ovs.ValidatePortVendor(port)
				if err != nil {
					return nil, fmt.Errorf("failed to check vendor of port %s: %w", port, err)
				}
				if ok {
					mappings[port] = brName
				}
			}
		}
	}

	return mappings, nil
}

func InitNodeGateway(config *Configuration) error {
	var portName, ip, joinCIDR, macAddr, gw, ipAddr string
	for {
		nodeName := config.NodeName
		node, err := config.KubeClient.CoreV1().Nodes().Get(context.Background(), nodeName, metav1.GetOptions{})
		if err != nil {
			klog.Errorf("failed to get node %s info %v", nodeName, err)
			return err
		}
		if node.Annotations[util.IPAddressAnnotation] == "" {
			klog.Warningf("no %s address for node %s, please check fabric-controller logs", util.NodeNic, nodeName)
			time.Sleep(3 * time.Second)
			continue
		}
		if err := util.ValidatePodNetwork(node.Annotations); err != nil {
			klog.Errorf("validate node %s address annotation failed, %v", nodeName, err)
			time.Sleep(3 * time.Second)
			continue
		}
		macAddr = node.Annotations[util.MacAddressAnnotation]
		ip = node.Annotations[util.IPAddressAnnotation]
		joinCIDR = node.Annotations[util.CidrAnnotation]
		portName = node.Annotations[util.PortNameAnnotation]
		gw = node.Annotations[util.GatewayAnnotation]
		break
	}
	mac, err := net.ParseMAC(macAddr)
	if err != nil {
		return fmt.Errorf("failed to parse mac %s %w", mac, err)
	}

	ipAddr, err = util.GetIPAddrWithMask(ip, joinCIDR)
	if err != nil {
		klog.Errorf("failed to get ip %s with mask %s, %v", ip, joinCIDR, err)
		return err
	}
	return configureNodeNic(config.KubeClient, config.NodeName, portName, ipAddr, gw, joinCIDR, mac, config.MTU, config.EnableNonPrimaryCNI)
}

func InitMirror(config *Configuration) error {
	if config.EnableMirror {
		return configureGlobalMirror(config.MirrorNic, config.MTU)
	}
	return configureEmptyMirror(config.MirrorNic, config.MTU)
}

// ovsInitProviderNetwork puts nic into the OVS bridge of provider.
// hostVlanInterfaces are kernel VLAN devices on nic (spec.vlanInterfaces, or
// detected with preserveVlanInterfaces) that keep their addresses and routes:
// the kernel takes their VLAN before OVS sees it, so they keep working, and
// keep working through an ovs-ovn restart, while nic is a bridge port.
// Their VLAN ids stay off the trunk of nic.
func (c *Controller) ovsInitProviderNetwork(provider, nic string, trunks []string, exchangeLinkName bool, hostVlanInterfaces map[string]int) (int, error) {
	if err := validateHostVlanInterfaces(hostVlanInterfaces, trunks); err != nil {
		return 0, err
	}

	brName := util.ExternalBridgeName(provider)
	ports := providerTrunks{physical: trunks}
	if c.handoff.matches(provider) {
		ports = c.handoff.trunks(trunks)
	}
	if exchangeLinkName {
		exchanged, err := c.changeProviderNicName(nic, brName)
		if err != nil {
			klog.Errorf("failed to change provider nic name from %s to %s: %v", nic, brName, err)
			return 0, err
		}
		if exchanged {
			nic, brName = brName, nic
		}
	}

	klog.V(3).Infof("configure external bridge %s", brName)
	if err := c.configExternalBridge(provider, brName, nic, exchangeLinkName, hostVlanInterfaces, ports); err != nil {
		errMsg := fmt.Errorf("failed to create and configure external bridge %s: %w", brName, err)
		klog.Error(errMsg)
		return 0, errMsg
	}

	if err := initProviderChassisMac(provider); err != nil {
		errMsg := fmt.Errorf("failed to init chassis mac for provider %s, %w", provider, err)
		klog.Error(errMsg)
		return 0, errMsg
	}

	klog.Infof("config provider nic %s on bridge %s", nic, brName)
	mtu, err := c.configProviderNic(nic, brName, ports)
	if err != nil {
		errMsg := fmt.Errorf("failed to add nic %s to external bridge %s: %w", nic, brName, err)
		klog.Error(errMsg)
		return 0, errMsg
	}

	return mtu, nil
}

func (c *Controller) ovsCleanProviderNetwork(provider, nic string, vlanInterfaces []string) error {
	mappings, err := getOvnMappings("ovn-bridge-mappings")
	if err != nil {
		klog.Error(err)
		return err
	}

	brName := mappings[provider]
	if brName == "" {
		brName = util.ExternalBridgeName(provider)
		klog.Infof("no ovn-bridge-mappings entry for provider %s, trying default bridge name %s", provider, brName)
	}

	output, err := ovs.Exec("list-br")
	if err != nil {
		return fmt.Errorf("failed to list OVS bridges: %w, %q", err, output)
	}

	bridges := strings.Split(output, "\n")
	if !slices.Contains(bridges, brName) {
		klog.V(3).Infof("ovs bridge %s not found", brName)

		if br := util.ExternalBridgeName(provider); br != brName {
			if _, err = c.changeProviderNicName(br, brName); err != nil {
				klog.Errorf("failed to change provider nic name from %s to %s: %v", br, brName, err)
				return err
			}
		} else if nic != "" {
			if _, err = c.changeProviderNicName(br, nic); err != nil {
				klog.Errorf("failed to restore provider nic name from %s to %s: %v", br, nic, err)
				return err
			}
		}
		return nil
	}

	isUserspaceDP, err := ovs.IsUserspaceDataPath()
	if err != nil {
		klog.Error(err)
		return err
	}

	if !isUserspaceDP {
		ctx := providerVlanRestoreContext{provider: provider, bridge: brName, nic: nic, vlanInterfaces: vlanInterfaces}
		if err := c.cleanProviderBridgePorts(ctx); err != nil {
			return err
		}

		klog.Infof("delete external bridge %s", brName)
		if output, err = ovs.Exec(ovs.IfExists, "del-br", brName); err != nil {
			klog.Errorf("failed to remove OVS bridge %s, %v: %q", brName, err, output)
			return err
		}
		klog.Infof("ovs bridge %s has been deleted", brName)

		if br := util.ExternalBridgeName(provider); br != brName {
			if _, err = c.changeProviderNicName(br, brName); err != nil {
				klog.Errorf("failed to change provider nic name from %s to %s: %v", br, brName, err)
				return err
			}
		}
	}

	if err := removeOvnMapping("ovn-chassis-mac-mappings", provider); err != nil {
		klog.Error(err)
		return err
	}
	return removeOvnMapping("ovn-bridge-mappings", provider)
}

func (c *Controller) cleanProviderBridgePorts(ctx providerVlanRestoreContext) error {
	output, err := ovs.Exec("list-ports", ctx.bridge)
	if err != nil {
		return fmt.Errorf("failed to list ports of OVS bridge %s: %w: %q", ctx.bridge, err, output)
	}
	for _, port := range providerBridgePorts(output) {
		if err := c.cleanProviderBridgePort(port, ctx); err != nil {
			return err
		}
	}
	return nil
}

func providerBridgePorts(output string) []string {
	if output == "" {
		return nil
	}
	return slices.Collect(strings.SplitSeq(output, "\n"))
}

func (c *Controller) cleanProviderBridgePort(port string, ctx providerVlanRestoreContext) error {
	output, err := ovs.Exec("--data=bare", "--no-heading", "--columns=_uuid", "find", "port", "name="+port, `external-ids:ovn-localnet-port!=""`)
	if err != nil {
		return fmt.Errorf("failed to find OVS port %s: %w: %q", port, err, output)
	}
	if output != "" {
		return nil
	}
	owned, err := ovs.ValidatePortVendor(port)
	if err != nil {
		return fmt.Errorf("failed to check vendor of port %s: %w", port, err)
	}
	switch providerBridgePortCleanupAction(port, ctx.bridge, owned) {
	case providerBridgePortReject:
		return fmt.Errorf("refusing to remove OVS bridge %s: VLAN-shaped port %s has different vendor", ctx.bridge, port)
	case providerBridgePortRemoveVlan:
		_, vlanID := util.IsVlanInternalPortForBridge(port, ctx.bridge)
		klog.Infof("removing VLAN internal port %s (VLAN %d) from bridge %s", port, vlanID, ctx.bridge)
		if err := c.removeProviderVlanInterface(port, ctx, vlanID); err != nil {
			return fmt.Errorf("failed to remove VLAN internal port %s from external bridge %s: %w", port, ctx.bridge, err)
		}
	case providerBridgePortRemoveNic:
		klog.Infof("removing ovs port %s from bridge %s", port, ctx.bridge)
		if err := c.removeProviderNic(port, ctx.bridge); err != nil {
			return fmt.Errorf("failed to remove port %s from external bridge %s: %w", port, ctx.bridge, err)
		}
	}
	klog.Infof("ovs port %s has been removed from bridge %s", port, ctx.bridge)
	return nil
}
