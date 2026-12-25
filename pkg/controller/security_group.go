package controller

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"reflect"
	"slices"
	"strings"
	"unicode"

	"github.com/cnf/structhash"
	v1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/ovs"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

func (c *Controller) enqueueAddSg(obj any) {
	key := cache.MetaObjectToName(obj.(*fabricv1.SecurityGroup)).String()
	klog.V(3).Infof("enqueue add securityGroup %s", key)
	c.addOrUpdateSgQueue.Add(key)
	c.enqueueSgsWaitingFor(key)
}

// enqueueSgsWaitingFor retries the groups that failed because their rules name
// a group that did not exist. Their ports are denied until they are applied.
func (c *Controller) enqueueSgsWaitingFor(name string) {
	sgs, err := c.sgsLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("failed to list security groups: %v", err)
		return
	}
	for _, sg := range sgs {
		if sg.Status.ObservedGeneration == sg.Generation && sg.Status.PortGroup != "" {
			continue
		}
		if slices.ContainsFunc(slices.Concat(sg.Spec.IngressRules, sg.Spec.EgressRules), func(rule fabricv1.SecurityGroupRule) bool {
			return rule.RemoteType == fabricv1.SgRemoteTypeSg && rule.RemoteSecurityGroup == name
		}) {
			c.addOrUpdateSgQueue.Add(sg.Name)
		}
	}
}

func (c *Controller) enqueueUpdateSg(oldObj, newObj any) {
	oldSg := oldObj.(*fabricv1.SecurityGroup)
	newSg := newObj.(*fabricv1.SecurityGroup)
	if !reflect.DeepEqual(oldSg.Spec, newSg.Spec) {
		key := cache.MetaObjectToName(newSg).String()
		klog.V(3).Infof("enqueue update securityGroup %s", key)
		c.addOrUpdateSgQueue.Add(key)
	}
}

func (c *Controller) enqueueDeleteSg(obj any) {
	var sg *fabricv1.SecurityGroup
	switch t := obj.(type) {
	case *fabricv1.SecurityGroup:
		sg = t
	case cache.DeletedFinalStateUnknown:
		s, ok := t.Obj.(*fabricv1.SecurityGroup)
		if !ok {
			klog.Warningf("unexpected object type: %T", t.Obj)
			return
		}
		sg = s
	default:
		klog.Warningf("unexpected type: %T", obj)
		return
	}

	key := cache.MetaObjectToName(sg).String()
	klog.V(3).Infof("enqueue delete securityGroup %s", key)
	c.delSgQueue.Add(key)
}

func (c *Controller) initDefaultDenyAllSecurityGroup() error {
	pgName := ovs.GetSgPortGroupName(util.DenyAllSecurityGroup)
	if err := c.OVNNbClient.CreatePortGroup(pgName, map[string]string{
		"type": "security_group",
		sgKey:  util.DenyAllSecurityGroup,
	}); err != nil {
		klog.Errorf("create port group for sg %s: %v", util.DenyAllSecurityGroup, err)
		return err
	}

	if err := c.OVNNbClient.CreateSgDenyAllACL(util.DenyAllSecurityGroup); err != nil {
		klog.Errorf("create deny all acl for sg %s: %v", util.DenyAllSecurityGroup, err)
		return err
	}

	c.addOrUpdateSgQueue.Add(util.DenyAllSecurityGroup)
	return nil
}

func (c *Controller) syncSecurityGroup() error {
	sgs, err := c.sgsLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("failed to list security groups: %v", err)
		return err
	}
	for _, sg := range sgs {
		// An object stored before a validation existed must not stop the
		// controller from starting.
		if err := c.validateSgRule(sg); err != nil {
			klog.Errorf("skip syncing invalid security group %s: %v", sg.Name, err)
			continue
		}
		lost, err := c.OVNNbClient.SGLostACL(sg)
		if err != nil {
			err = fmt.Errorf("failed to check if security group %s lost acl: %w", sg.Name, err)
			klog.Error(err)
			return err
		}
		if lost {
			if err := c.handleAddOrUpdateSg(sg.Name, true); err != nil {
				klog.Errorf("failed to sync security group %s: %v", sg.Name, err)
			}
		}
	}
	return nil
}

func (c *Controller) updateDenyAllSgPorts() error {
	lsps, err := c.OVNNbClient.ListNormalLogicalSwitchPorts(true, map[string]string{sgsKey: ""})
	if err != nil {
		klog.Errorf("list logical switch ports with security_groups is not empty: %v", err)
		return err
	}

	addPorts := make([]string, 0, len(lsps))
	for _, lsp := range lsps {
		addPorts = append(addPorts, lsp.Name)
	}
	pgName := ovs.GetSgPortGroupName(util.DenyAllSecurityGroup)

	klog.V(6).Infof("setting ports of port group %s to %v", pgName, addPorts)
	if err = c.OVNNbClient.PortGroupSetPorts(pgName, addPorts); err != nil {
		klog.Error(err)
		return err
	}

	return nil
}

