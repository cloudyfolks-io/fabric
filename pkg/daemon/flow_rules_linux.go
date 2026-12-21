package daemon

import (
	"fmt"
	"strconv"
	"strings"

	"k8s.io/klog/v2"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/ovs"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

const flowKindUnderlayService = "usvc"

func (c *Controller) AddOrUpdateUnderlaySubnetSvcLocalFlowCache(rule LbServiceRules) error {
	if _, err := rule.flow(c.getPortID); err != nil {
		return err
	}

	key := buildFlowKey(flowKindUnderlayService, rule.IP, rule.Port, rule.Protocol, "")
	c.setFlowCache(c.flowCache, rule.BridgeName, key, rule)

	klog.V(5).Infof("updated underlay flow cache for service %s", key)
	c.requestFlowSync()
	return nil
}

// flow resolves the ofports on every call: they change when a port is created again.
func (rule LbServiceRules) flow(getPortID func(string) (int, error)) (string, error) {
	inPort, err := getPortID(rule.UnderlayNic)
	if err != nil {
		return "", err
	}

	patchPortName := fmt.Sprintf("patch-localnet.%s-to-br-int", rule.SubnetName)
	outPort, err := getPortID(patchPortName)
	if err != nil {
		return "", fmt.Errorf("patch-localnet port %s not ready on bridge %s for underlay service flow %s:%d: %w", patchPortName, rule.BridgeName, rule.IP, rule.Port, err)
	}

	isIPv6 := util.CheckProtocol(rule.IP) == fabricv1.ProtocolIPv6
	protoStr := ""
	switch strings.ToUpper(rule.Protocol) {
	case "TCP":
		protoStr = "tcp"
		if isIPv6 {
			protoStr = "tcp6"
		}
	case "UDP":
		protoStr = "udp"
		if isIPv6 {
			protoStr = "udp6"
		}
	default:
		return "", fmt.Errorf("unsupported protocol %s", rule.Protocol)
	}

	cookie := fmt.Sprintf("0x%x", util.UnderlaySvcLocalOpenFlowCookieV4)
	nwDst := "nw_dst"
	if isIPv6 {
		cookie = fmt.Sprintf("0x%x", util.UnderlaySvcLocalOpenFlowCookieV6)
		nwDst = "ipv6_dst"
	}

	return fmt.Sprintf("cookie=%s,priority=%d,in_port=%d,%s,%s=%s,tp_dst=%d "+
		"actions=mod_dl_dst:%s,output:%d",
		cookie, util.UnderlaySvcLocalOpenFlowPriority, inPort, protoStr, nwDst, rule.IP, rule.Port, rule.DstMac, outPort), nil
}

func (c *Controller) deleteUnderlaySubnetSvcLocalFlowCache(bridgeName, serviceIP string, port uint16, protocol string) {
	key := buildFlowKey(flowKindUnderlayService, serviceIP, port, protocol, "")

	c.deleteFlowCache(c.flowCache, bridgeName, key)

	klog.V(5).Infof("deleted underlay flow cache for service %s", key)
	c.requestFlowSync()
}

func buildFlowKey(kind, ip string, port uint16, protocol, extra string) string {
	if extra == "" {
		return fmt.Sprintf("%s-%s-%s-%d", kind, ip, protocol, port)
	}
	return fmt.Sprintf("%s-%s-%s-%d-%s", kind, ip, protocol, port, extra)
}

func (c *Controller) getPortID(portName string) (int, error) {
	ofportStr, err := ovs.Get("Interface", portName, "ofport", "", true)
	if err != nil {
		return 0, fmt.Errorf("failed to get ofport for interface %s: %w", portName, err)
	}

	portID, err := strconv.Atoi(strings.TrimSpace(ofportStr))
	if err != nil {
		return 0, fmt.Errorf("failed to parse ofport %q: %w", ofportStr, err)
	}
	if portID <= 0 {
		return 0, fmt.Errorf("ofport %d of interface %s is not ready", portID, portName)
	}

	return portID, nil
}
