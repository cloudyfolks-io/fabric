package frr

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"slices"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/dynamic"
	kubeinformers "k8s.io/client-go/informers"
	listerv1 "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/retry"
	"k8s.io/klog/v2"
	ctrlcache "sigs.k8s.io/controller-runtime/pkg/cache"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	fabricinformer "github.com/cloudyfolks-io/fabric/pkg/client/informers/externalversions"
	fabriclister "github.com/cloudyfolks-io/fabric/pkg/client/listers/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

type Controller struct {
	config  *Configuration
	applier *Applier

	bgpConfLister fabriclister.BgpConfLister
	bgpConfSynced cache.InformerSynced
	vpcLister     fabriclister.VpcLister
	vpcSynced     cache.InformerSynced
	nodeLister    listerv1.NodeLister
	nodeSynced    cache.InformerSynced
	podLister     listerv1.PodLister
	podSynced     cache.InformerSynced

	informerFactory       kubeinformers.SharedInformerFactory
	podInformerFactory    kubeinformers.SharedInformerFactory
	fabricInformerFactory fabricinformer.SharedInformerFactory

	// dynamicClient reads objects that have no Go type.
	dynamicClient dynamic.Interface

	// externalNetworks serves the networks whose addresses FRR may announce.
	externalNetworks ctrlcache.Cache

	trigger chan struct{}

	// neighbors are the neighbor addresses of the last rendered
	// configuration and isolation the state of their sessions; only the
	// Run loop uses them.
	neighbors []string
	isolation *isolationTracker
}

func NewController(config *Configuration) (*Controller, error) {
	informerFactory := kubeinformers.NewSharedInformerFactoryWithOptions(config.KubeClient, config.ResyncInterval,
		kubeinformers.WithTransform(util.TrimManagedFields),
		kubeinformers.WithTweakListOptions(func(listOption *metav1.ListOptions) {
			listOption.FieldSelector = "metadata.name=" + config.NodeName
			listOption.AllowWatchBookmarks = true
		}))
	podInformerFactory := kubeinformers.NewSharedInformerFactoryWithOptions(config.KubeClient, config.ResyncInterval,
		kubeinformers.WithTransform(util.TrimManagedFields),
		kubeinformers.WithTweakListOptions(func(listOption *metav1.ListOptions) {
			listOption.FieldSelector = "spec.nodeName=" + config.NodeName
			listOption.AllowWatchBookmarks = true
		}))
	fabricInformerFactory := fabricinformer.NewSharedInformerFactoryWithOptions(config.FabricClient, config.ResyncInterval,
		fabricinformer.WithTransform(util.TrimManagedFields),
		fabricinformer.WithTweakListOptions(func(listOption *metav1.ListOptions) {
			listOption.AllowWatchBookmarks = true
		}))

	bgpConfInformer := fabricInformerFactory.Fabric().V1().BgpConves()
	vpcInformer := fabricInformerFactory.Fabric().V1().Vpcs()
	nodeInformer := informerFactory.Core().V1().Nodes()
	podInformer := podInformerFactory.Core().V1().Pods()

	c := &Controller{
		config:                config,
		applier:               NewApplier(config.FrrDir),
		bgpConfLister:         bgpConfInformer.Lister(),
		bgpConfSynced:         bgpConfInformer.Informer().HasSynced,
		vpcLister:             vpcInformer.Lister(),
		vpcSynced:             vpcInformer.Informer().HasSynced,
		nodeLister:            nodeInformer.Lister(),
		nodeSynced:            nodeInformer.Informer().HasSynced,
		podLister:             podInformer.Lister(),
		podSynced:             podInformer.Informer().HasSynced,
		informerFactory:       informerFactory,
		podInformerFactory:    podInformerFactory,
		fabricInformerFactory: fabricInformerFactory,
		trigger:               make(chan struct{}, 1),
	}

	handler := cache.ResourceEventHandlerFuncs{
		AddFunc:    func(any) { c.requestReconcile() },
		UpdateFunc: func(any, any) { c.requestReconcile() },
		DeleteFunc: func(any) { c.requestReconcile() },
	}
	for _, informer := range []cache.SharedIndexInformer{
		bgpConfInformer.Informer(),
		vpcInformer.Informer(),
		nodeInformer.Informer(),
	} {
		if _, err := informer.AddEventHandler(handler); err != nil {
			return nil, err
		}
	}

	// custom resources have no protobuf
	restConfig := rest.CopyConfig(config.KubeRestConfig)
	restConfig.ContentType, restConfig.AcceptContentTypes = "", ""
	dynamicClient, err := dynamic.NewForConfig(restConfig)
	if err != nil {
		return nil, fmt.Errorf("create the dynamic client: %w", err)
	}
	c.dynamicClient = dynamicClient

	externalNetworks, err := newExternalNetworkCache(config.KubeRestConfig)
	if err != nil {
		return nil, err
	}
	c.externalNetworks = externalNetworks

	return c, nil
}