func (c *Controller) handleAddOrUpdateSg(key string, force bool) error {
	c.sgKeyMutex.LockKey(key)
	defer func() { _ = c.sgKeyMutex.UnlockKey(key) }()
	klog.Infof("handle add/update security group %s", key)

	if key == util.DenyAllSecurityGroup {
		if err := c.updateDenyAllSgPorts(); err != nil {
			klog.Errorf("update sg deny all policy failed. %v", err)
			return err
		}
	}

	cachedSg, err := c.sgsLister.Get(key)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		klog.Error(err)
		return err
	}
	sg := cachedSg.DeepCopy()

	if err = c.validateSgRule(sg); err != nil {
		klog.Error(err)
		return err
	}

	pgName := ovs.GetSgPortGroupName(sg.Name)
	if err := c.OVNNbClient.CreatePortGroup(pgName, map[string]string{
		"type": "security_group",
		sgKey:  sg.Name,
	}); err != nil {
		klog.Errorf("create port group for sg %s: %v", sg.Name, err)
		return err
	}

	v4AsName := ovs.GetSgV4AssociatedName(sg.Name)
	v6AsName := ovs.GetSgV6AssociatedName(sg.Name)
	externalIDs := map[string]string{
		sgKey: sg.Name,
	}

	if err = c.OVNNbClient.CreateAddressSet(v4AsName, externalIDs); err != nil {
		klog.Errorf("create address set %s for sg %s: %v", v4AsName, key, err)
		return err
	}

	if err = c.OVNNbClient.CreateAddressSet(v6AsName, externalIDs); err != nil {
		klog.Errorf("create address set %s for sg %s: %v", v6AsName, key, err)
		return err
	}

	if err := c.syncSgACLs(sg, force); err != nil {
		if sg.Status != cachedSg.Status {
			return errors.Join(err, c.patchSgStatus(sg))
		}
		return err
	}
	if sg.Status != cachedSg.Status {
		if err := c.patchSgStatus(sg); err != nil {
			return err
		}
	}
	c.syncSgPortsQueue.Add(key)
	return nil
}

func (c *Controller) syncSgACLs(sg *fabricv1.SecurityGroup, force bool) error {
	ingressMd5 := hex.EncodeToString(structhash.Md5(sg.Spec.IngressRules, 1))
	egressMd5 := hex.EncodeToString(structhash.Md5(sg.Spec.EgressRules, 1))
	both := force || sg.Status.ObservedGeneration != sg.Generation || sg.Status.AllowSameGroupTraffic != sg.Spec.AllowSameGroupTraffic
	if both || !sg.Status.IngressLastSyncSuccess || sg.Status.IngressMd5 != ingressMd5 {
		if err := c.programSgDirection(sg, ovnnb.ACLDirectionToLport); err != nil {
			sg.Status.IngressLastSyncSuccess = false
			return err
		}
		sg.Status.IngressMd5 = ingressMd5
		sg.Status.IngressLastSyncSuccess = true
	}
	if both || !sg.Status.EgressLastSyncSuccess || sg.Status.EgressMd5 != egressMd5 {
		if err := c.programSgDirection(sg, ovnnb.ACLDirectionFromLport); err != nil {
			sg.Status.EgressLastSyncSuccess = false
			return err
		}
		sg.Status.EgressMd5 = egressMd5
		sg.Status.EgressLastSyncSuccess = true
	}
	sg.Status.PortGroup = ovs.GetSgPortGroupName(sg.Name)
	sg.Status.AllowSameGroupTraffic = sg.Spec.AllowSameGroupTraffic
	sg.Status.ObservedGeneration = sg.Generation
	return nil
}

func (c *Controller) programSgDirection(sg *fabricv1.SecurityGroup, direction string) error {
	// The SecurityGroup that owns the record writes the ACLs. Rules of an earlier release
	// that are still in the record would rank above its deny rules.
	if sg.Labels[netv1.LabelOwnerUID] != "" {
		return nil
	}
	if err := c.OVNNbClient.UpdateSgACL(sg, direction); err != nil {
		return err
	}
	return c.OVNNbClient.CreateSgBaseACL(sg.Name, direction)
}

