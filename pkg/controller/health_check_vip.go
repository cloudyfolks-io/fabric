package controller

import (
	"context"
	"fmt"
	"time"

	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

// healthCheckSourceKey is the IPAM key of the address of a Subnet that health checks come
// from. The annotation of the Subnet is the durable claim.
func healthCheckSourceKey(subnet string) string { return "Subnet//" + subnet }

func (c *Controller) claimHealthCheckSource(subnet, addresses string) (string, string, error) {
	key := healthCheckSourceKey(subnet)
	var v4ip, v6ip string
	var err error
	if addresses == "" {
		v4ip, v6ip, _, err = c.acquireIPAddress(subnet, key, key)
	} else {
		v4ip, v6ip, _, err = c.ipam.GetStaticAddress(key, key, addresses, nil, subnet, true)
	}
	if err != nil {
		return "", "", fmt.Errorf("claim the health check source of subnet %s: %w", subnet, err)
	}
	return v4ip, v6ip, nil
}

func (c *Controller) restoreHealthCheckSource(subnet *fabricv1.Subnet) {
	addresses := subnet.Annotations[util.HealthCheckSourceAnnotation]
	if addresses == "" {
		return
	}
	if _, _, err := c.claimHealthCheckSource(subnet.Name, addresses); err != nil {
		klog.Error(err)
	}
}

// The caller holds the subnet lock through OVN programming, so the release on deletion
// cannot run between the claim and the health check.
func (c *Controller) getHealthCheckVip(subnetName, frontendIP string) (string, error) {
	subnets := c.config.FabricClient.FabricV1().Subnets()
	subnet, err := subnets.Get(context.Background(), subnetName, metav1.GetOptions{})
	if err != nil {
		return "", err
	}
	if !subnet.DeletionTimestamp.IsZero() {
		return "", fmt.Errorf("subnet %s is terminating", subnetName)
	}

	recorded := subnet.Annotations[util.HealthCheckSourceAnnotation]
	addresses := recorded
	var vip *vipRecord
	if addresses == "" {
		// An earlier release probed from the Vip that is named like the subnet.
		if vip, err = c.existingVip(subnetName); err != nil {
			return "", err
		}
		if vip != nil && vip.subnet == subnetName {
			if addresses = util.GetStringIP(vip.v4ip, vip.v6ip); addresses != "" {
				c.ipam.ReleaseAddressByPod(vip.name, subnetName)
			}
		}
	}

	v4ip, v6ip, err := c.claimHealthCheckSource(subnetName, addresses)
	if err != nil {
		if recorded == "" && vip != nil {
			c.holdVip(vip)
		}
		return "", err
	}
	if recorded == "" {
		patch := util.KVPatch{util.HealthCheckSourceAnnotation: util.GetStringIP(v4ip, v6ip)}
		if err = util.PatchAnnotations(subnets, subnetName, patch); err != nil {
			return "", err
		}
		c.updateSubnetStatusQueue.AddAfter(subnetName, 300*time.Millisecond)
	}

	ip := v4ip
	if util.CheckProtocol(frontendIP) == fabricv1.ProtocolIPv6 {
		ip = v6ip
	}
	if ip == "" {
		return "", fmt.Errorf("subnet %s has no health check source for %s", subnetName, frontendIP)
	}
	return ip, nil
}

// releaseHealthCheckSource frees the source of a deleting subnet, which would otherwise
// keep its finalizer for ever. The Vip that is named like the subnet held the source before.
func (c *Controller) releaseHealthCheckSource(name string) error {
	subnets := c.config.FabricClient.FabricV1().Subnets()
	subnet, err := subnets.Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		return err
	}
	recorded := subnet.Annotations[util.HealthCheckSourceAnnotation] != ""
	_, err = c.virtualIpsLister.Get(name)
	if err != nil && !k8serrors.IsNotFound(err) {
		return err
	}
	vipHolds := err == nil && c.vipHolds(name, name)
	if !recorded && !vipHolds {
		return nil
	}
	checks, err := c.OVNNbClient.ListLoadBalancerHealthChecks(func(check *ovnnb.LoadBalancerHealthCheck) bool {
		return check.ExternalIDs[util.SwitchLBRuleSubnet] == name
	})
	if err != nil {
		return err
	}
	if len(checks) != 0 {
		// no subnet event follows the removal of a health check
		c.addOrUpdateSubnetQueue.AddAfter(name, time.Minute)
		return nil
	}
	if recorded {
		if err = util.PatchAnnotations(subnets, name, util.KVPatch{util.HealthCheckSourceAnnotation: nil}); err != nil {
			return err
		}
		c.ipam.ReleaseAddressByPod(healthCheckSourceKey(name), name)
	}
	if vipHolds {
		c.ipam.ReleaseAddressByPod(name, name)
	}
	c.updateSubnetStatusQueue.AddAfter(name, 300*time.Millisecond)
	return nil
}