func (c *Controller) requestReconcile() {
	select {
	case c.trigger <- struct{}{}:
	default:
	}
}

func (c *Controller) Run(ctx context.Context) error {
	c.informerFactory.Start(ctx.Done())
	c.podInformerFactory.Start(ctx.Done())
	c.fabricInformerFactory.Start(ctx.Done())

	if !cache.WaitForCacheSync(ctx.Done(), c.bgpConfSynced, c.vpcSynced, c.nodeSynced, c.podSynced) {
		return errors.New("failed to wait for caches to sync")
	}
	if err := c.watchExternalNetworks(ctx); err != nil {
		return err
	}
	klog.Info("caches synced, starting reconcile loop")

	reassert := time.NewTicker(c.config.ReassertInterval)
	defer reassert.Stop()
	isolation := time.NewTicker(isolationCheckInterval)
	defer isolation.Stop()

	c.requestReconcile()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-c.trigger:
			time.Sleep(c.config.DebounceInterval)
			c.drainTrigger()
			c.reconcile()
		case <-reassert.C:
			c.reconcile()
		case <-isolation.C:
			c.checkIsolation()
		}
	}
}

func (c *Controller) drainTrigger() {
	select {
	case <-c.trigger:
	default:
	}
}

func nodeApplyState(serial string, st ApplyStatus) (string, string) {
	switch {
	case st.AppliedSerial == serial:
		return fabricv1.BgpNodeStateApplied, ""
	case st.ResultSerial == serial && st.ResultState == "error":
		return fabricv1.BgpNodeStateFailed, st.Detail
	default:
		return fabricv1.BgpNodeStatePending, "waiting for the FRR reload"
	}
}

// withNotice adds a notice to the message of a node status that is not
// Failed: a failure message stays as FRR reported it.
func withNotice(state, message, notice string) string {
	switch {
	case notice == "" || state == fabricv1.BgpNodeStateFailed:
		return message
	case message == "":
		return notice
	default:
		return message + "; " + notice
	}
}

func (c *Controller) reconcile() {
	conf, err := c.selectedBgpConf()
	if err != nil {
		klog.Errorf("failed to select the bgp-conf: %v", err)
		return
	}

	input, notice, err := c.desiredInput()
	if err != nil {
		klog.Errorf("failed to compute desired FRR configuration: %v", err)
		if conf != nil {
			c.reportNodeState(conf.Name, fabricv1.BgpNodeStateFailed, "", err.Error())
		}
		return
	}
	c.neighbors = c.neighbors[:0]
	for _, n := range input.Neighbors {
		c.neighbors = append(c.neighbors, n.Address)
	}
	if c.config.EnableMetrics {
		c.refreshMetrics(input)
	}

	s, err := c.applier.Apply(Render(input))
	if err != nil {
		klog.Errorf("failed to apply FRR configuration: %v", err)
		if conf != nil {
			c.reportNodeState(conf.Name, fabricv1.BgpNodeStateFailed, "", err.Error())
		}
		return
	}

	st := c.applier.Status()
	state, message := nodeApplyState(s, st)
	message = withNotice(state, message, notice)
	switch state {
	case fabricv1.BgpNodeStateApplied:
		klog.V(5).Infof("FRR configuration %s applied", s)
	case fabricv1.BgpNodeStateFailed:
		klog.Errorf("FRR reload failed for configuration %s: %s", s, st.Detail)
	default:
		klog.V(3).Infof("FRR configuration %s pending, applied %s", s, st.AppliedSerial)
	}
	if conf != nil {
		c.reportNodeState(conf.Name, state, s, message)
		c.purgeStaleTables(conf)
	}
}

