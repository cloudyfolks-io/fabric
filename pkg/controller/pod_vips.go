package controller

import (
	"context"
	"fmt"

	v1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"

	"github.com/cloudyfolks-io/fabric/pkg/netapi/privateip"
)

// portVIPsFor are the addresses of the PrivateIPs that the pod holds, keyed like
// the result of getVirtualIPs.
func (c *Controller) portVIPsFor(pod *v1.Pod, podNets []*fabricNet) map[string][]string {
	if c.publicAPI.reader == nil || c.publicAPI.config().DryRun {
		return nil
	}
	held, err := privateip.PortVIPs(context.Background(), c.publicAPI.reader, pod)
	if err != nil {
		// The PrivateIP controller puts the addresses back when it looks again.
		klog.Errorf("list the PrivateIPs that pod %s/%s holds: %v", pod.Namespace, pod.Name, err)
		return nil
	}
	out := map[string][]string{}
	for _, podNet := range podNets {
		if ips := held[podNet.Subnet.Name]; len(ips) != 0 {
			out[fmt.Sprintf("%s.%s", podNet.Subnet.Name, podNet.ProviderName)] = ips
		}
	}
	return out
}
