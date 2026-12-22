package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/ovs"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

// Only VIPs created with this annotation are eligible for probe cleanup.
const probeVIPUsersAnnotation = "fabric.cloudyfolks.io/probe-vip-users"

func isManagedProbeVIP(vip *fabricv1.Vip) bool {
	_, managed := vip.Annotations[probeVIPUsersAnnotation]
	return managed && isProbeVIPShaped(vip)
}

func isProbeVIPShaped(vip *fabricv1.Vip) bool {
	return vip.Name == vip.Spec.Subnet && vip.Spec.Namespace == "" && vip.Spec.Type == "" &&
		len(vip.Spec.Selector) == 0 && len(vip.Spec.AttachSubnets) == 0
}

func (c *Controller) liveProbeVIP(cached *fabricv1.Vip) (*fabricv1.Vip, error) {
	vip, err := c.config.FabricClient.FabricV1().Vips().Get(context.Background(), cached.Name, metav1.GetOptions{})
	if k8serrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if vip.UID == "" || vip.UID != cached.UID || !isManagedProbeVIP(vip) {
		return nil, nil
	}
	return vip, nil
}

func (c *Controller) ensureProbeVIPFinalizer(vip *fabricv1.Vip) (*fabricv1.Vip, error) {
	if !controllerutil.AddFinalizer(vip, util.FabricControllerFinalizer) {
		return vip, nil
	}
	return c.config.FabricClient.FabricV1().Vips().Update(context.Background(), vip, metav1.UpdateOptions{})
}

func (c *Controller) handleDelProbeVIP(cached *fabricv1.Vip) error {
	c.subnetKeyMutex.LockKey(cached.Name)
	defer func() { _ = c.subnetKeyMutex.UnlockKey(cached.Name) }()

	vip, err := c.liveProbeVIP(cached)
	if err != nil || vip == nil || vip.DeletionTimestamp.IsZero() {
		return err
	}
	if !controllerutil.RemoveFinalizer(vip, util.FabricControllerFinalizer) {
		return nil
	}

	// Probes only reserve IPAM. Their namespace-free NIC may have an old provider suffix.
	baseNIC := ovs.PodNameToPortName(vip.Name, "", util.OvnProvider)
	c.ipam.ReleaseMatchingPodAddresses(vip.Name, vip.Spec.Subnet, func(nic string) bool {
		return nic == baseNIC || strings.HasPrefix(nic, baseNIC+".")
	})
	if _, err := c.config.FabricClient.FabricV1().Vips().Update(context.Background(), vip, metav1.UpdateOptions{}); err != nil && !k8serrors.IsNotFound(err) {
		return err
	}
	c.updateSubnetStatusQueue.AddAfter(vip.Spec.Subnet, 300*time.Millisecond)
	return nil
}

// The caller holds the subnet lock through OVN programming, so cleanup cannot
// run between registering a Service and programming its health check.
func (c *Controller) getHealthCheckVip(subnet, frontendIP string, service *corev1.Service) (string, error) {
	if service.UID == "" {
		return "", fmt.Errorf("cannot reserve a health-check VIP for Service %s/%s without a UID", service.Namespace, service.Name)
	}
	ctx := context.Background()
	vips := c.config.FabricClient.FabricV1().Vips()
	key := cache.MetaObjectToName(service).String()
	vip, err := vips.Get(ctx, subnet, metav1.GetOptions{})
	switch {
	case k8serrors.IsNotFound(err):
		users, err := json.Marshal(map[string]types.UID{key: service.UID})
		if err != nil {
			return "", err
		}
		vip, err = vips.Create(ctx, &fabricv1.Vip{
			ObjectMeta: metav1.ObjectMeta{
				Name:        subnet,
				Annotations: map[string]string{probeVIPUsersAnnotation: string(users)},
				Finalizers:  []string{util.FabricControllerFinalizer},
			},
			Spec: fabricv1.VipSpec{Subnet: subnet},
		}, metav1.CreateOptions{})
		if err != nil {
			return "", err
		}
	case err != nil:
		return "", err
	default:
		if !vip.DeletionTimestamp.IsZero() || vip.Spec.Subnet != subnet {
			return "", fmt.Errorf("health-check VIP %s is terminating or belongs to a different subnet", subnet)
		}
		if isManagedProbeVIP(vip) {
			var users map[string]types.UID
			if err := json.Unmarshal([]byte(vip.Annotations[probeVIPUsersAnnotation]), &users); err != nil || len(users) == 0 {
				return "", fmt.Errorf("invalid health-check VIP users on %s", subnet)
			}
			if users[key] != service.UID {
				users[key] = service.UID
				encoded, err := json.Marshal(users)
				if err != nil {
					return "", err
				}
				vip.Annotations[probeVIPUsersAnnotation] = string(encoded)
				vip, err = vips.Update(ctx, vip, metav1.UpdateOptions{})
				if err != nil {
					return "", err
				}
			}
		}
	}

	ip := vip.Status.V4ip
	if util.CheckProtocol(frontendIP) == fabricv1.ProtocolIPv6 {
		ip = vip.Status.V6ip
	}
	if ip == "" || (isManagedProbeVIP(vip) && vip.Status.Mac == "") {
		return "", fmt.Errorf("health-check VIP %s is not ready", subnet)
	}
	return ip, nil
}

