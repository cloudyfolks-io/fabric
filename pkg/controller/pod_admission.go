package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"

	v1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/feature/nic"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/ovs"
	"github.com/cloudyfolks-io/fabric/pkg/request"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

// Values of netv1.LabelOwnerKind on the records that pods name.
const (
	ownerKindSubnet        = "Subnet"
	ownerKindNetwork       = "Network"
	ownerKindSecurityGroup = "SecurityGroup"
	ownerKindIPPool        = "IPPool"
)

var checkNIC = nic.Check

func refuse(reason, format string, args ...any) error {
	return &netapi.Refusal{Reason: reason, Message: fmt.Sprintf(format, args...)}
}

func (c *Controller) isPlatformNamespace(namespace string) bool {
	return slices.Contains(c.publicAPI.config().PlatformNamespaces, namespace)
}

// isTenantNamespace says whether the namespace has a network of its own on the public
// API and is none of the platform.
func (c *Controller) isTenantNamespace(namespace string) (bool, error) {
	if c.isPlatformNamespace(namespace) {
		return false, nil
	}
	networks := &netv1.NetworkList{}
	if err := c.publicAPI.reader.List(context.TODO(), networks, client.InNamespace(namespace), client.Limit(1)); err != nil {
		return false, fmt.Errorf("list the Networks of namespace %s: %w", namespace, err)
	}
	return len(networks.Items) != 0, nil
}

// publicObject reads the object that a reference "<namespace>/<name>" of a pod names.
func (c *Controller) publicObject(kind, namespace, name string, obj client.Object) error {
	if c.publicAPI.reader == nil {
		return fmt.Errorf("%s %s/%s: the network API is not started", kind, namespace, name)
	}
	if err := c.publicAPI.reader.Get(context.TODO(), types.NamespacedName{Namespace: namespace, Name: name}, obj); err != nil {
		return fmt.Errorf("%s %s/%s: %w", kind, namespace, name, err)
	}
	return nil
}

// subnetRecordName is the Subnet record that a logical_switch annotation of the pod
// names. The value may be "<namespace>/<name>" of a public Subnet. When it cannot be
// resolved the value comes back as it is.
func (c *Controller) subnetRecordName(_ *v1.Pod, value string) (string, error) {
	namespace, name, ok := strings.Cut(value, "/")
	if !ok {
		return value, nil
	}
	subnet := &netv1.Subnet{}
	if err := c.publicObject(ownerKindSubnet, namespace, name, subnet); err != nil {
		return value, err
	}
	return netapi.OVNName(subnet, subnet.Status.OVNName, netv1.RecordName), nil
}

// securityGroupRecords are the SecurityGroup records that a pod names for the interface of a
// provider on a Subnet record, separated by commas. A name may be "<namespace>/<name>" of a public SecurityGroup.
// With an error the names come back as far as they resolve, for who only has to sync
// the groups.
func (c *Controller) securityGroupRecords(pod *v1.Pod, provider string, subnet *fabricv1.Subnet) (string, error) {
	groups := podSecurityGroups(pod, provider)
	if c.publicAPI.reader == nil && strings.Contains(groups, "/") {
		return groups, fmt.Errorf("SecurityGroup references %s: the network API is not started", groups)
	}
	if c.publicAPI.reader == nil || groups == "" {
		return groups, nil
	}
	names := strings.Split(groups, ",")
	var errs []error
	for i, name := range names {
		record, err := c.securityGroupRecord(pod.Namespace, subnet, name)
		names[i] = record
		errs = append(errs, err)
	}
	return strings.Join(names, ","), errors.Join(errs...)
}

// permittedSecurityGroupRecords are the records of the groups that the pod names and may
// use. refused says why the others are left out.
func (c *Controller) permittedSecurityGroupRecords(pod *v1.Pod, provider string, subnet *fabricv1.Subnet) (records string, refused, err error) {
	groups := podSecurityGroups(pod, provider)
	if c.publicAPI.reader == nil || groups == "" {
		records, err = c.securityGroupRecords(pod, provider, subnet)
		return records, nil, err
	}
	var permitted []string
	var refusals []error
	for name := range strings.SplitSeq(groups, ",") {
		record, err := c.securityGroupRecord(pod.Namespace, subnet, name)
		var refusal *netapi.Refusal
		switch {
		case err == nil:
			permitted = append(permitted, record)
		case errors.As(err, &refusal) || k8serrors.IsNotFound(err):
			refusals = append(refusals, err)
		default:
			return "", nil, err
		}
	}
	return strings.Join(permitted, ","), errors.Join(refusals...), nil
}

