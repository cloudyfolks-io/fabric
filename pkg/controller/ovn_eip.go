package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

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
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

func (c *Controller) enqueueAddOvnEip(obj any) {
	eip := obj.(*fabricv1.OvnEip)
	key := cache.MetaObjectToName(eip).String()
	c.requeueRouterLBRulesForEip(eip.Name, false)
	c.requeueOvnLbSvcForEip(eip)

	if enqueueUpdateIfTerminatingWithFinalizer(c.updateOvnEipQueue, key, "ovn eip", eip.DeletionTimestamp, eip.GetFinalizers()) {
		return
	}
	klog.Infof("enqueue add ovn eip %s", key)
	c.addOvnEipQueue.Add(key)
}

func (c *Controller) enqueueUpdateOvnEip(oldObj, newObj any) {
	newEip := newObj.(*fabricv1.OvnEip)
	key := cache.MetaObjectToName(newEip).String()
	if enqueueUpdateIfTerminatingWithFinalizer(c.updateOvnEipQueue, key, "ovn eip", newEip.DeletionTimestamp, newEip.GetFinalizers()) {
		return
	}
	oldEip := oldObj.(*fabricv1.OvnEip)
	if oldEip.Spec.V4Ip != "" && oldEip.Spec.V4Ip != newEip.Spec.V4Ip ||
		oldEip.Spec.MacAddress != "" && oldEip.Spec.MacAddress != newEip.Spec.MacAddress {
		klog.Infof("not support change ip or mac for eip %s", key)
		c.resetOvnEipQueue.Add(key)
		return
	}
	if oldEip.Spec.V4Ip != newEip.Spec.V4Ip ||
		oldEip.Spec.V6Ip != newEip.Spec.V6Ip {
		klog.Infof("enqueue update ovn eip %s", key)
		c.updateOvnEipQueue.Add(key)
	}
	if oldEip.Status.V4Ip != newEip.Status.V4Ip || oldEip.Status.V6Ip != newEip.Status.V6Ip ||
		oldEip.Status.Ready != newEip.Status.Ready {
		c.requeueRouterLBRulesForEip(newEip.Name, false)
		c.requeueOvnLbSvcForEip(newEip)
	}
}

func (c *Controller) enqueueDelOvnEip(obj any) {
	var eip *fabricv1.OvnEip
	switch t := obj.(type) {
	case *fabricv1.OvnEip:
		eip = t
	case cache.DeletedFinalStateUnknown:
		e, ok := t.Obj.(*fabricv1.OvnEip)
		if !ok {
			klog.Warningf("unexpected object type: %T", t.Obj)
			return
		}
		eip = e
	default:
		klog.Warningf("unexpected type: %T", obj)
		return
	}

	key := cache.MetaObjectToName(eip).String()
	klog.Infof("enqueue del ovn eip %s", key)
	c.delOvnEipQueue.Add(eip)
	c.requeueRouterLBRulesForEip(eip.Name, true)
	c.requeueOvnLbSvcForEip(eip)
}