func (c *Controller) gcProbeVIPs() {
	vips, err := c.virtualIpsLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("failed to list probe VIPs: %v", err)
		return
	}
	for _, vip := range vips {
		if !isManagedProbeVIP(vip) {
			continue
		}
		if err := c.gcProbeVIP(vip.Name); err != nil {
			klog.Errorf("failed to reconcile probe VIP %s: %v", vip.Name, err)
		}
	}
}

func (c *Controller) gcProbeVIP(subnet string) error {
	c.subnetKeyMutex.LockKey(subnet)
	defer func() { _ = c.subnetKeyMutex.UnlockKey(subnet) }()

	ctx := context.Background()
	vips := c.config.FabricClient.FabricV1().Vips()
	vip, err := vips.Get(ctx, subnet, metav1.GetOptions{})
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		return err
	}
	if !isManagedProbeVIP(vip) || !vip.DeletionTimestamp.IsZero() || vip.Labels[util.IPReservedLabel] != "" {
		return nil
	}

	var users map[string]types.UID
	if err := json.Unmarshal([]byte(vip.Annotations[probeVIPUsersAnnotation]), &users); err != nil || len(users) == 0 {
		return fmt.Errorf("invalid health-check VIP users on %s", subnet)
	}
	previousCount := len(users)
	for key, uid := range users {
		namespace, name, err := cache.SplitMetaNamespaceKey(key)
		if err != nil || namespace == "" || name == "" || uid == "" {
			return fmt.Errorf("invalid health-check VIP user %q on %s", key, subnet)
		}
		// An enabled Service can resume probing after its endpoints or OVN rows disappear.
		service, err := c.config.KubeClient.CoreV1().Services(namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil && !k8serrors.IsNotFound(err) {
			return err
		}
		if k8serrors.IsNotFound(err) || service.UID != uid || serviceHealthChecksDisabled(service) {
			delete(users, key)
		}
	}
	if len(users) == 0 {
		inUse, err := c.subnetHasHealthChecks(subnet)
		if err != nil || inUse {
			return err
		}
		return c.deleteProbeVIP(vip)
	}
	if len(users) == previousCount {
		return nil
	}
	remaining, err := json.Marshal(users)
	if err != nil {
		return err
	}
	vip.Annotations[probeVIPUsersAnnotation] = string(remaining)
	_, err = vips.Update(ctx, vip, metav1.UpdateOptions{})
	return err
}

func (c *Controller) subnetHasHealthChecks(subnet string) (bool, error) {
	checks, err := c.OVNNbClient.ListLoadBalancerHealthChecks(func(check *ovnnb.LoadBalancerHealthCheck) bool {
		return check.ExternalIDs[util.SwitchLBRuleSubnet] == subnet
	})
	return len(checks) != 0, err
}

// deleteProbeVIP deletes exactly the VIP that was read, leaving the release to its delete handler.
func (c *Controller) deleteProbeVIP(vip *fabricv1.Vip) error {
	// Earlier VIPs may have reserved IPAM without holding the finalizer.
	vip, err := c.ensureProbeVIPFinalizer(vip)
	if err != nil {
		return err
	}
	err = c.config.FabricClient.FabricV1().Vips().Delete(context.Background(), vip.Name, metav1.DeleteOptions{
		Preconditions: &metav1.Preconditions{UID: &vip.UID, ResourceVersion: &vip.ResourceVersion},
	})
	if k8serrors.IsNotFound(err) {
		return nil
	}
	return err
}

// releaseUnmarkedProbeVIP deletes the probe VIP of a deleting subnet that has no user annotation,
// as earlier releases created it. gcProbeVIPs never removes it, so it would hold the subnet for ever.
func (c *Controller) releaseUnmarkedProbeVIP(subnet string) error {
	vip, err := c.config.FabricClient.FabricV1().Vips().Get(context.Background(), subnet, metav1.GetOptions{})
	if k8serrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	// only a VIP with exactly these labels counts as used, and so can be the last user
	reservedBy, reserved := vip.Labels[util.IPReservedLabel]
	if !reserved || reservedBy != "" || vip.Labels[util.SubnetNameLabel] != subnet ||
		isManagedProbeVIP(vip) || !isProbeVIPShaped(vip) || !vip.DeletionTimestamp.IsZero() {
		return nil
	}
	inUse, err := c.subnetHasHealthChecks(subnet)
	if err != nil {
		return err
	}
	if inUse {
		// no subnet event follows the removal of a health check
		c.addOrUpdateSubnetQueue.AddAfter(subnet, time.Minute)
		return nil
	}
	klog.Infof("delete probe vip %s, the last user of the deleting subnet", vip.Name)
	return c.deleteProbeVIP(vip)
}