func (c *Controller) validateSgRule(sg *fabricv1.SecurityGroup) error {
	// The engine does not program the rules of an owned record. A record of an earlier
	// release keeps them, and they may name a group that is gone since.
	if sg.Labels[netv1.LabelOwnerUID] != "" {
		return nil
	}
	allRules := slices.Concat(sg.Spec.IngressRules, sg.Spec.EgressRules)
	if err := util.ValidateSecurityGroupTier(sg.Spec.Tier); err != nil {
		return err
	}

	for _, rule := range allRules {
		if rule.IPVersion != "ipv4" && rule.IPVersion != "ipv6" {
			return errors.New("IPVersion should be 'ipv4' or 'ipv6'")
		}

		if rule.Priority < util.SecurityGroupPriorityMin || rule.Priority > util.SecurityGroupPriorityMax {
			return fmt.Errorf("priority '%d' is not in the range of %d to %d", rule.Priority, util.SecurityGroupPriorityMin, util.SecurityGroupPriorityMax)
		}

		if sg.Spec.Tier == util.SecurityGroupAPITierMaximum && rule.Policy == fabricv1.SgPolicyPass {
			return fmt.Errorf("policy pass not valid when the security group tier is maximum [%d]", util.SecurityGroupAPITierMaximum)
		}

		switch rule.RemoteType {
		case fabricv1.SgRemoteTypeAddress:
			if err := validateSgAddress(rule.IPVersion, rule.RemoteAddress); err != nil {
				return fmt.Errorf("remote address: %w", err)
			}
		case fabricv1.SgRemoteTypeSg:
			_, err := c.sgsLister.Get(rule.RemoteSecurityGroup)
			if err != nil {
				return fmt.Errorf("failed to get remote sg '%s', %w", rule.RemoteSecurityGroup, err)
			}
		default:
			return fmt.Errorf("not support sgRemoteType '%s'", rule.RemoteType)
		}

		if rule.LocalAddress != "" {
			if err := validateSgAddress(rule.IPVersion, rule.LocalAddress); err != nil {
				return fmt.Errorf("local address: %w", err)
			}
		}

		if err := fabricv1.ValidateSgProtocol(rule.Protocol); err != nil {
			return err
		}

		if rule.Protocol == fabricv1.SgProtocolTCP || rule.Protocol == fabricv1.SgProtocolUDP {
			if rule.PortRangeMin < 1 || rule.PortRangeMin > 65535 || rule.PortRangeMax < 1 || rule.PortRangeMax > 65535 {
				return errors.New("portRange is out of range")
			}
			if rule.PortRangeMin > rule.PortRangeMax {
				return errors.New("portRange err, range Minimum value greater than maximum value")
			}
			if rule.LocalAddress != "" {
				if rule.SourcePortRangeMin < 1 || rule.SourcePortRangeMin > 65535 || rule.SourcePortRangeMax < 1 || rule.SourcePortRangeMax > 65535 {
					return errors.New("sourcePortRange is out of range")
				}
				if rule.SourcePortRangeMin > rule.SourcePortRangeMax {
					return errors.New("sourcePortRange err, range Minimum value greater than maximum value")
				}
			}
		}
	}
	return nil
}

// validateSgAddress accepts one IP or CIDR of the rule's IP version. OVN ignores
// an ACL whose match it cannot parse, so anything else turns a drop rule off.
func validateSgAddress(ipVersion, address string) error {
	if util.IPToString(address) == "" {
		return fmt.Errorf("invalid IP or CIDR '%s'", address)
	}
	if (ipVersion == "ipv6") != strings.Contains(address, ":") {
		return fmt.Errorf("'%s' is not an %s address", address, ipVersion)
	}
	return nil
}

func (c *Controller) patchSgStatus(sg *fabricv1.SecurityGroup) error {
	payload, err := json.Marshal(map[string]any{
		"metadata": map[string]string{"resourceVersion": sg.ResourceVersion},
		"status":   sg.Status,
	})
	if err != nil {
		return err
	}
	if _, err := c.config.FabricClient.FabricV1().SecurityGroups().Patch(context.Background(), sg.Name, types.MergePatchType, payload, metav1.PatchOptions{}, "status"); err != nil {
		return fmt.Errorf("patch security group %s status: %w", sg.Name, err)
	}
	return nil
}

func (c *Controller) handleDeleteSg(key string) error {
	c.sgKeyMutex.LockKey(key)
	defer func() { _ = c.sgKeyMutex.UnlockKey(key) }()
	klog.Infof("handle delete security group %s", key)

	if err := c.OVNNbClient.DeleteSecurityGroup(key); err != nil {
		klog.Errorf("delete sg %s: %v", key, err)
		return err
	}

	return nil
}

