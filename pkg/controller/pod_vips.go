package controller

import (
	"context"
	"fmt"

	v1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"

	"github.com/cloudyfolks-io/fabric/pkg/netapi/privateip"
	"github.com/cloudyfolks-io/fabric/pkg/ovs"
)

// portVIPsFor are the addresses of the PrivateIPs that the pod holds, keyed like
// the result of getVirtualIPs. In dry run, and while the PrivateIPs cannot be read,
// they are those that are programmed: a rewrite of port security must not take them.
func (c *Controller) portVIPsFor(pod *v1.Pod, podNets []*fabricNet) map[string][]string {
	if c.publicAPI.reader == nil {
		return nil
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
			if ips, err = privateip.Programmed(c.OVNNbClient, podNet.Subnet.Name, port); err != nil {
				klog.Errorf("list the virtual ports of switch %s: %v", podNet.Subnet.Name, err)
			}
		}
		if len(ips) != 0 {
			out[fmt.Sprintf("%s.%s", podNet.Subnet.Name, podNet.ProviderName)] = ips
		}
	}
	return out
}