// mayUseGroupsOf says whether a pod may name the SecurityGroups of namespace on an
// interface with this Subnet record: its own, and those of a platform namespace when the pod
// or the Subnet is of the platform. On a Subnet of the platform only its own namespace counts.
func (c *Controller) mayUseGroupsOf(podNamespace, namespace string, subnet *fabricv1.Subnet) bool {
	var subnetNamespace string
	if subnet.Labels[netv1.LabelOwnerKind] == ownerKindSubnet {
		subnetNamespace = subnet.Labels[netv1.LabelOwnerNamespace]
	}
	return netapi.MayUseSecurityGroup(c.publicAPI.config(), podNamespace, namespace, subnetNamespace)
}

func (c *Controller) securityGroupRecord(podNamespace string, subnet *fabricv1.Subnet, value string) (string, error) {
	record := value
	namespace, name, public := strings.Cut(value, "/")
	if public {
		if !c.mayUseGroupsOf(podNamespace, namespace, subnet) {
			return value, refuse(netv1.ReasonNotPermitted, "SecurityGroup %s is of another namespace", value)
		}
		group := &netv1.SecurityGroup{}
		if err := c.publicObject(ownerKindSecurityGroup, namespace, name, group); err != nil {
			return value, err
		}
		record = netapi.OVNName(group, group.Status.OVNName, netv1.SecurityGroupRecordName)
	}

	sg, err := c.sgsLister.Get(record)
	if k8serrors.IsNotFound(err) {
		// A port in a group that does not exist is not filtered.
		tenant, err := c.isTenantNamespace(podNamespace)
		if err != nil {
			return record, err
		}
		if public || tenant {
			return record, refuse(netv1.ReasonRefNotFound, "SecurityGroup %s does not exist", value)
		}
		return record, nil
	}
	if err != nil {
		return record, fmt.Errorf("SecurityGroup record %s: %w", record, err)
	}
	if sg.Labels[netv1.LabelOwnerUID] == "" {
		return record, nil
	}
	owner := sg.Labels[netv1.LabelOwnerNamespace]
	if sg.Labels[netv1.LabelOwnerKind] != ownerKindSecurityGroup || !c.mayUseGroupsOf(podNamespace, owner, subnet) {
		return record, refuse(netv1.ReasonNotPermitted, "SecurityGroup %s is of another namespace", value)
	}
	return record, nil
}