func (c *Controller) purgeStaleTables(conf *fabricv1.BgpConf) {
	vpcs, err := c.vpcLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("failed to list vpcs for the stale table purge: %v", err)
		return
	}
	owned := make(map[uint32]struct{}, len(vpcs)+len(conf.Spec.RedistributeTables))
	for _, vpc := range vpcs {
		if dr := vpc.Spec.DynamicRouting; dr.IsEnabled() && dr.VrfID != 0 {
			owned[dr.VrfID] = struct{}{}
		}
	}
	for _, table := range conf.Spec.RedistributeTables {
		owned[table] = struct{}{}
	}
	purged, err := purgeStaleOvnRoutes(owned)
	if err != nil {
		klog.Errorf("failed to purge stale ovn routes: %v", err)
		return
	}
	if purged > 0 {
		klog.Infof("purged %d ovn routes from tables no vpc owns", purged)
	}
}

func (c *Controller) selectedBgpConf() (*fabricv1.BgpConf, error) {
	node, err := c.nodeLister.Get(c.config.NodeName)
	if err != nil {
		return nil, fmt.Errorf("failed to get node %s: %w", c.config.NodeName, err)
	}
	return c.selectBgpConf(node)
}

func (c *Controller) reportNodeState(confName, state, serial, message string) {
	confs := c.config.FabricClient.FabricV1().BgpConves()
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		conf, err := confs.Get(context.Background(), confName, metav1.GetOptions{})
		if err != nil {
			if k8serrors.IsNotFound(err) {
				return nil
			}
			return err
		}
		newConf := conf.DeepCopy()
		nodes := make([]fabricv1.BgpNodeStatus, 0, len(newConf.Status.Nodes)+1)
		var current *fabricv1.BgpNodeStatus
		for i := range newConf.Status.Nodes {
			if newConf.Status.Nodes[i].Node == c.config.NodeName {
				current = &newConf.Status.Nodes[i]
				continue
			}
			nodes = append(nodes, newConf.Status.Nodes[i])
		}
		if current != nil && current.State == state && current.Serial == serial && current.Message == message {
			return nil
		}
		nodes = append(nodes, fabricv1.BgpNodeStatus{
			Node:           c.config.NodeName,
			Serial:         serial,
			State:          state,
			Message:        message,
			LastUpdateTime: metav1.Now(),
		})
		sort.Slice(nodes, func(i, j int) bool { return nodes[i].Node < nodes[j].Node })
		newConf.Status.Nodes = nodes
		_, err = confs.UpdateStatus(context.Background(), newConf, metav1.UpdateOptions{})
		return err
	})
	if err != nil {
		klog.Errorf("failed to report the FRR state of node %s on bgp-conf %s: %v", c.config.NodeName, confName, err)
	}
}

// desiredInput returns the FRR configuration of the node and a notice for
// the node status of the bgp-conf, empty when there is nothing to report.
func (c *Controller) desiredInput() (RenderInput, string, error) {
	node, err := c.nodeLister.Get(c.config.NodeName)
	if err != nil {
		return RenderInput{}, "", fmt.Errorf("failed to get node %s: %w", c.config.NodeName, err)
	}

	conf, err := c.selectBgpConf(node)
	if err != nil {
		return RenderInput{}, "", err
	}
	if conf == nil {
		return RenderInput{NodeName: c.config.NodeName}, "", nil
	}

	routerID, notice, err := nodeRouterID(node, conf)
	if err != nil {
		return RenderInput{}, "", err
	}

	vpcs, err := c.collectVpcAdvertisements()
	if err != nil {
		return RenderInput{}, "", err
	}

	hostRoutes, err := c.collectHostRouteEntries()
	if err != nil {
		return RenderInput{}, "", err
	}
	input := BuildRenderInput(conf, c.config.NodeName, routerID, vpcs)
	if slices.Contains(strings.Split(os.Getenv("FABRIC_HANDOFF_GATEWAYS"), ","), c.config.NodeName) {
		input.ServiceVIP = os.Getenv("FABRIC_HANDOFF_SERVICE_IP")
	}
	if ref := conf.Spec.PasswordSecretRef; ref != nil {
		password, err := c.sessionPassword(ref)
		if err != nil {
			return RenderInput{}, "", fmt.Errorf("bgp-conf %s: %w", conf.Name, err)
		}
		for i := range input.Neighbors {
			input.Neighbors[i].Password = password
		}
	}
	input.AdvertiseFilter = mergeAdvertiseEntries(input.AdvertiseFilter, hostRoutes)
	if err = ValidateRenderInput(input); err != nil {
		return RenderInput{}, "", fmt.Errorf("invalid configuration from bgp-conf %s: %w", conf.Name, err)
	}
	return input, notice, nil
}

