package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"

	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/handoff/route"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

func (c *Controller) enqueueAddOvnFip(obj any) {
	fip := obj.(*fabricv1.OvnFip)
	key := cache.MetaObjectToName(fip).String()

	if enqueueUpdateIfTerminatingWithFinalizer(c.updateOvnFipQueue, key, "ovn fip", fip.DeletionTimestamp, fip.GetFinalizers()) {
		return
	}
	klog.Infof("enqueue add ovn fip %s", key)
	c.addOvnFipQueue.Add(key)
}

func (c *Controller) enqueueUpdateOvnFip(oldObj, newObj any) {
	newFip := newObj.(*fabricv1.OvnFip)
	key := cache.MetaObjectToName(newFip).String()
	if enqueueUpdateIfTerminatingWithFinalizer(c.updateOvnFipQueue, key, "ovn fip", newFip.DeletionTimestamp, newFip.GetFinalizers()) {
		return
	}
	oldFip := oldObj.(*fabricv1.OvnFip)
	if oldFip.Spec.OvnEip != newFip.Spec.OvnEip {
		klog.Infof("enqueue reset old ovn eip %s", oldFip.Spec.OvnEip)
		c.resetOvnEipQueue.Add(oldFip.Spec.OvnEip)
	}
	if oldFip.Spec.IPName != newFip.Spec.IPName ||
		oldFip.Spec.IPType != newFip.Spec.IPType {
		klog.Infof("enqueue update fip %s", key)
		c.updateOvnFipQueue.Add(key)
		return
	}
}

func (c *Controller) enqueueDelOvnFip(obj any) {
	var fip *fabricv1.OvnFip
	switch t := obj.(type) {
	case *fabricv1.OvnFip:
		fip = t
	case cache.DeletedFinalStateUnknown:
		f, ok := t.Obj.(*fabricv1.OvnFip)
		if !ok {
			klog.Warningf("unexpected object type: %T", t.Obj)
			return
		}
		fip = f
	default:
		klog.Warningf("unexpected type: %T", obj)
		return
	}

	key := cache.MetaObjectToName(fip).String()
	klog.Infof("enqueue del ovn fip %s", key)
	c.delOvnFipQueue.Add(key)
}

func (c *Controller) isOvnFipDuplicated(fipName, eipV4IP string) error {
	selector := labels.SelectorFromSet(labels.Set{util.EipV4IpLabel: eipV4IP})
	usingFips, err := c.ovnFipsLister.List(selector)
	if err != nil {
		klog.Errorf("failed to get fips, %v", err)
		return err
	}
	for _, uf := range usingFips {
		if uf.Name != fipName {
			err = fmt.Errorf("%s is used by the other fip %s", eipV4IP, uf.Name)
			klog.Error(err)
			return err
		}
	}
	return nil
}