// admitPodNet refuses an interface on a Subnet of the public API that the pod may not
// use, and returns the annotations that the daemon needs.
func (c *Controller) admitPodNet(pod *v1.Pod, podNet *fabricNet) (patch map[string]any, err error) {
	record := podNet.Subnet
	public := record.Labels[netv1.LabelOwnerUID] != ""
	if c.publicAPI.reader == nil {
		if public {
			return nil, fmt.Errorf("the network API is not started, so Subnet record %s cannot be checked", record.Name)
		}
		return nil, nil
	}
	defer func() {
		if err != nil {
			c.releaseRefusedAddress(pod, podNet)
		}
	}()

	if !public {
		if record.Name == c.config.NodeSwitch || record.Name == c.config.ExternalGatewaySwitch {
			tenant, err := c.isTenantNamespace(pod.Namespace)
			if err != nil {
				return nil, err
			}
			if tenant {
				return nil, refuse(netv1.ReasonNotPermitted, "subnet %s is not for pods of namespace %s", record.Name, pod.Namespace)
			}
		}
		// Refused here and not at the port, so that the address is given back.
		if isOvnSubnet(record) {
			if _, err := c.securityGroupRecords(pod, podNet.ProviderName, record); err != nil {
				return nil, err
			}
		}
		return nil, nil
	}

	platform := c.isPlatformNamespace(pod.Namespace)
	if record.Labels[netv1.LabelOwnerKind] != ownerKindSubnet {
		if !platform {
			return nil, refuse(netv1.ReasonNotPermitted, "subnet %s is not for pods of namespace %s", record.Name, pod.Namespace)
		}
		return nil, nil
	}

	subnet := &netv1.Subnet{}
	err = c.publicObject(ownerKindSubnet, record.Labels[netv1.LabelOwnerNamespace], record.Labels[netv1.LabelOwnerName], subnet)
	switch {
	case k8serrors.IsNotFound(err):
		if !platform {
			return nil, refuse(netv1.ReasonRefNotFound, "the Subnet of record %s does not exist", record.Name)
		}
		return nil, nil
	case err != nil:
		return nil, err
	}

	allowed, err := netapi.MayAttach(context.TODO(), c.publicAPI.reader, c.publicAPI.config(), pod.Namespace, subnet)
	if err != nil {
		return nil, err
	}
	if !allowed {
		return nil, refuse(netv1.ReasonNotPermitted, "namespace %s may not attach to Subnet %s/%s", pod.Namespace, subnet.Namespace, subnet.Name)
	}
	if !platform {
		if err := c.checkTenantAnnotations(pod, podNet); err != nil {
			return nil, err
		}
	}

	groups, err := c.securityGroupRecords(pod, podNet.ProviderName, record)
	if err != nil {
		return nil, err
	}
	requested, err := requestedRates(pod, podNet.ProviderName)
	if err != nil {
		return nil, err
	}
	result, refusal := checkNIC(nicInput(subnet, requested, groups))
	if refusal != nil {
		return nil, refusal
	}
	patch = nic.Annotations(podNet.ProviderName, result)
	// Outside the default subnet a tenant pod sends from its own addresses only.
	if !platform && record.Name != c.config.DefaultLogicalSwitch && isOvnSubnet(record) {
		patch[fmt.Sprintf(util.PortSecurityAnnotationTemplate, podNet.ProviderName)] = "true"
	}
	return patch, nil
}

// releaseRefusedAddress gives back the address of a refused interface, so that pods that
// may not attach do not use up a subnet. An address with an IP record was given out
// before and stays.
func (c *Controller) releaseRefusedAddress(pod *v1.Pod, podNet *fabricNet) {
	podName := c.getNameByPod(pod)
	portName := ovs.PodNameToPortName(podName, pod.Namespace, podNet.ProviderName)
	if _, err := c.ipsLister.Get(portName); k8serrors.IsNotFound(err) {
		// An IPPool or a VIP can put the address in another subnet than that of the interface.
		c.ipam.ReleaseAddressByNic(cache.NewObjectName(pod.Namespace, podName).String(), portName, "")
	}
}

// checkTenantAnnotations refuses what only the platform may set on a pod.
func (c *Controller) checkTenantAnnotations(pod *v1.Pod, podNet *fabricNet) error {
	record := podNet.Subnet
	annotation := func(template string) string {
		return pod.Annotations[fmt.Sprintf(template, podNet.ProviderName)]
	}
	forbidden := func(template string) error {
		return refuse(netv1.ReasonNotPermitted, "namespace %s may not set %s", pod.Namespace, fmt.Sprintf(template, podNet.ProviderName))
	}

	if v := annotation(util.PortSecurityAnnotationTemplate); v != "" && v != "true" {
		return forbidden(util.PortSecurityAnnotationTemplate)
	}
	if v := annotation(util.RoutesAnnotationTemplate); v != "" && !c.routesByGatewayOf(record, v) {
		return forbidden(util.RoutesAnnotationTemplate)
	}
	// Both let the port use what is not its own: another address, or unknown unicast.
	if annotation(util.PortVipAnnotationTemplate) != "" {
		return forbidden(util.PortVipAnnotationTemplate)
	}
	if annotation(util.Layer2ForwardAnnotationTemplate) == "true" {
		return forbidden(util.Layer2ForwardAnnotationTemplate)
	}

	// The controller writes these itself, so a pod that is allocated again has them.
	if v := annotation(util.LogicalRouterAnnotationTemplate); v != "" && v != record.Spec.Vpc {
		return forbidden(util.LogicalRouterAnnotationTemplate)
	}
	var vlanID, providerNetwork string
	if record.Spec.Vlan != "" {
		vlan, err := c.vlansLister.Get(record.Spec.Vlan)
		if err != nil {
			return fmt.Errorf("vlan %s of subnet %s: %w", record.Spec.Vlan, record.Name, err)
		}
		vlanID, providerNetwork = strconv.Itoa(vlan.Spec.ID), vlan.Spec.Provider
	}
	if v := annotation(util.VlanIDAnnotationTemplate); v != "" && v != vlanID {
		return forbidden(util.VlanIDAnnotationTemplate)
	}
	if v := annotation(util.ProviderNetworkTemplate); v != "" && v != providerNetwork {
		return forbidden(util.ProviderNetworkTemplate)
	}

	return c.checkPodMAC(pod, podNet)
}