// sessionPassword reads the Secret on every reconciliation: the agent may get
// the Secrets of one namespace, but not watch them.
func (c *Controller) sessionPassword(ref *fabricv1.BgpSecretKeyRef) (string, error) {
	secret, err := c.config.KubeClient.CoreV1().Secrets(ref.Namespace).Get(context.Background(), ref.Name, metav1.GetOptions{})
	if err != nil {
		return "", fmt.Errorf("failed to get the password secret %s/%s: %w", ref.Namespace, ref.Name, err)
	}
	key := cmp.Or(ref.Key, "password")
	if len(secret.Data[key]) == 0 {
		return "", fmt.Errorf("the password secret %s/%s has no key %s", ref.Namespace, ref.Name, key)
	}
	return string(secret.Data[key]), nil
}

// nodeRouterID returns the BGP router id of the node and a notice for the
// node status. Every BGP speaker needs its own router id, and one bgp-conf
// selects every gateway node, so a value on the bgp-conf must not be used by
// more than one node: peers reject or flap sessions of speakers that share an
// id. In order:
//
//   - the BgpRouterIDAnnotation of the node;
//   - spec.routerId, only on the node that owns that address;
//   - the IPv4 InternalIP of the node.
//
// A spec.routerId that is not an address of the node is ignored with a
// notice. The id is checked to be IPv4 by ValidateRenderInput.
func nodeRouterID(node *corev1.Node, conf *fabricv1.BgpConf) (string, string, error) {
	if id := strings.TrimSpace(node.Annotations[util.BgpRouterIDAnnotation]); id != "" {
		return id, "", nil
	}
	internal, _ := util.GetNodeInternalIP(*node)
	if spec := conf.Spec.RouterID; spec != "" {
		if nodeOwnsAddress(node, spec) {
			return spec, "", nil
		}
		if internal == "" {
			return "", "", fmt.Errorf("spec.routerId %s of bgp-conf %s is not an address of node %s and the node has no IPv4 internal address: set the %s annotation on the node",
				spec, conf.Name, node.Name, util.BgpRouterIDAnnotation)
		}
		return internal, fmt.Sprintf("spec.routerId %s is not an address of this node and would be shared by every node of the bgp-conf, using %s: set the %s annotation to choose the id of a node",
			spec, internal, util.BgpRouterIDAnnotation), nil
	}
	if internal == "" {
		return "", "", fmt.Errorf("node %s has no IPv4 internal address, set the %s annotation on the node", node.Name, util.BgpRouterIDAnnotation)
	}
	return internal, "", nil
}

func nodeOwnsAddress(node *corev1.Node, address string) bool {
	want, err := netip.ParseAddr(address)
	if err != nil {
		return false
	}
	for _, addr := range node.Status.Addresses {
		if got, err := netip.ParseAddr(addr.Address); err == nil && got == want {
			return true
		}
	}
	return false
}

func (c *Controller) refreshMetrics(input RenderInput) {
	neighbors := make([]string, 0, len(input.Neighbors))
	for _, n := range input.Neighbors {
		neighbors = append(neighbors, n.Address)
	}
	peers, prefixes := c.bgpState(input.LocalASN != 0)
	setMetrics(metricsInput{
		node:        c.config.NodeName,
		neighbors:   neighbors,
		vpcs:        input.Vpcs,
		peers:       peers,
		prefixes:    prefixes,
		tableRoutes: tableRouteCount,
	})
}