func (c *Controller) handleAddOvnEip(key string) error {
	cachedEip, err := c.ovnEipsLister.Get(key)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		klog.Error(err)
		return err
	}
	if cachedEip.Status.MacAddress != "" {
		if controllerutil.ContainsFinalizer(cachedEip, util.FabricControllerFinalizer) {
			return nil
		}
		return c.handleAddOrUpdateOvnEipFinalizer(cachedEip)
	}
	klog.Infof("handle add ovn eip %s", cachedEip.Name)

	var v4ip, v6ip, mac, subnetName string
	subnetName = cachedEip.Spec.ExternalSubnet
	if subnetName == "" {
		klog.Infof("subnet has not been set for eip %q, using default external subnet %q", key, c.config.ExternalGatewaySwitch)
		subnetName = c.config.ExternalGatewaySwitch
	}
	subnet, err := c.subnetsLister.Get(subnetName)
	if err != nil {
		klog.Errorf("failed to get external subnet, %v", err)
		return err
	}
	if cachedEip.Spec.Type == util.OvnEipTypeLSP {
		if err := c.checkHandoffAttachment(subnet, ""); err != nil {
			return err
		}
	}

	if util.ContainsUppercase(cachedEip.Spec.V6Ip) {
		err := fmt.Errorf("eip %s v6 ip address %s can not contain upper case", cachedEip.Name, cachedEip.Spec.V6Ip)
		klog.Error(err)
		return err
	}
	portName := cachedEip.Name
	if cachedEip.Spec.V4Ip != "" {
		v4ip, v6ip, mac, err = c.acquireStaticIPAddress(subnet.Name, cachedEip.Name, portName, cachedEip.Spec.V4Ip, nil)
	} else {
		v4ip, v6ip, mac, err = c.acquireIPAddress(subnet.Name, cachedEip.Name, portName)
	}
	if err != nil {
		klog.Errorf("failed to acquire ip address, %v", err)
		return err
	}

	usageType := cachedEip.Spec.Type
	if cachedEip.Spec.Type == util.OvnEipTypeLSP {
		klog.Infof("create lsp type ovn eip %s", key)
		mergedIP := util.GetStringIP(v4ip, v6ip)
		if err := c.OVNNbClient.CreateBareLogicalSwitchPort(subnet.Name, portName, mergedIP, mac); err != nil {
			klog.Errorf("failed to create lsp for ovn eip %s, %v", key, err)
			return err
		}
	}
	if cachedEip.Spec.Type == "" {
		usageType = util.OvnEipTypeNAT
	}

	if err = c.createOrUpdateOvnEipCR(key, subnet.Name, v4ip, v6ip, mac, usageType); err != nil {
		klog.Errorf("failed to create or update ovn eip '%s', %v", cachedEip.Name, err)
		return err
	}
	if cachedEip.Spec.Type != util.OvnEipTypeLSP {
		if err = c.patchOvnEipStatus(key, true); err != nil {
			klog.Errorf("failed to patch ovn eip %s: %v", key, err)
			return err
		}
	}

	c.updateSubnetStatusQueue.Add(subnet.Name)
	return nil
}

func (c *Controller) handleUpdateOvnEip(key string) error {
	cachedEip, err := c.ovnEipsLister.Get(key)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		klog.Error(err)
		return err
	}

	if !cachedEip.DeletionTimestamp.IsZero() {
		klog.Infof("handle deleting ovn eip %s", key)

		nat, err := c.getOvnEipNat(cachedEip.Name, cachedEip.Spec.V4Ip, cachedEip.Spec.V6Ip)
		if err != nil {
			klog.Errorf("failed to get ovn eip %s nat rules, %v", key, err)
			return err
		}
		if nat != "" {
			err := fmt.Errorf("ovn eip %s is still being used by NAT rules: %s, waiting for them to be deleted", key, nat)
			klog.Error(err)
			return err
		}

		if cachedEip.Spec.Type == util.OvnEipTypeLSP {
			if err := c.OVNNbClient.DeleteLogicalSwitchPort(cachedEip.Name); err != nil {
				klog.Errorf("failed to delete lsp %s, %v", cachedEip.Name, err)
				return err
			}
		}
		if cachedEip.Spec.Type == util.OvnEipTypeLRP {
			if err := c.OVNNbClient.DeleteLogicalRouterPort(cachedEip.Name); err != nil {
				klog.Errorf("failed to delete lrp %s, %v", cachedEip.Name, err)
				return err
			}
		}

		c.ipam.ReleaseAddressByPod(cachedEip.Name, cachedEip.Spec.ExternalSubnet)

		if err = c.handleDelOvnEipFinalizer(cachedEip); err != nil {
			klog.Errorf("failed to handle remove ovn eip finalizer , %v", err)
			return err
		}
		return nil
	}

	if err = c.handleAddOrUpdateOvnEipFinalizer(cachedEip); err != nil {
		klog.Errorf("failed to handle add or update finalizer for ovn eip %s: %v", key, err)
		return err
	}

	if !cachedEip.Status.Ready {
		klog.Infof("wait ovn eip %s to be ready only in the handle add process", cachedEip.Name)
		return nil
	}
	klog.Infof("handle update ovn eip %s", cachedEip.Name)

	if cachedEip.Status.V4Ip != cachedEip.Spec.V4Ip {
		err := fmt.Errorf("not support change v4 ip for ovn eip %s", cachedEip.Name)
		klog.Error(err)
		return err
	}

	if util.ContainsUppercase(cachedEip.Spec.V6Ip) {
		err := fmt.Errorf("eip %s v6 ip address %s can not contain upper case", cachedEip.Name, cachedEip.Spec.V6Ip)
		klog.Error(err)
		return err
	}
	if cachedEip.Status.V6Ip != cachedEip.Spec.V6Ip {
		err := fmt.Errorf("not support change v6 ip for ovn eip %s", cachedEip.Name)
		klog.Error(err)
		return err
	}
	if cachedEip.Status.MacAddress != cachedEip.Spec.MacAddress {
		err := fmt.Errorf("not support change mac address for ovn eip %s", cachedEip.Name)
		klog.Error(err)
		return err
	}
	if cachedEip.Status.Type != cachedEip.Spec.Type {
		err := fmt.Errorf("not support change type for ovn eip %s", cachedEip.Name)
		klog.Error(err)
		return err
	}
	return nil
}