func (c *Controller) handleAddOvnFip(key string) error {
	cachedFip, err := c.ovnFipsLister.Get(key)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		klog.Error(err)
		return err
	}
	if !cachedFip.DeletionTimestamp.IsZero() {
		return nil
	}
	if cachedFip.Status.Ready && (cachedFip.Status.V4Ip != "" || cachedFip.Status.V6Ip != "") {
		fip, err := c.backfillOvnFipV6Status(cachedFip)
		if err != nil {
			klog.Errorf("failed to record v6 status for fip %s, %v", key, err)
			return err
		}
		return c.convergeOvnFipGatewayPort(fip)
	}
	klog.Infof("handle add fip %s", key)

	eipName := cachedFip.Spec.OvnEip
	if eipName == "" {
		err := errors.New("failed to create fip rule, should set eip")
		klog.Error(err)
		return err
	}
	cachedEip, err := c.GetOvnEip(eipName)
	if err != nil {
		klog.Errorf("failed to get eip, %v", err)
		return err
	}
	if cachedEip.Spec.Type == util.OvnEipTypeLSP {
		err = fmt.Errorf("ovn nat %s can not use type %s eip %s", key, util.OvnEipTypeLSP, eipName)
		klog.Error(err)
		return err
	}
	var v4Eip, v6Eip, v4IP, v6IP string
	v4Eip = cachedEip.Status.V4Ip
	v6Eip = cachedEip.Status.V6Ip
	if err = c.isOvnFipDuplicated(key, cachedEip.Spec.V4Ip); err != nil {
		err = fmt.Errorf("failed to add fip %s, %w", key, err)
		klog.Error(err)
		return err
	}

	var mac, subnetName, vpcName, ipName string
	vpcName = cachedFip.Spec.Vpc
	v4IP = cachedFip.Spec.V4Ip
	v6IP = cachedFip.Spec.V6Ip
	ipName = cachedFip.Spec.IPName
	if ipName != "" {
		if cachedFip.Spec.IPType == util.Vip {
			internalVip, err := c.virtualIpsLister.Get(ipName)
			if err != nil {
				klog.Errorf("failed to get vip %s, %v", ipName, err)
				return err
			}
			v4IP = internalVip.Status.V4ip
			v6IP = internalVip.Status.V6ip
			subnetName = internalVip.Spec.Subnet
		} else {
			internalIP, err := c.ipsLister.Get(ipName)
			if err != nil {
				klog.Errorf("failed to get ip %s, %v", ipName, err)
				return err
			}
			v4IP = internalIP.Spec.V4IPAddress
			v6IP = internalIP.Spec.V6IPAddress
			subnetName = internalIP.Spec.Subnet
			mac = internalIP.Spec.MacAddress
		}
		subnet, err := c.subnetsLister.Get(subnetName)
		if err != nil {
			klog.Errorf("failed to get vpc subnet %s, %v", subnetName, err)
			return err
		}
		vpcName = subnet.Spec.Vpc
		if err = c.isOvnFipDuplicated(key, cachedEip.Spec.V4Ip); err != nil {
			err = fmt.Errorf("failed to update fip %s, %w", key, err)
			klog.Error(err)
			return err
		}
	}
	if vpcName == "" {
		err := fmt.Errorf("failed to create fip %s, no vpc", cachedFip.Name)
		klog.Error(err)
		return err
	}
	if v4IP == "" && v6IP == "" {
		err := fmt.Errorf("failed to create fip %s, no internal ip", cachedFip.Name)
		klog.Error(err)
		return err
	}
	if v4Eip == "" && v6Eip == "" {
		err := fmt.Errorf("failed to create fip %s, no external ip", cachedFip.Name)
		klog.Error(err)
		return err
	}

	_, handoff := route.For(vpcName)
	stateless := !handoff && cachedFip.Spec.Type == fabricv1.GWDistributedType
	options := map[string]string{"stateless": strconv.FormatBool(stateless)}
	gatewayPort, err := c.natGatewayPort(vpcName, cachedEip.Spec.ExternalSubnet)
	if err != nil {
		klog.Errorf("failed to resolve nat gateway port for fip %s, %v", key, err)
		return err
	}
	centralized, err := c.fipCentralized(vpcName)
	if err != nil {
		klog.Errorf("failed to get vpc %s of fip %s, %v", vpcName, key, err)
		return err
	}
	natMac, natPort := mac, cachedFip.Spec.IPName
	if centralized {
		natMac, natPort = "", ""
	}

	// record what is about to be created first, so a delete after a partial failure removes it
	if err = c.handleAddOvnFipFinalizer(cachedFip); err != nil {
		klog.Errorf("failed to add finalizer for ovn fip, %v", err)
		return err
	}
	if err = c.patchOvnFipStatus(key, vpcName, v4Eip, v6Eip, v4IP, v6IP, false); err != nil {
		klog.Errorf("failed to record nat status for fip %s, %v", key, err)
		return err
	}

	for _, nat := range ovnFipNats(v4Eip, v6Eip, v4IP, v6IP) {
		if err = c.OVNNbClient.AddNat(vpcName, ovnnb.NATTypeDNATAndSNAT, nat.externalIP, nat.logicalIP, natMac, natPort, gatewayPort, options); err != nil {
			klog.Errorf("failed to create fip %s -> %s, %v", nat.externalIP, nat.logicalIP, err)
			return err
		}
	}

	if err = c.natLabelAndAnnoOvnEip(eipName, cachedFip.Name, vpcName); err != nil {
		klog.Errorf("failed to label fip '%s' in eip %s, %v", cachedFip.Name, eipName, err)
		return err
	}
	if err = c.patchOvnFipAnnotations(key, eipName); err != nil {
		klog.Errorf("failed to update label for fip %s, %v", key, err)
		return err
	}
	if err = c.patchOvnFipStatus(key, vpcName, v4Eip, v6Eip, v4IP, v6IP, true); err != nil {
		klog.Errorf("failed to patch status for fip %s, %v", key, err)
		return err
	}
	if err = c.patchOvnEipStatus(eipName, true); err != nil {
		klog.Errorf("failed to patch status for eip %s, %v", key, err)
		return err
	}
	return nil
}