func (c *Controller) bgpState(bgpRendered bool) (map[string]BgpPeer, map[string]int) {
	peers := map[string]BgpPeer{}
	prefixes := map[string]int{}
	if !bgpRendered {
		return peers, prefixes
	}
	if data, ok := readSnapshot(c.config.FrrDir, bgpSummaryFileName); ok {
		parsed, err := ParseBgpSummary(data)
		if err != nil {
			klog.Warningf("failed to read the bgp summary snapshot: %v", err)
		} else {
			peers = parsed
		}
	}
	if data, ok := readSnapshot(c.config.FrrDir, bgpRoutesFileName); ok {
		parsed, err := CountPrefixesByNextHop(data)
		if err != nil {
			klog.Warningf("failed to read the bgp routes snapshot: %v", err)
		} else {
			prefixes = parsed
		}
	}
	return peers, prefixes
}

func (c *Controller) selectBgpConf(node *corev1.Node) (*fabricv1.BgpConf, error) {
	confs, err := c.bgpConfLister.List(labels.Everything())
	if err != nil {
		return nil, fmt.Errorf("failed to list bgp-confs: %w", err)
	}

	var matched []*fabricv1.BgpConf
	for _, conf := range confs {
		if len(conf.Spec.NodeSelector) == 0 {
			continue
		}
		if labels.SelectorFromSet(conf.Spec.NodeSelector).Matches(labels.Set(node.Labels)) {
			matched = append(matched, conf)
		}
	}
	if len(matched) == 0 {
		return nil, nil
	}
	sort.Slice(matched, func(i, j int) bool { return matched[i].Name < matched[j].Name })
	if len(matched) > 1 {
		names := make([]string, 0, len(matched))
		for _, conf := range matched {
			names = append(names, conf.Name)
		}
		klog.Warningf("multiple bgp-confs match node %s: %s, using %s", c.config.NodeName, strings.Join(names, ", "), matched[0].Name)
	}
	return matched[0], nil
}

func (c *Controller) collectVpcAdvertisements() ([]VpcAdvertisement, error) {
	vpcs, err := c.vpcLister.List(labels.Everything())
	if err != nil {
		return nil, fmt.Errorf("failed to list vpcs: %w", err)
	}
	if vpcs, err = c.withOldExternalPorts(vpcs); err != nil {
		return nil, err
	}
	return vpcAdvertisements(vpcs, netDevicePresent), nil
}

func netDevicePresent(name string) bool {
	_, err := os.Stat("/sys/class/net/" + name)
	return err == nil
}

func vrfDeviceName(dr *fabricv1.VpcDynamicRouting) string {
	if dr.VrfName != "" {
		return dr.VrfName
	}
	return fmt.Sprintf("ovnvrf%d", dr.VrfID)
}

func vpcAdvertisements(vpcs []*fabricv1.Vpc, devicePresent func(string) bool) []VpcAdvertisement {
	result := make([]VpcAdvertisement, 0, len(vpcs))
	for _, vpc := range vpcs {
		dr := vpc.Spec.DynamicRouting
		if !dr.IsEnabled() {
			continue
		}
		if dr.VrfID == 0 {
			klog.Warningf("vpc %s has dynamic routing enabled without an explicit vrfId, skipping advertisement", vpc.Name)
			continue
		}
		if device := vrfDeviceName(dr); devicePresent(device) {
			klog.Warningf("vpc %s: vrf device %s owns table %d and FRR table-direct does not follow routes of a vrf table, set maintainVrf to false, skipping advertisement", vpc.Name, device, dr.VrfID)
			continue
		}
		lrpIP, err := lrpAddress(vpc)
		if err != nil {
			klog.Warningf("vpc %s: %v, skipping advertisement", vpc.Name, err)
			continue
		}
		result = append(result, VpcAdvertisement{
			VpcName: vpc.Name,
			TableID: dr.VrfID,
			LrpIP:   lrpIP,
		})
	}
	return result
}

func (c *Controller) collectHostRouteEntries() ([]string, error) {
	networks := &netv1.ExternalNetworkList{}
	if err := c.externalNetworks.List(context.Background(), networks); err != nil {
		return nil, fmt.Errorf("failed to list external networks: %w", err)
	}
	return hostRouteEntries(bgpExternalNetworkCIDRs(networks.Items)), nil
}