func (c *Controller) handleResetOvnEip(key string) error {
	cachedEip, err := c.ovnEipsLister.Get(key)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		klog.Error(err)
		return err
	}
	if !cachedEip.DeletionTimestamp.IsZero() {
		return nil
	}
	klog.Infof("handle reset ovn eip %s", cachedEip.Name)
	if err := c.patchOvnEipStatus(key, false); err != nil {
		klog.Errorf("failed to reset nat for eip %s, %v", key, err)
		return err
	}
	return nil
}

func (c *Controller) handleDelOvnEip(eip *fabricv1.OvnEip) error {
	klog.Infof("handle del ovn eip %s (without finalizer)", eip.Name)

	// everything below works by name: it must not hit an eip that was created again
	_, err := c.config.FabricClient.FabricV1().OvnEips().Get(context.Background(), eip.Name, metav1.GetOptions{})
	if err == nil {
		klog.Infof("ovn eip %s has been created again, skip the delete of the old one", eip.Name)
		return nil
	}
	if !k8serrors.IsNotFound(err) {
		klog.Errorf("failed to get ovn eip %s, %v", eip.Name, err)
		return err
	}

	// the object is gone, so only rules that recorded its address count
	nat, err := c.getOvnEipNat("", eip.Spec.V4Ip, eip.Spec.V6Ip)
	if err != nil {
		klog.Errorf("failed to get ovn eip %s nat rules, %v", eip.Name, err)
		return err
	}
	if nat != "" {
		err := fmt.Errorf("ovn eip %s is still being used by NAT rules: %s, waiting for them to be deleted", eip.Name, nat)
		klog.Error(err)
		return err
	}

	if eip.Spec.Type == util.OvnEipTypeLSP {
		if err := c.OVNNbClient.DeleteLogicalSwitchPort(eip.Name); err != nil {
			klog.Errorf("failed to delete lsp %s, %v", eip.Name, err)
			return err
		}
	}
	if eip.Spec.Type == util.OvnEipTypeLRP {
		if err := c.OVNNbClient.DeleteLogicalRouterPort(eip.Name); err != nil {
			klog.Errorf("failed to delete lrp %s, %v", eip.Name, err)
			return err
		}
	}

	c.ipam.ReleaseAddressByPod(eip.Name, eip.Spec.ExternalSubnet)

	if eip.Spec.ExternalSubnet != "" {
		c.updateSubnetStatusQueue.Add(eip.Spec.ExternalSubnet)
	}

	return nil
}