func (c *Controller) handleUpdateOvnFip(key string) error {
	cachedFip, err := c.ovnFipsLister.Get(key)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		klog.Error(err)
		return err
	}

	if !cachedFip.DeletionTimestamp.IsZero() {
		klog.Infof("handle deleting ovn fip %s", key)
		if cachedFip.Status.Vpc == "" {
			if err = c.handleDelOvnFipFinalizer(cachedFip); err != nil {
				klog.Errorf("failed to remove finalizer for ovn fip %s, %v", cachedFip.Name, err)
				return err
			}
			return nil
		}

		if err = c.deleteOvnFipNats(cachedFip); err != nil {
			klog.Errorf("failed to delete fip %s, %v", key, err)
			return err
		}

		if err = c.handleDelOvnFipFinalizer(cachedFip); err != nil {
			klog.Errorf("failed to remove finalizer for ovn fip %s, %v", cachedFip.Name, err)
			return err
		}

		if cachedFip.Spec.OvnEip != "" {
			c.resetOvnEipQueue.Add(cachedFip.Spec.OvnEip)
		}
		return nil
	}

	if !cachedFip.Status.Ready {
		klog.Infof("wait ovn fip %s to be ready only in the handle add process", cachedFip.Name)
		return nil
	}
	klog.Infof("handle update fip %s", key)

	eipName := cachedFip.Spec.OvnEip
	if eipName == "" {
		err := errors.New("failed to create fip rule, should set eip")
		klog.Error(err)
		return err
	}
	cachedEip, err := c.GetOvnEip(eipName)
	if err != nil {
		klog.Errorf("failed to get eip, %v", err)
		return err
	}
	if cachedEip.Spec.Type == util.OvnEipTypeLSP {
		err = fmt.Errorf("ovn nat %s can not use type %s eip %s", key, util.OvnEipTypeLSP, eipName)
		klog.Error(err)
		return err
	}
	var v4Eip, v6Eip, v4IP, v6IP string
	v4Eip = cachedEip.Status.V4Ip
	v6Eip = cachedEip.Status.V6Ip
	if err = c.isOvnFipDuplicated(key, cachedEip.Spec.V4Ip); err != nil {
		err = fmt.Errorf("failed to add fip %s, %w", key, err)
		klog.Error(err)
		return err
	}

	var subnetName, vpcName, ipName string
	vpcName = cachedFip.Spec.Vpc
	v4IP = cachedFip.Spec.V4Ip
	v6IP = cachedFip.Spec.V6Ip
	ipName = cachedFip.Spec.IPName
	if ipName != "" {
		if cachedFip.Spec.IPType == util.Vip {
			internalVip, err := c.virtualIpsLister.Get(ipName)
			if err != nil {
				klog.Errorf("failed to get vip %s, %v", ipName, err)
				return err
			}
			v4IP = internalVip.Status.V4ip
			v6IP = internalVip.Status.V6ip
			subnetName = internalVip.Spec.Subnet
		} else {
			internalIP, err := c.ipsLister.Get(ipName)
			if err != nil {
				klog.Errorf("failed to get ip %s, %v", ipName, err)
				return err
			}
			v4IP = internalIP.Spec.V4IPAddress
			v6IP = internalIP.Spec.V6IPAddress
			subnetName = internalIP.Spec.Subnet
		}
		subnet, err := c.subnetsLister.Get(subnetName)
		if err != nil {
			klog.Errorf("failed to get vpc subnet %s, %v", subnetName, err)
			return err
		}
		vpcName = subnet.Spec.Vpc
		if err = c.isOvnFipDuplicated(key, cachedEip.Spec.V4Ip); err != nil {
			err = fmt.Errorf("failed to update fip %s, %w", key, err)
			klog.Error(err)
			return err
		}
	}
	if vpcName == "" {
		err := fmt.Errorf("failed to update ovn fip %s, no vpc", cachedFip.Name)
		klog.Error(err)
		return err
	}
	if vpcName != cachedFip.Status.Vpc {
		err := fmt.Errorf("not support change vpc for ovn fip %s", cachedEip.Name)
		klog.Error(err)
		return err
	}
	if v4IP != cachedFip.Status.V4Ip {
		err := fmt.Errorf("not support change v4 ip for ovn fip %s", cachedEip.Name)
		klog.Error(err)
		return err
	}
	if v6IP != cachedFip.Status.V6Ip {
		err := fmt.Errorf("not support change v6 ip for ovn fip %s", cachedEip.Name)
		klog.Error(err)
		return err
	}
	if v4Eip != cachedFip.Status.V4Eip {
		err := fmt.Errorf("not support change eip for ovn fip %s", cachedEip.Name)
		klog.Error(err)
		return err
	}
	if v6Eip != cachedFip.Status.V6Eip {
		err := fmt.Errorf("not support change eip for ovn fip %s", cachedEip.Name)
		klog.Error(err)
		return err
	}
	gatewayPort, err := c.natGatewayPort(vpcName, cachedEip.Spec.ExternalSubnet)
	if err != nil {
		klog.Errorf("failed to resolve nat gateway port for fip %s, %v", key, err)
		return err
	}
	for _, nat := range ovnFipNats(v4Eip, v6Eip, v4IP, v6IP) {
		if err = c.OVNNbClient.EnsureNatGatewayPort(vpcName, ovnnb.NATTypeDNATAndSNAT, nat.externalIP, nat.logicalIP, gatewayPort); err != nil {
			klog.Errorf("failed to set gateway port on fip %s -> %s, %v", nat.externalIP, nat.logicalIP, err)
			return err
		}
	}
	return nil
}