// routesByGatewayOf says whether the value of a routes annotation sends nothing anywhere
// but to the gateway of a Subnet of the platform, which is how a pod reaches the platform.
func (c *Controller) routesByGatewayOf(subnet *fabricv1.Subnet, value string) bool {
	if !c.isPlatformNamespace(subnet.Labels[netv1.LabelOwnerNamespace]) {
		return false
	}
	var routes []request.Route
	if err := json.Unmarshal([]byte(value), &routes); err != nil {
		return false
	}
	gateways := strings.Split(subnet.Spec.Gateway, ",")
	return !slices.ContainsFunc(routes, func(route request.Route) bool {
		hop := net.ParseIP(route.Gateway)
		return hop == nil || !slices.ContainsFunc(gateways, func(gateway string) bool { return hop.Equal(net.ParseIP(gateway)) })
	})
}

// isRestricted says whether a pod is held to what its own namespace has on an interface
// with this record: every namespace but the platform on the public API, and a tenant
// namespace everywhere.
func (c *Controller) isRestricted(namespace string, record *fabricv1.Subnet) (bool, error) {
	if c.publicAPI.reader == nil || c.isPlatformNamespace(namespace) {
		return false, nil
	}
	if record.Labels[netv1.LabelOwnerUID] != "" {
		return true, nil
	}
	return c.isTenantNamespace(namespace)
}

// checkPodRequest refuses an IPPool or a VIP that the pod may not take an address from.
// It runs before the allocation, which takes the address.
func (c *Controller) checkPodRequest(pod *v1.Pod, podNet *fabricNet) error {
	if c.publicAPI.reader == nil || c.isPlatformNamespace(pod.Namespace) {
		return nil
	}
	pool := pod.Annotations[fmt.Sprintf(util.IPPoolAnnotationTemplate, podNet.ProviderName)]
	vip := pod.Annotations[util.VipAnnotation]
	if pool == "" && vip == "" {
		return nil
	}
	restricted, err := c.isRestricted(pod.Namespace, podNet.Subnet)
	if err != nil {
		return err
	}
	if pool != "" {
		if err := c.checkPodPool(pod, podNet.Subnet.Name, pool, restricted); err != nil {
			return err
		}
	}
	if vip != "" {
		return c.checkPodVip(pod, podNet.Subnet.Name, vip, restricted)
	}
	return nil
}

// splitIPPool are the items of an ip_pool annotation: one name of an IPPool, or addresses.
func splitIPPool(value string) []string {
	var items []string
	if strings.ContainsRune(value, ';') {
		items = strings.Split(value, ";")
	} else {
		items = strings.Split(value, ",")
		if len(items) == 2 && util.CheckProtocol(items[0]) != util.CheckProtocol(items[1]) {
			items = []string{value}
		}
	}
	for i, item := range items {
		items[i] = strings.TrimSpace(item)
	}
	return items
}

// ipPoolName is the name of the IPPool that the items of an ip_pool annotation name.
func ipPoolName(items []string) (string, bool) {
	if len(items) != 1 || strings.ContainsRune(items[0], ',') || net.ParseIP(items[0]) != nil {
		return "", false
	}
	return items[0], true
}