func hostRouteEntries(cidrBlocks []string) []string {
	entries := make([]string, 0, len(cidrBlocks))
	for _, block := range cidrBlocks {
		for cidr := range strings.SplitSeq(block, ",") {
			if cidr == "" || util.CheckProtocol(cidr) != fabricv1.ProtocolIPv4 {
				continue
			}
			entries = append(entries, cidr+" ge 32 le 32")
		}
	}
	sort.Strings(entries)
	return slices.Compact(entries)
}

func mergeAdvertiseEntries(base, extra []string) []string {
	merged := slices.Clone(base)
	for _, entry := range extra {
		if !slices.Contains(merged, entry) {
			merged = append(merged, entry)
		}
	}
	return merged
}

func lrpAddress(vpc *fabricv1.Vpc) (string, error) {
	addresses := externalLrpAddresses(vpc)
	if subnet := vpc.Spec.DynamicRouting.ExternalSubnet; subnet != "" {
		if address := addresses[subnet]; address != "" {
			return address, nil
		}
		return "", fmt.Errorf("no ready lrp on external subnet %s named by dynamicRouting.externalSubnet", subnet)
	}
	var candidates []string
	for subnet, address := range addresses {
		if len(vpc.Spec.ExtraExternalSubnets) == 1 && subnet != vpc.Spec.ExtraExternalSubnets[0] {
			continue
		}
		candidates = append(candidates, address)
	}
	switch len(candidates) {
	case 0:
		return "", errors.New("no ready lrp on the external subnet")
	case 1:
		return candidates[0], nil
	default:
		return "", fmt.Errorf("%d gateway lrps, dynamicRouting.externalSubnet must name the one whose lrp is the bgp next hop", len(candidates))
	}
}

// externalLrpAddresses returns the IPv4 address of the router ports of the VPC by
// external subnet. A port that the status of the VPC does not have yet has the OvnEip of
// an earlier release: the agent must not withdraw its routes during an upgrade.

// externalLrpAddresses returns the IPv4 address of the router ports of the VPC by
// external subnet.
func externalLrpAddresses(vpc *fabricv1.Vpc) map[string]string {
	addresses := map[string]string{}
	for _, port := range vpc.Status.ExternalPorts {
		if address, _ := util.SplitStringIP(port.IP); address != "" {
			addresses[port.Subnet] = address
		}
	}
	return addresses
}

// An OvnEip of type lrp kept the address of a router port before the status of the Vpc
// did. It is read without its Go type.
var ovnEipResource = fabricv1.SchemeGroupVersion.WithResource("ovn-eips")

// withOldExternalPorts adds the ports that the status of a VPC does not have yet from the
// OvnEips of an earlier release: the agent must not withdraw its routes during an
// upgrade. A VPC that it changes is a copy.
func (c *Controller) withOldExternalPorts(vpcs []*fabricv1.Vpc) ([]*fabricv1.Vpc, error) {
	if !slices.ContainsFunc(vpcs, func(v *fabricv1.Vpc) bool { return v.Spec.DynamicRouting.IsEnabled() }) {
		return vpcs, nil
	}
	eips, err := c.dynamicClient.Resource(ovnEipResource).List(context.Background(), metav1.ListOptions{})
	if k8serrors.IsNotFound(err) {
		return vpcs, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to list ovn-eips: %w", err)
	}
	result := slices.Clone(vpcs)
	for i, vpc := range vpcs {
		if !vpc.Spec.DynamicRouting.IsEnabled() {
			continue
		}
		stored := externalLrpAddresses(vpc)
		changed := vpc.DeepCopy()
		for _, eip := range eips.Items {
			subnet, _, _ := unstructured.NestedString(eip.Object, "spec", "externalSubnet")
			kind, _, _ := unstructured.NestedString(eip.Object, "spec", "type")
			ip, _, _ := unstructured.NestedString(eip.Object, "status", "v4Ip")
			if kind == util.OvnEipTypeLRP && subnet != "" && ip != "" && eip.GetName() == vpc.Name+"-"+subnet && stored[subnet] == "" {
				changed.Status.ExternalPorts = append(changed.Status.ExternalPorts, fabricv1.VpcExternalPort{Subnet: subnet, IP: ip})
			}
		}
		result[i] = changed
	}
	return result, nil
}
