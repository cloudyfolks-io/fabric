package controller

import (
	"strings"

	v1 "k8s.io/api/core/v1"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
)

// subnetRecordName is the Subnet record that a logical_switch annotation of the pod
// names. The value may be "<namespace>/<name>" of a public Subnet. When it cannot be
// resolved the value comes back as it is.
func (c *Controller) subnetRecordName(_ *v1.Pod, value string) (string, error) {
	if !strings.Contains(value, "/") {
		return value, nil
	}
	return value, netapi.NotBuilt("Subnet reference " + value)
}

// securityGroupRecords are the SecurityGroup records that a pod names for a provider,
// separated by commas. A name may be "<namespace>/<name>" of a public SecurityGroup.
func (c *Controller) securityGroupRecords(pod *v1.Pod, provider string) (string, error) {
	groups := podSecurityGroups(pod, provider)
	if !strings.Contains(groups, "/") {
		return groups, nil
	}
	return groups, netapi.NotBuilt("SecurityGroup references " + groups)
}

// admitPodNet refuses an interface on a Subnet of the public API that the pod may not
// use, and returns the annotations that the daemon needs.
func (c *Controller) admitPodNet(_ *v1.Pod, podNet *fabricNet) (map[string]any, error) {
	if podNet.Subnet.Labels[netv1.LabelOwnerUID] == "" {
		return nil, nil
	}
	return nil, netapi.NotBuilt("pod admission on Subnet " + podNet.Subnet.Name)
}
