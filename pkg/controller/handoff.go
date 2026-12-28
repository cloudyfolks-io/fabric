package controller

import (
	"fmt"
	"os"
	"slices"
	"strings"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/handoff/route"
)

// Public pools are allocation records. They have no port on the VPC. Keep
// explicitly attached service networks on their own LRPs even without BGP.
func (c *Controller) handoffNATPort(vpc *fabricv1.Vpc, external string, t route.Target) (string, error) {
	spec := vpc.Spec
	if t.Transit == "" || t.Previous == "" || t.Previous == t.Transit || !spec.EnableExternal ||
		!slices.Contains(spec.ExtraExternalSubnets, t.Transit) || slices.Contains(spec.ExtraExternalSubnets, t.Previous) || spec.DynamicRouting.IsEnabled() {
		return "", fmt.Errorf("VPC %s has not moved exclusively to %s", vpc.Name, t.Transit)
	}
	leg := external
	if external != "" && slices.Contains(strings.Split(os.Getenv("FABRIC_HANDOFF_POOL_SUBNETS"), ","), external) {
		if slices.Contains(spec.ExtraExternalSubnets, external) {
			return "", fmt.Errorf("public pool %s is directly attached", external)
		}
		leg = t.Transit
	} else if !slices.Contains(spec.ExtraExternalSubnets, external) {
		return "", fmt.Errorf("unknown NAT leg %s on VPC %s", external, vpc.Name)
	}
	name := vpc.Name + "-" + leg
	port, err := c.OVNNbClient.GetLogicalRouterPort(name, true)
	if err != nil {
		return "", err
	}
	if port == nil || port.UUID == "" {
		return "", fmt.Errorf("handoff gateway port %s is not ready", name)
	}
	return port.UUID, nil
}