// checkPodPool refuses the IPPool of another namespace, and for a restricted pod a pool
// that is not on the subnet of the interface.
func (c *Controller) checkPodPool(pod *v1.Pod, subnet, value string, restricted bool) error {
	name, ok := ipPoolName(splitIPPool(value))
	if !ok {
		return nil
	}
	pool, err := c.ippoolLister.Get(c.ipPoolRecordName(pod, name))
	// A name that does not resolve may be the record of another namespace.
	if k8serrors.IsNotFound(err) {
		pool, err = c.ippoolLister.Get(name)
	}
	if err != nil {
		return client.IgnoreNotFound(err)
	}
	owned := pool.Labels[netv1.LabelOwnerUID] != ""
	// A record that lists the namespace is shared with it.
	if owned && !slices.Contains(pool.Spec.Namespaces, pod.Namespace) &&
		(pool.Labels[netv1.LabelOwnerKind] != ownerKindIPPool || pool.Labels[netv1.LabelOwnerNamespace] != pod.Namespace) {
		return refuse(netv1.ReasonNotPermitted, "IPPool %s is of another namespace", name)
	}
	if (owned || restricted) && pool.Spec.Subnet != subnet {
		return refuse(netv1.ReasonNotPermitted, "IPPool %s is not on subnet %s", name, subnet)
	}
	return nil
}

// checkPodVip refuses the VIP of another namespace, and for a restricted pod a VIP that
// is not on the subnet of the interface.
func (c *Controller) checkPodVip(pod *v1.Pod, subnet, name string, restricted bool) error {
	vip, err := c.virtualIpsLister.Get(name)
	if err != nil {
		return client.IgnoreNotFound(err)
	}
	if vip.Spec.Namespace != pod.Namespace && (restricted || vip.Spec.Namespace != "") {
		return refuse(netv1.ReasonNotPermitted, "VIP %s is of another namespace", name)
	}
	if restricted && vip.Spec.Subnet != subnet {
		return refuse(netv1.ReasonNotPermitted, "VIP %s is not on subnet %s", name, subnet)
	}
	return nil
}

// keepPortSecurity says whether port security stays on for a pod that no longer asks for
// it. A restricted pod cannot switch it off once its port has it.
func (c *Controller) keepPortSecurity(pod *v1.Pod, podNet *fabricNet, portName string) (bool, error) {
	restricted, err := c.isRestricted(pod.Namespace, podNet.Subnet)
	if err != nil || !restricted {
		return false, err
	}
	port, err := c.OVNNbClient.GetLogicalSwitchPort(portName, true)
	if err != nil {
		return false, fmt.Errorf("get logical switch port %s: %w", portName, err)
	}
	if port == nil || len(port.PortSecurity) == 0 {
		return false, nil
	}
	c.recorder.Eventf(pod, v1.EventTypeWarning, "PodSecurityUpdateRefused",
		"namespace %s may not switch off %s", pod.Namespace, fmt.Sprintf(util.PortSecurityAnnotationTemplate, podNet.ProviderName))
	return true, nil
}

// checkPodMAC refuses a requested MAC that another port of the switch has.
func (c *Controller) checkPodMAC(pod *v1.Pod, podNet *fabricNet) error {
	requested := pod.Annotations[fmt.Sprintf(util.MacAddressAnnotationTemplate, podNet.ProviderName)]
	if podNet.InterfaceName != "" {
		if v := pod.Annotations[perInterfaceMACAnnotationKey(podNet.NadName, podNet.NadNamespace, podNet.InterfaceName)]; v != "" {
			requested = v
		}
	}
	if requested == "" {
		requested = podNet.MacRequest
	}
	if requested == "" || !isOvnSubnet(podNet.Subnet) {
		return nil
	}
	mac, err := net.ParseMAC(requested)
	if err != nil {
		return refuse(netv1.ReasonInvalid, "invalid MAC %q", requested)
	}
	same := func(address string) bool {
		other, err := net.ParseMAC(address)
		return err == nil && other.String() == mac.String()
	}
	taken := func() error {
		return refuse(netv1.ReasonAddressInUse, "MAC %s belongs to another port", mac)
	}

	record := podNet.Subnet
	ports, err := c.OVNNbClient.ListNormalLogicalSwitchPorts(false, map[string]string{ovs.LogicalSwitchKey: record.Name})
	if err != nil {
		return fmt.Errorf("list the ports of switch %s: %w", record.Name, err)
	}
	own := ovs.PodNameToPortName(c.getNameByPod(pod), pod.Namespace, podNet.ProviderName)
	for _, port := range ports {
		if port.Name == own {
			continue
		}
		for _, addresses := range port.Addresses {
			if first, _, _ := strings.Cut(addresses, " "); same(first) {
				return taken()
			}
		}
	}
	routerPort, err := c.OVNNbClient.GetLogicalRouterPort(record.Spec.Vpc+"-"+record.Name, true)
	if err != nil {
		return fmt.Errorf("get the router port of switch %s: %w", record.Name, err)
	}
	if routerPort != nil && same(routerPort.MAC) {
		return taken()
	}
	return nil
}

