package controller

import v1 "k8s.io/api/core/v1"

// portVIPsFor are the addresses of the PrivateIPs that the pod holds, keyed like
// the result of getVirtualIPs.
func (c *Controller) portVIPsFor(_ *v1.Pod, _ []*fabricNet) map[string][]string {
	return nil
}