type ovnFipNat struct {
	externalIP string
	logicalIP  string
}

func ovnFipNats(v4Eip, v6Eip, v4IP, v6IP string) []ovnFipNat {
	var nats []ovnFipNat
	if v4IP != "" && v4Eip != "" {
		nats = append(nats, ovnFipNat{externalIP: v4Eip, logicalIP: v4IP})
	}
	if v6IP != "" && v6Eip != "" {
		nats = append(nats, ovnFipNat{externalIP: v6Eip, logicalIP: v6IP})
	}
	if v4IP != "" && v6IP == "" && v4Eip == "" && v6Eip != "" {
		nats = append(nats, ovnFipNat{externalIP: v6Eip, logicalIP: v4IP})
	}
	if v6IP != "" && v4IP == "" && v6Eip == "" && v4Eip != "" {
		nats = append(nats, ovnFipNat{externalIP: v4Eip, logicalIP: v6IP})
	}
	return nats
}

func (c *Controller) handleDelOvnFip(key string) error {
	klog.Infof("handle del ovn fip %s", key)
	cachedFip, err := c.ovnFipsLister.Get(key)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		klog.Error(err)
		return err
	}
	if cachedFip.Status.Vpc == "" {
		return nil
	}

	if err = c.deleteOvnFipNats(cachedFip); err != nil {
		klog.Errorf("failed to delete fip %s, %v", key, err)
		return err
	}
	if err = c.handleDelOvnFipFinalizer(cachedFip); err != nil {
		klog.Errorf("failed to remove finalizer for ovn fip %s, %v", cachedFip.Name, err)
		return err
	}

	if cachedFip.Spec.OvnEip != "" {
		c.resetOvnEipQueue.Add(cachedFip.Spec.OvnEip)
	}
	return nil
}

func (c *Controller) deleteOvnFipNats(fip *fabricv1.OvnFip) error {
	for _, nat := range ovnFipNats(fip.Status.V4Eip, fip.Status.V6Eip, fip.Status.V4Ip, fip.Status.V6Ip) {
		if err := c.deleteNat(fip.Status.Vpc, ovnnb.NATTypeDNATAndSNAT, nat.externalIP, nat.logicalIP); err != nil {
			return err
		}
	}
	return nil
}

// deleteNat accepts a rule or a router that is already gone: the status is recorded before the rule
// is created.
func (c *Controller) deleteNat(lrName, natType, externalIP, logicalIP string) error {
	exists, err := c.OVNNbClient.LogicalRouterExists(lrName)
	if err != nil {
		klog.Error(err)
		return err
	}
	if !exists {
		return nil
	}
	return c.OVNNbClient.DeleteNat(lrName, natType, externalIP, logicalIP)
}

