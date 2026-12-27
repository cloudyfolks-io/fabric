package controller

import (
	"context"
	"fmt"
	"strings"

	v1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"

	"github.com/cloudyfolks-io/fabric/pkg/netapi/privateip"
	"github.com/cloudyfolks-io/fabric/pkg/ovs"
)

// portVIPsFor are the addresses of the PrivateIPs that the pod holds, keyed like
// the result of getVirtualIPs. In dry run, and while the PrivateIPs cannot be read,
// they are those that are programmed: a rewrite of port security must not take them.
func (c *Controller) portVIPsFor(pod *v1.Pod, podNets []*fabricNet) (map[string][]string, error) {
	if c.publicAPI.reader == nil {
		return nil, nil
	}
	var held map[string][]string
	read := !c.publicAPI.config().DryRun
	if read {
		var err error
		if held, err = privateip.PortVIPs(context.Background(), c.publicAPI.reader, pod); err != nil {
			klog.Errorf("list the PrivateIPs that pod %s/%s holds: %v", pod.Namespace, pod.Name, err)
			read = false
		}
	}
	out := map[string][]string{}
	for _, podNet := range podNets {
		ips := held[podNet.Subnet.Name]
		if !read {
			port := ovs.PodNameToPortName(c.getNameByPod(pod), pod.Namespace, podNet.ProviderName)
			var err error
			if ips, err = privateip.Programmed(c.OVNNbClient, podNet.Subnet.Name, port, c.isVipPort); err != nil {
				return nil, fmt.Errorf("list the virtual ports of switch %s: %w", podNet.Subnet.Name, err)
			}
		}
		if len(ips) != 0 {
			out[fmt.Sprintf("%s.%s", podNet.Subnet.Name, podNet.ProviderName)] = ips
		}
	}
	return out, nil
}

// isVipPort says whether a switch port is the virtual port of a Vip.
func (c *Controller) isVipPort(port string) (bool, error) {
	vip, err := c.existingVip(strings.TrimSuffix(strings.TrimPrefix(port, "vip:"), ":ipv6"))
	return vip != nil, err
}