func (c *Controller) createOrUpdateOvnEipCR(key, subnet, v4ip, v6ip, mac, usageType string) error {
	cachedEip, err := c.ovnEipsLister.Get(key)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			_, err := c.config.FabricClient.FabricV1().OvnEips().Create(context.Background(), &fabricv1.OvnEip{
				ObjectMeta: metav1.ObjectMeta{
					Name:       key,
					Finalizers: []string{util.FabricControllerFinalizer},
					Labels: map[string]string{
						util.SubnetNameLabel: subnet,
						util.OvnEipTypeLabel: usageType,
						util.EipV4IpLabel:    v4ip,
						util.EipV6IpLabel:    util.IPv6ToLabelValue(v6ip),
					},
				},
				Spec: fabricv1.OvnEipSpec{
					ExternalSubnet: subnet,
					V4Ip:           v4ip,
					V6Ip:           v6ip,
					MacAddress:     mac,
					Type:           usageType,
				},
				Status: fabricv1.OvnEipStatus{
					V4Ip:       v4ip,
					V6Ip:       v6ip,
					MacAddress: mac,
					Type:       usageType,
					Nat:        "",
					Ready:      false,
				},
			}, metav1.CreateOptions{})
			if err != nil {
				err := fmt.Errorf("failed to create crd ovn eip '%s', %w", key, err)
				klog.Error(err)
				return err
			}

			time.Sleep(1 * time.Second)
		} else {
			klog.Error(err)
			return err
		}
	} else {
		ovnEip := cachedEip.DeepCopy()

		if ovnEip.Labels == nil {
			ovnEip.Labels = make(map[string]string)
		}
		ovnEip.Labels[util.SubnetNameLabel] = subnet
		ovnEip.Labels[util.OvnEipTypeLabel] = usageType
		ovnEip.Labels[util.EipV4IpLabel] = v4ip
		ovnEip.Labels[util.EipV6IpLabel] = util.IPv6ToLabelValue(v6ip)

		needUpdate := false
		if mac != "" && ovnEip.Spec.MacAddress != mac {
			ovnEip.Spec.MacAddress = mac
			needUpdate = true
		}
		if v4ip != "" && ovnEip.Spec.V4Ip != v4ip {
			ovnEip.Spec.V4Ip = v4ip
			needUpdate = true
		}
		if v6ip != "" && ovnEip.Spec.V6Ip != v6ip {
			ovnEip.Spec.V6Ip = v6ip
			needUpdate = true
		}
		if usageType != "" && ovnEip.Spec.Type != usageType {
			ovnEip.Spec.Type = usageType
			needUpdate = true
		}
		// the finalizer must be there before the status makes the eip usable by NAT rules
		if ovnEip.DeletionTimestamp.IsZero() && controllerutil.AddFinalizer(ovnEip, util.FabricControllerFinalizer) {
			needUpdate = true
		}
		if needUpdate {
			if _, err := c.config.FabricClient.FabricV1().OvnEips().Update(context.Background(), ovnEip, metav1.UpdateOptions{}); err != nil {
				errMsg := fmt.Errorf("failed to update ovn eip '%s', %w", key, err)
				klog.Error(errMsg)
				return errMsg
			}
		}
		needPatch := false
		if ovnEip.Status.V4Ip == "" && ovnEip.Status.V4Ip != v4ip {
			ovnEip.Status.V4Ip = v4ip
			needPatch = true
		}
		if ovnEip.Status.V6Ip == "" && ovnEip.Status.V6Ip != v6ip {
			ovnEip.Status.V6Ip = v6ip
			needPatch = true
		}
		if ovnEip.Status.MacAddress == "" && ovnEip.Status.MacAddress != mac {
			ovnEip.Status.MacAddress = mac
			needPatch = true
		}
		if ovnEip.Status.Type == "" && ovnEip.Status.Type != usageType {
			ovnEip.Status.Type = usageType
			needPatch = true
		}
		if needPatch {
			bytes, err := ovnEip.Status.Bytes()
			if err != nil {
				klog.Errorf("failed to marshal ovn eip %s, %v", key, err)
				return err
			}
			if _, err = c.config.FabricClient.FabricV1().OvnEips().Patch(context.Background(), key, types.MergePatchType,
				bytes, metav1.PatchOptions{}, "status"); err != nil {
				if k8serrors.IsNotFound(err) {
					return nil
				}
				klog.Errorf("failed to patch ovn eip %s, %v", ovnEip.Name, err)
				return err
			}
		}
	}

	c.updateSubnetStatusQueue.AddAfter(subnet, 300*time.Millisecond)
	return nil
}