// backfillOvnFipV6Status records the IPv6 pair of a ready FIP created by a version that did not.
func (c *Controller) backfillOvnFipV6Status(cachedFip *fabricv1.OvnFip) (*fabricv1.OvnFip, error) {
	if cachedFip.Status.V6Eip != "" || cachedFip.Status.V6Ip != "" || cachedFip.Spec.OvnEip == "" {
		return cachedFip, nil
	}
	eip, err := c.GetOvnEip(cachedFip.Spec.OvnEip)
	if err != nil {
		return nil, err
	}
	if eip.Status.V6Ip == "" {
		return cachedFip, nil
	}
	v6IP := cachedFip.Spec.V6Ip
	switch {
	case cachedFip.Spec.IPName == "":
	case cachedFip.Spec.IPType == util.Vip:
		vip, err := c.virtualIpsLister.Get(cachedFip.Spec.IPName)
		if err != nil {
			return cachedFip, client.IgnoreNotFound(err)
		}
		v6IP = vip.Status.V6ip
	default:
		ip, err := c.ipsLister.Get(cachedFip.Spec.IPName)
		if err != nil {
			return cachedFip, client.IgnoreNotFound(err)
		}
		v6IP = ip.Spec.V6IPAddress
	}
	if v6IP == "" {
		return cachedFip, nil
	}
	fip := cachedFip.DeepCopy()
	fip.Status.V6Eip, fip.Status.V6Ip = eip.Status.V6Ip, v6IP
	bytes, err := fip.Status.Bytes()
	if err != nil {
		return nil, err
	}
	if _, err = c.config.FabricClient.FabricV1().OvnFips().Patch(context.Background(), fip.Name,
		types.MergePatchType, bytes, metav1.PatchOptions{}, "status"); err != nil {
		return nil, fmt.Errorf("failed to patch fip %s: %w", fip.Name, err)
	}
	return fip, nil
}

func (c *Controller) patchOvnFipAnnotations(key, eipName string) error {
	oriFip, err := c.ovnFipsLister.Get(key)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		klog.Error(err)
		return err
	}
	fip := oriFip.DeepCopy()
	var needUpdateAnno bool
	var op string
	if len(fip.Annotations) == 0 {
		op = "add"
		fip.Annotations = map[string]string{
			util.VpcEipAnnotation: eipName,
		}
		needUpdateAnno = true
	}
	if fip.Annotations[util.VpcEipAnnotation] != eipName {
		op = "replace"
		fip.Annotations[util.VpcEipAnnotation] = eipName
		needUpdateAnno = true
	}
	if needUpdateAnno {
		patchPayloadTemplate := `[{ "op": "%s", "path": "/metadata/annotations", "value": %s }]`
		raw, _ := json.Marshal(fip.Annotations)
		patchPayload := fmt.Sprintf(patchPayloadTemplate, op, raw)
		if _, err := c.config.FabricClient.FabricV1().OvnFips().Patch(context.Background(), fip.Name,
			types.JSONPatchType, []byte(patchPayload), metav1.PatchOptions{}); err != nil {
			klog.Errorf("failed to patch annotation for ovn fip %s, %v", fip.Name, err)
			return err
		}
	}
	return nil
}

