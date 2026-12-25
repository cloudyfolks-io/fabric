package ovs

import (
	"context"
	"fmt"

	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnsb"
)

// ListServiceMonitors returns what OVN checks for the health checks of load balancers.
func (c *OVNSbClient) ListServiceMonitors() ([]ovnsb.ServiceMonitor, error) {
	ctx, cancel := context.WithTimeout(context.Background(), c.Timeout)
	defer cancel()

	var monitors []ovnsb.ServiceMonitor
	if err := c.List(ctx, &monitors); err != nil {
		return nil, fmt.Errorf("list service monitors: %w", err)
	}
	return monitors, nil
}