func (c *Controller) patchOvnEipStatus(key string, markEIPAsReady bool) error {
	cachedOvnEip, err := c.config.FabricClient.FabricV1().OvnEips().Get(context.Background(), key, metav1.GetOptions{})
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		klog.Errorf("failed to get ovn eip '%s', %v", key, err)
		return err
	}
	ovnEip := cachedOvnEip.DeepCopy()
	changed := false
	if markEIPAsReady {
		if !ovnEip.Status.Ready {
			ovnEip.Status.Ready = true
			changed = true
		}
	}
	if ovnEip.Status.MacAddress == "" {
		ovnEip.Status.V4Ip = cachedOvnEip.Spec.V4Ip
		ovnEip.Status.V6Ip = cachedOvnEip.Spec.V6Ip
		ovnEip.Status.MacAddress = cachedOvnEip.Spec.MacAddress
		changed = true
	}
	if ovnEip.Spec.Type != "" && ovnEip.Spec.Type != ovnEip.Status.Type {
		ovnEip.Status.Type = ovnEip.Spec.Type
		changed = true
	}
	nat, err := c.getOvnEipNat(ovnEip.Name, ovnEip.Spec.V4Ip, ovnEip.Spec.V6Ip)
	if err != nil {
		err = fmt.Errorf("failed to get ovn eip nat: %w", err)
		klog.Error(err)
		return err
	}

	klog.V(3).Infof("nat of ovn eip %s is %s", ovnEip.Name, nat)
	if ovnEip.Status.Nat != nat {
		ovnEip.Status.Nat = nat
		changed = true
	}
	if changed {
		bytes, err := ovnEip.Status.Bytes()
		if err != nil {
			klog.Errorf("failed to marshal ovn eip status '%s', %v", key, err)
			return err
		}
		if _, err = c.config.FabricClient.FabricV1().OvnEips().Patch(context.Background(), ovnEip.Name,
			types.MergePatchType, bytes, metav1.PatchOptions{}, "status"); err != nil {
			klog.Errorf("failed to patch status for ovn eip '%s', %v", key, err)
			return err
		}
	}
	return nil
}

func (c *Controller) natGatewayPort(vpcName, externalSubnet string) (string, error) {
	vpc, err := c.vpcsLister.Get(vpcName)
	if err != nil {
		klog.Errorf("failed to get vpc %s, %v", vpcName, err)
		return "", err
	}
	if target, ok := route.For(vpc.Name); ok {
		return c.handoffNATPort(vpc, externalSubnet, target)
	}
	routing := vpc.Spec.DynamicRouting
	if !routing.IsEnabled() || routing.ExternalSubnet == "" {
		return "", nil
	}
	if externalSubnet != "" && externalSubnet != routing.ExternalSubnet {
		lrp, err := c.OVNNbClient.GetLogicalRouterPort(fmt.Sprintf("%s-%s", vpc.Name, externalSubnet), true)
		if err != nil {
			klog.Errorf("failed to get gateway port of subnet %s for vpc %s, %v", externalSubnet, vpc.Name, err)
			return "", err
		}
		if lrp != nil {
			return lrp.UUID, nil
		}
		// Attached external legs reconcile asynchronously with NAT resources.
		// Falling back while this LRP is pending permanently scopes its SNAT
		// to the wrong leg, potentially conflicting with public-pool SNAT.
		if slices.Contains(vpc.Spec.ExtraExternalSubnets, externalSubnet) {
			return "", fmt.Errorf("gateway port %s-%s is not ready", vpc.Name, externalSubnet)
		}
	}
	lrpName := fmt.Sprintf("%s-%s", vpc.Name, routing.ExternalSubnet)
	lrp, err := c.OVNNbClient.GetLogicalRouterPort(lrpName, false)
	if err != nil {
		klog.Errorf("failed to get gateway port %s of vpc %s, %v", lrpName, vpc.Name, err)
		return "", err
	}
	return lrp.UUID, nil
}

