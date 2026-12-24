package controller

import (
	"context"
	"fmt"
	"slices"

	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/ipam"
	"github.com/cloudyfolks-io/fabric/pkg/ovs"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

// The engine reconciles no Vip. It reads the ones an earlier release made, so that their
// addresses and ports stay until they are converted.
var vipResource = fabricv1.SchemeGroupVersion.WithResource("vips")

type vipRecord struct {
	name, namespace, subnet, kind, v4ip, v6ip, mac string
}

func toVipRecord(u *unstructured.Unstructured) *vipRecord {
	field := func(path ...string) string {
		value, _, _ := unstructured.NestedString(u.Object, path...)
		return value
	}
	return &vipRecord{
		name:      u.GetName(),
		namespace: field("spec", "namespace"),
		subnet:    field("spec", "subnet"),
		kind:      field("spec", "type"),
		v4ip:      field("status", "v4ip"),
		v6ip:      field("status", "v6ip"),
		mac:       field("status", "mac"),
	}
}

// existingVip returns nil when there is no Vip of this name, or no Vip kind at all.
func (c *Controller) existingVip(name string) (*vipRecord, error) {
	u, err := c.config.DynamicClient.Resource(vipResource).Get(context.Background(), name, metav1.GetOptions{})
	if k8serrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get vip %s: %w", name, err)
	}
	return toVipRecord(u), nil
}

func (c *Controller) existingVips() ([]*vipRecord, error) {
	list, err := c.config.DynamicClient.Resource(vipResource).List(context.Background(), metav1.ListOptions{})
	if k8serrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list vips: %w", err)
	}
	vips := make([]*vipRecord, 0, len(list.Items))
	for i := range list.Items {
		vips = append(vips, toVipRecord(&list.Items[i]))
	}
	return vips, nil
}

// reservedMAC is nil for a switch LB Vip: its status may hold the MAC of the gateway.
func (v *vipRecord) reservedMAC() *string {
	if v.mac == "" || v.kind == util.SwitchLBRuleVip {
		return nil
	}
	return &v.mac
}

// holdVip reserves the addresses of the Vip, so that nothing else is given them.
func (c *Controller) holdVip(vip *vipRecord) {
	addresses := util.GetStringIP(vip.v4ip, vip.v6ip)
	if addresses == "" {
		return
	}
	subnet, err := c.subnetsLister.Get(vip.subnet)
	if err != nil {
		klog.Errorf("failed to get subnet %s of vip %s: %v", vip.subnet, vip.name, err)
		return
	}
	portName := ovs.PodNameToPortName(vip.name, vip.namespace, subnet.Spec.Provider)
	if _, _, _, err = c.ipam.GetStaticAddress(vip.name, portName, addresses, vip.reservedMAC(), vip.subnet, true); err != nil {
		klog.Warningf("address %s of vip %s is not reserved: %v", addresses, vip.name, err)
	}
}

func (c *Controller) holdVipByName(name string) error {
	vip, err := c.existingVip(name)
	if err != nil || vip == nil {
		return err
	}
	c.holdVip(vip)
	return nil
}

// vipHolds tells whether the Vip of this name holds an address of the subnet under its own
// name. A pod that takes a Vip, or the health check source, takes over its claim.
func (c *Controller) vipHolds(name, subnet string) bool {
	return slices.ContainsFunc(c.ipam.GetPodAddress(name), func(a *ipam.SubnetAddress) bool { return a.Subnet.Name == subnet })
}

func (c *Controller) vipsHolding(subnet string) (int, error) {
	vips, err := c.virtualIpsLister.List(labels.Everything())
	if err != nil {
		return 0, fmt.Errorf("list vips: %w", err)
	}
	count := 0
	for _, vip := range vips {
		if c.vipHolds(vip.Name, subnet) {
			count++
		}
	}
	return count, nil
}

// releaseDeletedVip is all that the engine does for a Vip that goes away.
func (c *Controller) releaseDeletedVip(obj any) {
	if tombstone, ok := obj.(cache.DeletedFinalStateUnknown); ok {
		obj = tombstone.Obj
	}
	vip, ok := obj.(*fabricv1.Vip)
	if !ok {
		klog.Warningf("unexpected object type: %T", obj)
		return
	}
	// without a subnet the release would reach every claim of this name
	if vip.Spec.Subnet == "" {
		return
	}
	c.ipam.ReleaseAddressByPod(vip.Name, vip.Spec.Subnet)
	c.updateSubnetStatusQueue.Add(vip.Spec.Subnet)
}

// acquireVipAddress gives the pod the addresses of the Vip that its annotation names.
func (c *Controller) acquireVipAddress(name, podKey, portName string) (string, string, string, error) {
	vip, err := c.existingVip(name)
	if err != nil {
		return "", "", "", err
	}
	if vip == nil || (vip.v4ip == "" && vip.v6ip == "") {
		return "", "", "", fmt.Errorf("vip %s does not exist or has no address", name)
	}
	c.ipam.ReleaseAddressByPod(vip.name, vip.subnet)
	v4ip, v6ip, mac, err := c.ipam.GetStaticAddress(podKey, portName, util.GetStringIP(vip.v4ip, vip.v6ip), vip.reservedMAC(), vip.subnet, true)
	if err != nil {
		c.holdVip(vip)
		return "", "", "", fmt.Errorf("take the address of vip %s: %w", name, err)
	}
	return v4ip, v6ip, mac, nil
}