func (c *Controller) patchOvnFipStatus(key, vpcName, v4Eip, v6Eip, v4IP, v6IP string, ready bool) error {
	oriFip, err := c.ovnFipsLister.Get(key)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		klog.Error(err)
		return err
	}
	fip := oriFip.DeepCopy()
	needUpdateLabel := false
	var op string
	if len(fip.Labels) == 0 {
		op = "add"
		needUpdateLabel = true
		fip.Labels = map[string]string{
			util.EipV4IpLabel: v4Eip,
		}
	} else if fip.Labels[util.EipV4IpLabel] != v4Eip {
		op = "replace"
		needUpdateLabel = true
		fip.Labels[util.EipV4IpLabel] = v4Eip
	}
	if needUpdateLabel {
		patchPayloadTemplate := `[{ "op": "%s", "path": "/metadata/labels", "value": %s }]`
		raw, _ := json.Marshal(fip.Labels)
		patchPayload := fmt.Sprintf(patchPayloadTemplate, op, raw)
		if _, err := c.config.FabricClient.FabricV1().OvnFips().Patch(context.Background(), fip.Name,
			types.JSONPatchType, []byte(patchPayload), metav1.PatchOptions{}); err != nil {
			klog.Errorf("failed to patch label for ovn fip %s, %v", fip.Name, err)
			return err
		}
	}
	var changed bool
	if fip.Status.Ready != ready {
		fip.Status.Ready = ready
		changed = true
	}
	if vpcName != "" && fip.Status.Vpc != vpcName {
		fip.Status.Vpc = vpcName
		changed = true
	}
	if v4Eip != "" && fip.Status.V4Eip != v4Eip {
		fip.Status.V4Eip = v4Eip
		changed = true
	}
	if v6Eip != "" && fip.Status.V6Eip != v6Eip {
		fip.Status.V6Eip = v6Eip
		changed = true
	}
	if v4IP != "" && fip.Status.V4Ip != v4IP {
		fip.Status.V4Ip = v4IP
		changed = true
	}
	if v6IP != "" && fip.Status.V6Ip != v6IP {
		fip.Status.V6Ip = v6IP
		changed = true
	}
	if changed {
		bytes, err := fip.Status.Bytes()
		if err != nil {
			klog.Error(err)
			return err
		}
		if _, err = c.config.FabricClient.FabricV1().OvnFips().Patch(context.Background(), fip.Name,
			types.MergePatchType, bytes, metav1.PatchOptions{}, "status"); err != nil {
			klog.Errorf("failed to patch fip %s, %v", fip.Name, err)
			return err
		}
	}
	return nil
}

func (c *Controller) convergeOvnFipGatewayPort(cachedFip *fabricv1.OvnFip) error {
	if cachedFip.Status.Vpc == "" {
		return nil
	}
	cachedEip, err := c.GetOvnEip(cachedFip.Spec.OvnEip)
	if err != nil {
		klog.Errorf("failed to get eip, %v", err)
		return err
	}
	gatewayPort, err := c.natGatewayPort(cachedFip.Status.Vpc, cachedEip.Spec.ExternalSubnet)
	if err != nil {
		klog.Errorf("failed to resolve nat gateway port for fip %s, %v", cachedFip.Name, err)
		return err
	}
	centralized, err := c.fipCentralized(cachedFip.Status.Vpc)
	if err != nil {
		klog.Errorf("failed to get vpc %s of fip %s, %v", cachedFip.Status.Vpc, cachedFip.Name, err)
		return err
	}
	for _, nat := range ovnFipNats(cachedFip.Status.V4Eip, cachedFip.Status.V6Eip, cachedFip.Status.V4Ip, cachedFip.Status.V6Ip) {
		if err = c.OVNNbClient.EnsureNatGatewayPort(cachedFip.Status.Vpc, ovnnb.NATTypeDNATAndSNAT, nat.externalIP, nat.logicalIP, gatewayPort); err != nil {
			klog.Errorf("failed to converge gateway port on fip %s -> %s, %v", nat.externalIP, nat.logicalIP, err)
			return err
		}
		if !centralized {
			continue
		}
		if err = c.OVNNbClient.EnsureNatCentralized(cachedFip.Status.Vpc, nat.externalIP, nat.logicalIP); err != nil {
			klog.Errorf("failed to centralize fip %s -> %s, %v", nat.externalIP, nat.logicalIP, err)
			return err
		}
	}
	return nil
}

// resyncDynamicRoutingOvnFips enqueues every ready floating IP of a VPC with dynamic routing, so its
// NAT rule converges to centralized NAT (fipCentralized) without waiting for a change of the OvnFip or
// a restart: a rule that is distributed (after an upgrade, a change of the VPC or a change by hand)
// leaves the address unreachable when its workload is not on the gateway chassis. The handler of a
// ready floating IP only reads the NAT rule when nothing differs.
func (c *Controller) resyncDynamicRoutingOvnFips() {
	fips, err := c.ovnFipsLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("failed to list ovn fips, %v", err)
		return
	}
	for _, fip := range fips {
		if !fip.Status.Ready || fip.Status.Vpc == "" || !fip.DeletionTimestamp.IsZero() {
			continue
		}
		if centralized, err := c.fipCentralized(fip.Status.Vpc); err != nil || !centralized {
			continue
		}
		c.addOvnFipQueue.Add(cache.MetaObjectToName(fip).String())
	}
}