func (c *Controller) natLabelAndAnnoOvnEip(eipName, natName, vpcName string) error {
	cachedEip, err := c.ovnEipsLister.Get(eipName)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		klog.Error(err)
		return err
	}
	eip := cachedEip.DeepCopy()
	var needUpdateLabel, needUpdateAnno bool
	var op string
	if len(eip.Labels) == 0 {
		op = "add"
		needUpdateLabel = true
		eip.Labels = map[string]string{
			util.SubnetNameLabel: cachedEip.Spec.ExternalSubnet,
			util.VpcNameLabel:    vpcName,
		}
	} else if eip.Labels[util.VpcNameLabel] != vpcName {
		op = "replace"
		needUpdateLabel = true
		eip.Labels[util.SubnetNameLabel] = cachedEip.Spec.ExternalSubnet
		eip.Labels[util.VpcNameLabel] = vpcName
	}
	if needUpdateLabel {
		patchPayloadTemplate := `[{ "op": "%s", "path": "/metadata/labels", "value": %s }]`
		raw, _ := json.Marshal(eip.Labels)
		patchPayload := fmt.Sprintf(patchPayloadTemplate, op, raw)
		if _, err := c.config.FabricClient.FabricV1().OvnEips().Patch(context.Background(), eip.Name,
			types.JSONPatchType, []byte(patchPayload), metav1.PatchOptions{}); err != nil {
			klog.Errorf("failed to patch label for ovn eip %s, %v", eip.Name, err)
			return err
		}
	}

	if len(eip.Annotations) == 0 {
		op = "add"
		needUpdateAnno = true
		eip.Annotations = map[string]string{
			util.VpcNatAnnotation: natName,
		}
	} else if eip.Annotations[util.VpcNatAnnotation] != natName {
		op = "replace"
		needUpdateAnno = true
		eip.Annotations[util.VpcNatAnnotation] = natName
	}
	if needUpdateAnno {
		patchPayloadTemplate := `[{ "op": "%s", "path": "/metadata/annotations", "value": %s }]`
		raw, _ := json.Marshal(eip.Annotations)
		patchPayload := fmt.Sprintf(patchPayloadTemplate, op, raw)
		if _, err := c.config.FabricClient.FabricV1().OvnEips().Patch(context.Background(), eip.Name,
			types.JSONPatchType, []byte(patchPayload), metav1.PatchOptions{}); err != nil {
			klog.Errorf("failed to patch annotation for ovn eip %s, %v", eip.Name, err)
			return err
		}
	}

	return err
}

func (c *Controller) syncOvnEipFinalizer(cl client.Client) error {
	eips := &fabricv1.OvnEipList{}
	return migrateFinalizers(cl, eips, func(i int) (client.Object, client.Object) {
		if i < 0 || i >= len(eips.Items) {
			return nil, nil
		}
		return eips.Items[i].DeepCopy(), eips.Items[i].DeepCopy()
	})
}

func (c *Controller) handleAddOrUpdateOvnEipFinalizer(cachedEip *fabricv1.OvnEip) error {
	if !cachedEip.DeletionTimestamp.IsZero() {
		return nil
	}
	newEip := cachedEip.DeepCopy()
	controllerutil.RemoveFinalizer(newEip, util.DeprecatedFinalizerName)
	controllerutil.RemoveFinalizer(newEip, util.LegacyControllerFinalizer)
	controllerutil.AddFinalizer(newEip, util.FabricControllerFinalizer)
	patch, err := util.GenerateMergePatchPayload(cachedEip, newEip)
	if err != nil {
		klog.Errorf("failed to generate patch payload for ovn eip '%s', %v", cachedEip.Name, err)
		return err
	}
	if _, err := c.config.FabricClient.FabricV1().OvnEips().Patch(context.Background(), cachedEip.Name,
		types.MergePatchType, patch, metav1.PatchOptions{}, ""); err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		klog.Errorf("failed to add finalizer for ovn eip '%s', %v", cachedEip.Name, err)
		return err
	}

	c.updateSubnetStatusQueue.Add(cachedEip.Spec.ExternalSubnet)
	return nil
}