func (c *Controller) syncSgLogicalPort(key string) error {
	c.sgKeyMutex.LockKey(key)
	defer func() { _ = c.sgKeyMutex.UnlockKey(key) }()
	klog.Infof("sync lsp for security group %s", key)

	// The deny-all membership does not depend on the group being ready.
	c.addOrUpdateSgQueue.Add(util.DenyAllSecurityGroup)

	sgPorts, err := c.OVNNbClient.ListLogicalSwitchPorts(false, map[string]string{"associated_sg_" + key: "true"}, nil)
	if err != nil {
		klog.Errorf("failed to find logical port, %v", err)
		return err
	}

	var ports, v4s, v6s, addresses []string
	for _, lsp := range sgPorts {
		ports = append(ports, lsp.Name)
		if len(lsp.PortSecurity) != 0 {
			addresses = lsp.PortSecurity
		} else {
			addresses = lsp.Addresses
		}
		var lspIPs []string
		for _, as := range addresses {
			if fields := strings.Fields(as); len(fields) > 1 {
				lspIPs = append(lspIPs, fields[1:]...)
			}
		}
		// Without port security the VIPs are only in the external IDs. An entry
		// that is not an address would break the whole address set.
		if len(lsp.PortSecurity) == 0 {
			for vip := range strings.SplitSeq(lsp.ExternalIDs["vips"], ",") {
				if net.ParseIP(vip) != nil {
					lspIPs = append(lspIPs, vip)
				}
			}
		}
		for _, address := range lspIPs {
			if strings.Contains(address, ":") {
				v6s = append(v6s, address)
			} else {
				v4s = append(v4s, address)
			}
		}
	}

	sg, err := c.sgsLister.Get(key)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			klog.Warningf("no security group %s", key)
			return nil
		}
		klog.Errorf("failed to get security group %s: %v", key, err)
		return err
	}

	if err = c.OVNNbClient.PortGroupSetPorts(sg.Status.PortGroup, ports); err != nil {
		klog.Errorf("add ports to port group %s: %v", sg.Status.PortGroup, err)
		return err
	}

	v4AsName := ovs.GetSgV4AssociatedName(key)
	if err := c.OVNNbClient.AddressSetUpdateAddress(v4AsName, v4s...); err != nil {
		klog.Errorf("set ips to address set %s: %v", v4AsName, err)
		return err
	}

	v6AsName := ovs.GetSgV6AssociatedName(key)
	if err := c.OVNNbClient.AddressSetUpdateAddress(v6AsName, v6s...); err != nil {
		klog.Errorf("set ips to address set %s: %v", v6AsName, err)
		return err
	}

	return nil
}

// podSecurityGroups returns the names in the pod's security group annotation,
// separated by commas and without white space or empty names.
func podSecurityGroups(pod *v1.Pod, provider string) string {
	annotation := pod.Annotations[fmt.Sprintf(util.SecurityGroupAnnotationTemplate, provider)]
	return strings.Join(strings.FieldsFunc(annotation, func(r rune) bool {
		return r == ',' || unicode.IsSpace(r)
	}), ",")
}

func (c *Controller) getPortSg(port *ovnnb.LogicalSwitchPort) ([]string, error) {
	var sgList []string
	for key, value := range port.ExternalIDs {
		if strings.HasPrefix(key, "associated_sg_") && value == "true" {
			sgName := strings.ReplaceAll(key, "associated_sg_", "")
			sgList = append(sgList, sgName)
		}
	}
	return sgList, nil
}

func (c *Controller) reconcilePortSg(portName, securityGroups string) error {
	port, err := c.OVNNbClient.GetLogicalSwitchPort(portName, false)
	if err != nil {
		klog.Errorf("failed to get logical switch port %s: %v", portName, err)
		return err
	}
	oldSgList, err := c.getPortSg(port)
	if err != nil {
		klog.Errorf("get port sg failed, %v", err)
		return err
	}
	klog.Infof("reconcile port sg, port='%s', oldSgList='%s', newSgList='%s'", portName, oldSgList, securityGroups)

	newSgList := strings.Split(securityGroups, ",")
	diffSgList := util.DiffStringSlice(oldSgList, newSgList)
	for _, sgName := range diffSgList {
		if sgName == "" {
			continue
		}
		needAssociated := "false"
		if slices.Contains(newSgList, sgName) {
			needAssociated = "true"
		}

		if err = c.OVNNbClient.SetLogicalSwitchPortExternalIDs(portName, map[string]string{"associated_sg_" + sgName: needAssociated}); err != nil {
			klog.Errorf("set logical switch port %s external_ids: %v", portName, err)
			return err
		}
		c.syncSgPortsQueue.Add(sgName)
	}

	if err = c.OVNNbClient.SetLogicalSwitchPortExternalIDs(portName, map[string]string{"security_groups": strings.ReplaceAll(securityGroups, ",", "/")}); err != nil {
		klog.Errorf("set logical switch port %s external_ids: %v", portName, err)
		return err
	}

	// The group events queued above may have been handled before
	// security_groups was written.
	c.addOrUpdateSgQueue.Add(util.DenyAllSecurityGroup)
	return nil
}