// fipCentralized reports whether the floating IPs of a VPC must be NATed on its gateway chassis. A VPC
// with dynamic routing advertises its NAT addresses by BGP with the address of its gateway router port
// as the next hop, and OVN installs a route only where the port of the route is bound: with distributed
// NAT (a logical port and an external MAC on the rule) the address of a workload on another chassis is
// never advertised, and traffic that reaches the gateway chassis is not translated there.
func (c *Controller) fipCentralized(vpcName string) (bool, error) {
	vpc, err := c.vpcsLister.Get(vpcName)
	if err != nil {
		return false, err
	}
	_, handoff := route.For(vpc.Name)
	return handoff || vpc.Spec.DynamicRouting.IsEnabled(), nil
}

func (c *Controller) GetOvnEip(eipName string) (*fabricv1.OvnEip, error) {
	cachedEip, err := c.ovnEipsLister.Get(eipName)
	if err != nil {
		klog.Errorf("failed to get eip %s, %v", eipName, err)
		return nil, err
	}
	if cachedEip.Status.V4Ip == "" && cachedEip.Status.V6Ip == "" {
		err := fmt.Errorf("eip '%s' is not ready, has no ip", eipName)
		klog.Error(err)
		return nil, err
	}
	return cachedEip, nil
}

func (c *Controller) syncOvnFipFinalizer(cl client.Client) error {
	fips := &fabricv1.OvnFipList{}
	return migrateFinalizers(cl, fips, func(i int) (client.Object, client.Object) {
		if i < 0 || i >= len(fips.Items) {
			return nil, nil
		}
		return fips.Items[i].DeepCopy(), fips.Items[i].DeepCopy()
	})
}

func (c *Controller) handleAddOvnFipFinalizer(cachedFip *fabricv1.OvnFip) error {
	if !cachedFip.DeletionTimestamp.IsZero() || len(cachedFip.GetFinalizers()) != 0 {
		return nil
	}
	newFip := cachedFip.DeepCopy()
	controllerutil.RemoveFinalizer(newFip, util.DeprecatedFinalizerName)
	controllerutil.RemoveFinalizer(newFip, util.LegacyControllerFinalizer)
	controllerutil.AddFinalizer(newFip, util.FabricControllerFinalizer)
	patch, err := util.GenerateMergePatchPayload(cachedFip, newFip)
	if err != nil {
		klog.Errorf("failed to generate patch payload for ovn fip '%s', %v", cachedFip.Name, err)
		return err
	}
	if _, err := c.config.FabricClient.FabricV1().OvnFips().Patch(context.Background(), cachedFip.Name,
		types.MergePatchType, patch, metav1.PatchOptions{}, ""); err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		klog.Errorf("failed to add finalizer for ovn fip '%s', %v", cachedFip.Name, err)
		return err
	}
	return nil
}

func (c *Controller) handleDelOvnFipFinalizer(cachedFip *fabricv1.OvnFip) error {
	if len(cachedFip.GetFinalizers()) == 0 {
		return nil
	}
	var err error
	newFip := cachedFip.DeepCopy()
	controllerutil.RemoveFinalizer(newFip, util.DeprecatedFinalizerName)
	controllerutil.RemoveFinalizer(newFip, util.LegacyControllerFinalizer)
	controllerutil.RemoveFinalizer(newFip, util.FabricControllerFinalizer)
	patch, err := util.GenerateMergePatchPayload(cachedFip, newFip)
	if err != nil {
		klog.Errorf("failed to generate patch payload for ovn fip '%s', %v", cachedFip.Name, err)
		return err
	}
	if _, err := c.config.FabricClient.FabricV1().OvnFips().Patch(context.Background(), cachedFip.Name,
		types.MergePatchType, patch, metav1.PatchOptions{}, ""); err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		klog.Errorf("failed to remove finalizer from ovn fip '%s', %v", cachedFip.Name, err)
		return err
	}

	if cachedFip.Spec.OvnEip != "" {
		klog.Infof("triggering eip %s update after fip %s deletion", cachedFip.Spec.OvnEip, cachedFip.Name)
		c.updateOvnEipQueue.Add(cachedFip.Spec.OvnEip)
	}

	return nil
}