func (c *Controller) handleDelOvnEipFinalizer(cachedEip *fabricv1.OvnEip) error {
	if len(cachedEip.GetFinalizers()) == 0 {
		return nil
	}
	var err error
	nat, err := c.getOvnEipNat(cachedEip.Name, cachedEip.Spec.V4Ip, cachedEip.Spec.V6Ip)
	if err != nil {
		err = fmt.Errorf("failed to get ovn eip nat: %w", err)
		klog.Error(err)
		return err
	}
	if nat != "" {
		err = fmt.Errorf("ovn eip '%s' is still in use, finalizer will not be removed", cachedEip.Name)
		klog.Error(err)
		return err
	}
	newEip := cachedEip.DeepCopy()
	controllerutil.RemoveFinalizer(newEip, util.DeprecatedFinalizerName)
	controllerutil.RemoveFinalizer(newEip, util.LegacyControllerFinalizer)
	controllerutil.RemoveFinalizer(newEip, util.FabricControllerFinalizer)
	patch, err := util.GenerateMergePatchPayload(cachedEip, newEip)
	if err != nil {
		klog.Errorf("failed to generate patch payload for ovn eip '%s', %v", cachedEip.Name, err)
		return err
	}
	if _, err := c.config.FabricClient.FabricV1().OvnEips().Patch(context.Background(), cachedEip.Name,
		types.MergePatchType, patch, metav1.PatchOptions{}, ""); err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		klog.Errorf("failed to remove finalizer from ovn eip '%s', %v", cachedEip.Name, err)
		return err
	}

	c.updateSubnetStatusQueue.AddAfter(cachedEip.Spec.ExternalSubnet, 300*time.Millisecond)
	return nil
}

func (c *Controller) getOvnEipNat(eipName, eipV4IP, eipV6IP string) (string, error) {
	usingDnat, usingFip, usingSnat := false, false, false
	check := func(selector labels.Selector) error {
		dnats, err := c.ovnDnatRulesLister.List(selector)
		if err != nil {
			klog.Errorf("failed to get ovn dnats, %v", err)
			return err
		}
		if len(dnats) != 0 {
			usingDnat = true
		}
		fips, err := c.ovnFipsLister.List(selector)
		if err != nil {
			klog.Errorf("failed to get ovn fips, %v", err)
			return err
		}
		if len(fips) != 0 {
			usingFip = true
		}
		snats, err := c.ovnSnatRulesLister.List(selector)
		if err != nil {
			klog.Errorf("failed to get ovn snats, %v", err)
			return err
		}
		if len(snats) != 0 {
			usingSnat = true
		}
		return nil
	}

	if eipV4IP != "" {
		if err := check(labels.SelectorFromSet(labels.Set{util.EipV4IpLabel: eipV4IP})); err != nil {
			return "", err
		}
	}
	if eipV6IP != "" {
		if err := check(labels.SelectorFromSet(labels.Set{util.EipV6IpLabel: util.IPv6ToLabelValue(eipV6IP)})); err != nil {
			return "", err
		}
	}

	// a rule gets its labels only once it is reconciled, its spec names the eip from the start
	if eipName != "" {
		dnats, err := c.ovnDnatRulesLister.List(labels.Everything())
		if err != nil {
			klog.Errorf("failed to get ovn dnats, %v", err)
			return "", err
		}
		fips, err := c.ovnFipsLister.List(labels.Everything())
		if err != nil {
			klog.Errorf("failed to get ovn fips, %v", err)
			return "", err
		}
		snats, err := c.ovnSnatRulesLister.List(labels.Everything())
		if err != nil {
			klog.Errorf("failed to get ovn snats, %v", err)
			return "", err
		}
		usingDnat = usingDnat || slices.ContainsFunc(dnats, func(r *fabricv1.OvnDnatRule) bool { return r.Spec.OvnEip == eipName })
		usingFip = usingFip || slices.ContainsFunc(fips, func(r *fabricv1.OvnFip) bool { return r.Spec.OvnEip == eipName })
		usingSnat = usingSnat || slices.ContainsFunc(snats, func(r *fabricv1.OvnSnatRule) bool { return r.Spec.OvnEip == eipName })
	}

	nats := make([]string, 0, 3)
	if usingDnat {
		nats = append(nats, util.DnatUsingEip)
	}
	if usingFip {
		nats = append(nats, util.FipUsingEip)
	}
	if usingSnat {
		nats = append(nats, util.SnatUsingEip)
	}
	return strings.Join(nats, ","), nil
}