// requestedRates are the limits that the pod asks for, in Mbit/s.
func requestedRates(pod *v1.Pod, provider string) (netv1.Rates, error) {
	var errs []error
	rate := func(template string) int32 {
		key := fmt.Sprintf(template, provider)
		value := pod.Annotations[key]
		if value == "" {
			return 0
		}
		n, err := strconv.ParseInt(value, 10, 32)
		if err != nil || n < 0 {
			errs = append(errs, refuse(netv1.ReasonInvalid, "%s must be a whole number of Mbit/s, not %q", key, value))
			return 0
		}
		return int32(n)
	}
	rates := netv1.Rates{
		Ingress: rate(util.IngressRateAnnotationTemplate),
		Egress:  rate(util.EgressRateAnnotationTemplate),
	}
	return rates, errors.Join(errs...)
}

func nicInput(subnet *netv1.Subnet, requested netv1.Rates, groups string) nic.Input {
	return nic.Input{
		Bandwidth:        subnet.Spec.Bandwidth,
		Requested:        requested,
		PublicIPv6:       subnet.Spec.PublicIPv6,
		HasSecurityGroup: groups != "",
	}
}

// reconcilePodRates writes the limits that apply again after the request or the effective
// annotations of an attached pod changed. A request above the maximum is cut to it.
func (c *Controller) reconcilePodRates(pod *v1.Pod, podNets []*fabricNet) error {
	patch := util.KVPatch{}
	for _, podNet := range podNets {
		record := podNet.Subnet
		if c.publicAPI.reader == nil || record.Labels[netv1.LabelOwnerKind] != ownerKindSubnet ||
			pod.Annotations[fmt.Sprintf(util.AllocatedAnnotationTemplate, podNet.ProviderName)] != "true" {
			continue
		}
		subnet := &netv1.Subnet{}
		if err := c.publicObject(ownerKindSubnet, record.Labels[netv1.LabelOwnerNamespace], record.Labels[netv1.LabelOwnerName], subnet); err != nil {
			if k8serrors.IsNotFound(err) {
				continue
			}
			return err
		}
		requested, err := requestedRates(pod, podNet.ProviderName)
		if err != nil {
			c.recorder.Eventf(pod, v1.EventTypeWarning, "PodBandwidthRefused", "%s", err.Error())
		}
		if subnet.Spec.Bandwidth != nil {
			requested.Ingress = c.capRate(pod, "ingress", requested.Ingress, subnet.Spec.Bandwidth.Max.Ingress)
			requested.Egress = c.capRate(pod, "egress", requested.Egress, subnet.Spec.Bandwidth.Max.Egress)
		}
		// The group matters only for attaching, which this pod already did.
		result, refusal := checkNIC(nicInput(subnet, requested, podSecurityGroups(pod, podNet.ProviderName)))
		if refusal != nil {
			c.recorder.Eventf(pod, v1.EventTypeWarning, "PodBandwidthRefused", "%s", refusal.Error())
			continue
		}
		for key, value := range nic.Annotations(podNet.ProviderName, result) {
			current, ok := pod.Annotations[key]
			if want, set := value.(string); set != ok || want != current {
				patch[key] = value
			}
		}
	}
	if len(patch) == 0 {
		return nil
	}
	err := util.PatchAnnotations(c.config.KubeClient.CoreV1().Pods(pod.Namespace), pod.Name, patch)
	return client.IgnoreNotFound(err)
}

func (c *Controller) capRate(pod *v1.Pod, direction string, requested, maximum int32) int32 {
	if maximum == 0 || requested <= maximum {
		return requested
	}
	c.recorder.Eventf(pod, v1.EventTypeWarning, "PodBandwidthClamped", "%s rate %d is above the maximum %d of the Subnet", direction, requested, maximum)
	return maximum
}
