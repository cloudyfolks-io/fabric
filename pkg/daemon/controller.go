package daemon

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	nadutils "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/utils"
	"github.com/scylladb/go-set/strset"
	v1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes/scheme"
	typedcorev1 "k8s.io/client-go/kubernetes/typed/core/v1"
	listerv1 "k8s.io/client-go/listers/core/v1"
	netv1lister "k8s.io/client-go/listers/networking/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/klog/v2"
	k8sexec "k8s.io/utils/exec"
	kubevirtv1 "kubevirt.io/api/core/v1"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	fabricinformer "github.com/cloudyfolks-io/fabric/pkg/client/informers/externalversions"
	fabriclister "github.com/cloudyfolks-io/fabric/pkg/client/listers/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/ovs"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

type Controller struct {
	config *Configuration

	providerNetworksLister          fabriclister.ProviderNetworkLister
	providerNetworksSynced          cache.InformerSynced
	addOrUpdateProviderNetworkQueue workqueue.TypedRateLimitingInterface[string]
	deleteProviderNetworkQueue      workqueue.TypedRateLimitingInterface[*fabricv1.ProviderNetwork]
	// providerNetworkMutex serializes both queues: setup, teardown and the
	// shared ovn mappings must not interleave.
	providerNetworkMutex sync.Mutex
	handoff              *providerHandoff

	vlansLister fabriclister.VlanLister
	vlansSynced cache.InformerSynced

	subnetsLister fabriclister.SubnetLister
	subnetsSynced cache.InformerSynced
	subnetQueue   workqueue.TypedRateLimitingInterface[*subnetEvent]

	podsLister     listerv1.PodLister
	podsSynced     cache.InformerSynced
	updatePodQueue workqueue.TypedRateLimitingInterface[string]

	nodesLister     listerv1.NodeLister
	nodesSynced     cache.InformerSynced
	updateNodeQueue workqueue.TypedRateLimitingInterface[string]

	// uplinks tracks the carrier of the provider network interfaces; only
	// loopProviderUplinkCheck uses it.
	uplinks *uplinkTracker
	// gatewayHold times the readiness of the node; only
	// loopGatewayHoldCheck uses it.
	gatewayHold *gatewayHoldTracker

	servicesLister listerv1.ServiceLister
	servicesSynced cache.InformerSynced
	serviceQueue   workqueue.TypedRateLimitingInterface[*serviceEvent]

	caSecretLister listerv1.SecretLister
	caSecretSynced cache.InformerSynced
	ipsecQueue     workqueue.TypedRateLimitingInterface[string]

	serviceCIDRStore           *util.ServiceCIDRStore
	serviceCIDRLister          netv1lister.ServiceCIDRLister
	serviceCIDRSynced          cache.InformerSynced
	serviceCIDRInformerFactory informers.SharedInformerFactory

	recorder record.EventRecorder

	protocol string

	ControllerRuntime

	k8sExec k8sexec.Interface

	ipsecServiceStarted sync.Once

	fdbSyncChan   chan struct{}
	fdbSyncMutex  sync.Mutex
	vswitchClient ovs.Vswitch
}

func newTypedRateLimitingQueue[T comparable](name string, rateLimiter workqueue.TypedRateLimiter[T]) workqueue.TypedRateLimitingInterface[T] {
	if rateLimiter == nil {
		rateLimiter = workqueue.DefaultTypedControllerRateLimiter[T]()
	}
	return workqueue.NewTypedRateLimitingQueueWithConfig(rateLimiter, workqueue.TypedRateLimitingQueueConfig[T]{Name: name})
}

func NewController(config *Configuration,
	stopCh <-chan struct{},
	podInformerFactory, nodeInformerFactory, caSecretInformerFactory informers.SharedInformerFactory,
	fabricInformerFactory fabricinformer.SharedInformerFactory,
) (*Controller, error) {
	handoff, err := readProviderHandoff(config.NodeName)
	if err != nil {
		return nil, err
	}
	if err := fabricv1.AddToScheme(scheme.Scheme); err != nil {
		return nil, fmt.Errorf("failed to register fabric API types for event recording: %w", err)
	}
	eventBroadcaster := record.NewBroadcaster()
	eventBroadcaster.StartLogging(klog.Infof)
	eventBroadcaster.StartRecordingToSink(&typedcorev1.EventSinkImpl{Interface: config.KubeClient.CoreV1().Events(v1.NamespaceAll)})
	recorder := eventBroadcaster.NewRecorder(scheme.Scheme, v1.EventSource{Component: config.NodeName})
	providerNetworkInformer := fabricInformerFactory.Fabric().V1().ProviderNetworks()
	vlanInformer := fabricInformerFactory.Fabric().V1().Vlans()
	subnetInformer := fabricInformerFactory.Fabric().V1().Subnets()
	podInformer := podInformerFactory.Core().V1().Pods()
	nodeInformer := nodeInformerFactory.Core().V1().Nodes()
	servicesInformer := nodeInformerFactory.Core().V1().Services()
	caSecretInformer := caSecretInformerFactory.Core().V1().Secrets()

	controller := &Controller{
		config:  config,
		handoff: handoff,

		providerNetworksLister:          providerNetworkInformer.Lister(),
		providerNetworksSynced:          providerNetworkInformer.Informer().HasSynced,
		addOrUpdateProviderNetworkQueue: newTypedRateLimitingQueue[string]("AddOrUpdateProviderNetwork", nil),
		deleteProviderNetworkQueue:      newTypedRateLimitingQueue[*fabricv1.ProviderNetwork]("DeleteProviderNetwork", nil),

		vlansLister: vlanInformer.Lister(),
		vlansSynced: vlanInformer.Informer().HasSynced,

		subnetsLister: subnetInformer.Lister(),
		subnetsSynced: subnetInformer.Informer().HasSynced,
		subnetQueue:   newTypedRateLimitingQueue[*subnetEvent]("Subnet", nil),

		podsLister:     podInformer.Lister(),
		podsSynced:     podInformer.Informer().HasSynced,
		updatePodQueue: newTypedRateLimitingQueue[string]("UpdatePod", nil),

		nodesLister:     nodeInformer.Lister(),
		nodesSynced:     nodeInformer.Informer().HasSynced,
		updateNodeQueue: newTypedRateLimitingQueue[string]("UpdateNode", nil),

		servicesLister: servicesInformer.Lister(),
		servicesSynced: servicesInformer.Informer().HasSynced,
		serviceQueue:   newTypedRateLimitingQueue[*serviceEvent]("Service", nil),

		caSecretLister: caSecretInformer.Lister(),
		caSecretSynced: caSecretInformer.Informer().HasSynced,
		ipsecQueue:     newTypedRateLimitingQueue[string]("IPSecCA", nil),

		serviceCIDRStore: util.NewServiceCIDRStore(config.ServiceClusterIPRange),
		serviceCIDRInformerFactory: informers.NewSharedInformerFactoryWithOptions(config.KubeClient, 0,
			informers.WithTweakListOptions(func(listOption *metav1.ListOptions) {
				listOption.AllowWatchBookmarks = true
			}),
		),

		recorder: recorder,
		k8sExec:  k8sexec.New(),

		fdbSyncChan: make(chan struct{}, 1),
	}

	node, err := config.KubeClient.CoreV1().Nodes().Get(context.Background(), config.NodeName, metav1.GetOptions{})
	if err != nil {
		util.LogFatalAndExit(err, "failed to get node %s info", config.NodeName)
	}
	controller.protocol = util.CheckProtocol(node.Annotations[util.IPAddressAnnotation])

	if err = controller.initRuntime(); err != nil {
		return nil, err
	}

	podInformerFactory.Start(stopCh)
	nodeInformerFactory.Start(stopCh)
	fabricInformerFactory.Start(stopCh)
	caSecretInformerFactory.Start(stopCh)
	controller.StartServiceCIDRInformerFactory(stopCh)

	if !cache.WaitForCacheSync(stopCh,
		controller.providerNetworksSynced, controller.vlansSynced, controller.subnetsSynced,
		controller.podsSynced, controller.nodesSynced, controller.servicesSynced, controller.caSecretSynced) {
		util.LogFatalAndExit(nil, "failed to wait for caches to sync")
	}

	if _, err = providerNetworkInformer.Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    controller.enqueueAddProviderNetwork,
		UpdateFunc: controller.enqueueUpdateProviderNetwork,
		DeleteFunc: controller.enqueueDeleteProviderNetwork,
	}); err != nil {
		return nil, err
	}
	if _, err = vlanInformer.Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		UpdateFunc: controller.enqueueUpdateVlan,
	}); err != nil {
		return nil, err
	}
	if _, err = subnetInformer.Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    controller.enqueueAddSubnet,
		UpdateFunc: controller.enqueueUpdateSubnet,
		DeleteFunc: controller.enqueueDeleteSubnet,
	}); err != nil {
		return nil, err
	}
	if _, err = servicesInformer.Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    controller.enqueueAddService,
		DeleteFunc: controller.enqueueDeleteService,
		UpdateFunc: controller.enqueueUpdateService,
	}); err != nil {
		util.LogFatalAndExit(err, "failed to add service event handler")
	}

	if _, err = podInformer.Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		UpdateFunc: controller.enqueueUpdatePod,
	}); err != nil {
		return nil, err
	}
	if _, err = caSecretInformer.Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    controller.enqueueAddIPSecCA,
		UpdateFunc: controller.enqueueUpdateIPSecCA,
	}); err != nil {
		return nil, err
	}
	if _, err = nodeInformer.Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		UpdateFunc: controller.enqueueUpdateNode,
	}); err != nil {
		return nil, err
	}

	if controller.vswitchClient, err = ovs.NewVswitchClient("unix:/var/run/openvswitch/db.sock", 1, 3); err != nil {
		return nil, fmt.Errorf("failed to create vswitch client: %w", err)
	}

	return controller, nil
}

func (c *Controller) enqueueAddIPSecCA(obj any) {
	key := cache.MetaObjectToName(obj.(*v1.Secret)).String()
	klog.V(3).Infof("enqueue add CA %s", key)
	c.ipsecQueue.Add(key)
}

func (c *Controller) enqueueUpdateIPSecCA(oldObj, newObj any) {
	oldSecret := oldObj.(*v1.Secret)
	newSecret := newObj.(*v1.Secret)
	if maps.EqualFunc(oldSecret.Data, newSecret.Data, bytes.Equal) {
		return
	}

	key := cache.MetaObjectToName(newSecret).String()
	klog.V(3).Infof("enqueue update CA %s", key)
	c.ipsecQueue.Add(key)
}

func (c *Controller) enqueueUpdateNode(oldObj, newObj any) {
	oldNode := oldObj.(*v1.Node)
	newNode := newObj.(*v1.Node)
	if newNode.Name != c.config.NodeName {
		return
	}
	c.recordProviderNetworkInitSuccessEvents(oldNode, newNode)
	if oldNode.Annotations[util.NodeNetworksAnnotation] != newNode.Annotations[util.NodeNetworksAnnotation] {
		klog.V(3).Infof("enqueue update node %s for node networks change", newNode.Name)
		c.updateNodeQueue.Add(newNode.Name)
	}
}

func (c *Controller) recordProviderNetworkInitSuccessEvents(oldNode, newNode *v1.Node) {
	providerNetworks, err := c.providerNetworksLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("failed to list provider networks while recording node %s initialization events: %v", newNode.Name, err)
		return
	}

	for _, pn := range providerNetworks {
		if !pn.DeletionTimestamp.IsZero() {
			continue
		}

		readyLabel := fmt.Sprintf(util.ProviderNetworkReadyTemplate, pn.Name)
		interfaceLabel := fmt.Sprintf(util.ProviderNetworkInterfaceTemplate, pn.Name)
		mtuLabel := fmt.Sprintf(util.ProviderNetworkMtuTemplate, pn.Name)
		if newNode.Labels[readyLabel] != "true" {
			continue
		}
		nic, mtu := newNode.Labels[interfaceLabel], newNode.Labels[mtuLabel]
		if oldNode.Labels[readyLabel] == "true" && oldNode.Labels[interfaceLabel] == nic && oldNode.Labels[mtuLabel] == mtu {
			continue
		}

		c.recorder.Eventf(pn, v1.EventTypeNormal, "InitOVSBridgeSucceeded",
			"Initialized provider network: node=%s interface=%s mtu=%s", newNode.Name, nic, mtu)
	}
}

func (c *Controller) enqueueAddProviderNetwork(obj any) {
	key := cache.MetaObjectToName(obj.(*fabricv1.ProviderNetwork)).String()
	klog.V(3).Infof("enqueue add provider network %s", key)
	c.addOrUpdateProviderNetworkQueue.Add(key)
}

func (c *Controller) enqueueUpdateProviderNetwork(_, newObj any) {
	key := cache.MetaObjectToName(newObj.(*fabricv1.ProviderNetwork)).String()
	klog.V(3).Infof("enqueue update provider network %s", key)
	c.addOrUpdateProviderNetworkQueue.Add(key)
}

func (c *Controller) enqueueDeleteProviderNetwork(obj any) {
	var pn *fabricv1.ProviderNetwork
	switch t := obj.(type) {
	case *fabricv1.ProviderNetwork:
		pn = t
	case cache.DeletedFinalStateUnknown:
		p, ok := t.Obj.(*fabricv1.ProviderNetwork)
		if !ok {
			klog.Warningf("unexpected object type: %T", t.Obj)
			return
		}
		pn = p
	default:
		klog.Warningf("unexpected type: %T", obj)
		return
	}

	key := cache.MetaObjectToName(pn).String()
	klog.V(3).Infof("enqueue delete provider network %s", key)
	c.deleteProviderNetworkQueue.Add(pn)
}

func (c *Controller) runAddOrUpdateProviderNetworkWorker() {
	for c.processNextAddOrUpdateProviderNetworkWorkItem() {
	}
}

func (c *Controller) runDeleteProviderNetworkWorker() {
	for c.processNextDeleteProviderNetworkWorkItem() {
	}
}

func (c *Controller) processNextAddOrUpdateProviderNetworkWorkItem() bool {
	key, shutdown := c.addOrUpdateProviderNetworkQueue.Get()
	if shutdown {
		return false
	}

	err := func(key string) error {
		defer c.addOrUpdateProviderNetworkQueue.Done(key)
		if err := c.handleAddOrUpdateProviderNetwork(key); err != nil {
			return fmt.Errorf("error syncing %q: %w, requeuing", key, err)
		}
		c.addOrUpdateProviderNetworkQueue.Forget(key)
		return nil
	}(key)
	if err != nil {
		utilruntime.HandleError(err)
		c.addOrUpdateProviderNetworkQueue.AddRateLimited(key)
		return true
	}
	return true
}

func (c *Controller) processNextDeleteProviderNetworkWorkItem() bool {
	obj, shutdown := c.deleteProviderNetworkQueue.Get()
	if shutdown {
		return false
	}

	err := func(obj *fabricv1.ProviderNetwork) error {
		defer c.deleteProviderNetworkQueue.Done(obj)
		if err := c.handleDeleteProviderNetwork(obj); err != nil {
			return fmt.Errorf("error syncing %q: %w, requeuing", obj.Name, err)
		}
		c.deleteProviderNetworkQueue.Forget(obj)
		return nil
	}(obj)
	if err != nil {
		utilruntime.HandleError(err)
		c.deleteProviderNetworkQueue.AddRateLimited(obj)
		return true
	}
	return true
}

func (c *Controller) handleAddOrUpdateProviderNetwork(key string) error {
	c.providerNetworkMutex.Lock()
	defer c.providerNetworkMutex.Unlock()

	if c.handoff.matches(key) {
		if err := closeHandoffUplinks(); err != nil {
			return err
		}
	}

	klog.V(3).Infof("handle update provider network %s", key)
	node, err := c.nodesLister.Get(c.config.NodeName)
	if err != nil {
		klog.Error(err)
		return err
	}
	pn, err := c.providerNetworksLister.Get(key)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		klog.Error(err)
		return err
	}

	if !pn.DeletionTimestamp.IsZero() {
		klog.V(3).Infof("provider network %s is being deleted, skip init", key)
		return nil
	}

	nic := providerNetworkNic(pn, node.Name)
	excluded, err := util.IsNodeExcludedFromProviderNetwork(node, pn)
	if err != nil {
		klog.Error(err)
		return c.recordProviderNetworkInitError(pn, nic, err)
	}

	if excluded {
		c.recordProviderNetworkErr(pn.Name, "")
		return c.cleanProviderNetwork(pn.DeepCopy(), node)
	}
	if err = c.initProviderNetwork(pn.DeepCopy(), node); err != nil {
		return c.recordProviderNetworkInitError(pn, nic, err)
	}
	return nil
}

func (c *Controller) recordProviderNetworkInitError(pn *fabricv1.ProviderNetwork, nic string, err error) error {
	c.recorder.Eventf(pn, v1.EventTypeWarning, "InitOVSBridgeFailed",
		"Failed to initialize provider network: node=%s interface=%s error=%v", c.config.NodeName, nic, err)
	return err
}

func providerNetworkNic(pn *fabricv1.ProviderNetwork, nodeName string) string {
	for _, item := range pn.Spec.CustomInterfaces {
		if slices.Contains(item.Nodes, nodeName) {
			return item.Interface
		}
	}
	return pn.Spec.DefaultInterface
}

// providerNetworkHostVlanInterfaces returns the host VLAN interfaces on nic
// (spec.vlanInterfaces that exist, and with preserveVlanInterfaces the VLAN
// devices <nic>.<id>) with their VLAN ids. They stay kernel devices with
// their addresses (see ovsInitProviderNetwork), and their VLAN ids stay off
// the trunk of nic.
func providerNetworkHostVlanInterfaces(pn *fabricv1.ProviderNetwork, nic string, interfaceExists func(string) bool, detect func(string) []int) map[string]int {
	vlanInterfaceMap := make(map[string]int)
	for _, vlanIfName := range pn.Spec.VlanInterfaces {
		if !interfaceExists(vlanIfName) {
			klog.Warningf("Explicitly specified VLAN interface %s does not exist, skipping", vlanIfName)
			continue
		}
		vlanID, err := util.ExtractVlanIDFromInterface(vlanIfName)
		if err != nil {
			klog.Warningf("Failed to extract VLAN ID from interface %s: %v", vlanIfName, err)
			continue
		}
		vlanInterfaceMap[vlanIfName] = vlanID
		klog.V(3).Infof("Keeping host VLAN interface %s (VLAN ID %d)", vlanIfName, vlanID)
	}

	if pn.Spec.PreserveVlanInterfaces {
		vlanIDs := detect(nic)
		for _, vlanID := range vlanIDs {
			vlanIfName := fmt.Sprintf("%s.%d", nic, vlanID)
			if _, exists := vlanInterfaceMap[vlanIfName]; !exists {
				vlanInterfaceMap[vlanIfName] = vlanID
				klog.V(3).Infof("Keeping auto-detected host VLAN interface %s (VLAN ID %d)", vlanIfName, vlanID)
			}
		}
		klog.Infof("Auto-detected %d VLAN interfaces on %s", len(vlanIDs), nic)
	}
	return vlanInterfaceMap
}

func (c *Controller) initProviderNetwork(pn *fabricv1.ProviderNetwork, node *v1.Node) error {
	nic := providerNetworkNic(pn, node.Name)

	patch := util.KVPatch{
		fmt.Sprintf(util.ProviderNetworkReadyTemplate, pn.Name):     nil,
		fmt.Sprintf(util.ProviderNetworkInterfaceTemplate, pn.Name): nil,
		fmt.Sprintf(util.ProviderNetworkMtuTemplate, pn.Name):       nil,
		fmt.Sprintf(util.ProviderNetworkExcludeTemplate, pn.Name):   nil,
		fmt.Sprintf(util.ProviderNetworkVlanIntTemplate, pn.Name):   nil,
	}

	vlans := strset.NewWithSize(len(pn.Status.Vlans) + 1)
	for _, vlanName := range pn.Status.Vlans {
		vlan, err := c.vlansLister.Get(vlanName)
		if err != nil {
			if k8serrors.IsNotFound(err) {
				klog.Infof("vlan %s not found", vlanName)
				continue
			}
			klog.Errorf("failed to get vlan %q: %v", vlanName, err)
			return err
		}
		vlans.Add(strconv.Itoa(vlan.Spec.ID))
	}

	vlans.Add("0")

	if c.handoff.matches(pn.Name) {
		if err := c.handoff.checkProvider(pn, nic, vlans.Has(c.handoff.dc)); err != nil {
			return err
		}
	}

	if pn.Spec.AutoCreateVlanSubinterfaces && strings.Contains(nic, ".") {
		parts := strings.SplitN(nic, ".", 2)
		parentIf := parts[0]
		if c.handoff != nil {
			if id, err := strconv.Atoi(parts[1]); err == nil && c.handoff.reserved(id) {
				parent, err := c.providerNetworksLister.Get(c.handoff.provider)
				if err != nil {
					return fmt.Errorf("checking handoff parent interface: %w", err)
				}
				if parentIf == providerNetworkNic(parent, node.Name) || parentIf == util.ExternalBridgeName(parent.Name) {
					return fmt.Errorf("cannot create host interface %s on a reserved handoff VLAN", nic)
				}
			}
		}
		if !util.CheckInterfaceExists(nic) {
			klog.Infof("Auto-create enabled: creating default VLAN subinterface %s on %s", nic, parentIf)
			if err := c.createVlanSubinterfaces([]string{nic}, parentIf, pn.Name); err != nil {
				klog.Errorf("Failed to create default VLAN subinterface %s: %v", nic, err)
				return err
			}
		} else {
			klog.V(3).Infof("Default VLAN subinterface %s already exists, skipping creation", nic)
		}
	}

	vlanInterfaceMap := providerNetworkHostVlanInterfaces(pn, nic, util.CheckInterfaceExists, util.DetectVlanInterfaces)

	if err := c.cleanupAutoCreatedVlanInterfaces(pn.Name, nic, vlanInterfaceMap); err != nil {
		klog.Errorf("Failed to cleanup auto-created VLAN interfaces for provider %s: %v", pn.Name, err)
		return err
	}

	var mtu int
	var err error
	klog.V(3).Infof("ovs init provider network %s", pn.Name)

	if mtu, err = c.ovsInitProviderNetwork(pn.Name, nic, vlans.List(), pn.Spec.ExchangeLinkName, vlanInterfaceMap); err != nil {
		delete(patch, fmt.Sprintf(util.ProviderNetworkExcludeTemplate, pn.Name))
		if err1 := util.PatchLabels(c.config.KubeClient.CoreV1().Nodes(), node.Name, patch); err1 != nil {
			klog.Errorf("failed to patch annotations of node %s: %v", node.Name, err1)
		}
		c.recordProviderNetworkErr(pn.Name, err.Error())
		return err
	}

	patch[fmt.Sprintf(util.ProviderNetworkReadyTemplate, pn.Name)] = "true"
	patch[fmt.Sprintf(util.ProviderNetworkInterfaceTemplate, pn.Name)] = nic
	patch[fmt.Sprintf(util.ProviderNetworkMtuTemplate, pn.Name)] = strconv.Itoa(mtu)
	if len(vlanInterfaceMap) > 0 {
		patch[fmt.Sprintf(util.ProviderNetworkVlanIntTemplate, pn.Name)] = "true"
	}
	if err = util.PatchLabels(c.config.KubeClient.CoreV1().Nodes(), node.Name, patch); err != nil {
		klog.Errorf("failed to patch labels of node %s: %v", node.Name, err)
		return err
	}
	c.recordProviderNetworkErr(pn.Name, "")
	return nil
}

func (c *Controller) recordProviderNetworkErr(providerNetwork, errMsg string) {
	// The lister has no host network Pods, and this Pod is one.
	pod, err := c.config.KubeClient.CoreV1().Pods(c.config.PodNamespace).Get(context.Background(), c.config.PodName, metav1.GetOptions{})
	if err != nil {
		klog.Errorf("failed to get pod %s/%s, %v", c.config.PodNamespace, c.config.PodName, err)
		return
	}

	patch := util.KVPatch{}
	if pod.Annotations[fmt.Sprintf(util.ProviderNetworkErrMessageTemplate, providerNetwork)] != errMsg {
		if errMsg == "" {
			patch[fmt.Sprintf(util.ProviderNetworkErrMessageTemplate, providerNetwork)] = nil
		} else {
			patch[fmt.Sprintf(util.ProviderNetworkErrMessageTemplate, providerNetwork)] = errMsg
		}
		if err = util.PatchAnnotations(c.config.KubeClient.CoreV1().Pods(pod.Namespace), pod.Name, patch); err != nil {
			klog.Errorf("failed to patch pod %s/%s: %v", pod.Namespace, pod.Name, err)
			return
		}
	}
}

func (c *Controller) cleanProviderNetwork(pn *fabricv1.ProviderNetwork, node *v1.Node) error {
	patch := util.KVPatch{
		fmt.Sprintf(util.ProviderNetworkReadyTemplate, pn.Name):     nil,
		fmt.Sprintf(util.ProviderNetworkInterfaceTemplate, pn.Name): nil,
		fmt.Sprintf(util.ProviderNetworkMtuTemplate, pn.Name):       nil,
		fmt.Sprintf(util.ProviderNetworkExcludeTemplate, pn.Name):   "true",
		fmt.Sprintf(util.ProviderNetworkVlanIntTemplate, pn.Name):   nil,
	}
	if err := util.PatchLabels(c.config.KubeClient.CoreV1().Nodes(), node.Name, patch); err != nil {
		klog.Errorf("failed to patch labels of node %s: %v", node.Name, err)
		return err
	}

	if err := c.ovsCleanProviderNetwork(pn.Name, providerNetworkNic(pn, node.Name), pn.Spec.VlanInterfaces); err != nil {
		return err
	}

	return c.cleanupAutoCreatedVlanInterfaces(pn.Name, "", nil)
}

func (c *Controller) handleDeleteProviderNetwork(pn *fabricv1.ProviderNetwork) error {
	c.providerNetworkMutex.Lock()
	defer c.providerNetworkMutex.Unlock()

	current, err := c.providerNetworksLister.Get(pn.Name)
	if err != nil && !k8serrors.IsNotFound(err) {
		klog.Error(err)
		return err
	}
	if err == nil && current.UID != pn.UID {
		klog.Infof("provider network %s has been created again, skip the delete of the old one", pn.Name)
		return nil
	}

	if c.handoff.matches(pn.Name) {
		if err := closeHandoffUplinks(); err != nil {
			return err
		}
	}

	if err := c.ovsCleanProviderNetwork(pn.Name, providerNetworkNic(pn, c.config.NodeName), pn.Spec.VlanInterfaces); err != nil {
		klog.Error(err)
		return err
	}

	if err := c.cleanupAutoCreatedVlanInterfaces(pn.Name, "", nil); err != nil {
		klog.Errorf("Failed to cleanup auto-created VLAN interfaces for provider %s: %v", pn.Name, err)
		return err
	}

	node, err := c.nodesLister.Get(c.config.NodeName)
	if err != nil {
		klog.Error(err)
		return err
	}
	if len(node.Labels) == 0 {
		return nil
	}

	patch := util.KVPatch{
		fmt.Sprintf(util.ProviderNetworkReadyTemplate, pn.Name):     nil,
		fmt.Sprintf(util.ProviderNetworkInterfaceTemplate, pn.Name): nil,
		fmt.Sprintf(util.ProviderNetworkMtuTemplate, pn.Name):       nil,
		fmt.Sprintf(util.ProviderNetworkExcludeTemplate, pn.Name):   nil,
		fmt.Sprintf(util.ProviderNetworkVlanIntTemplate, pn.Name):   nil,
	}
	if err = util.PatchLabels(c.config.KubeClient.CoreV1().Nodes(), node.Name, patch); err != nil {
		klog.Errorf("failed to patch labels of node %s: %v", node.Name, err)
		return err
	}

	return nil
}

func (c *Controller) enqueueUpdateVlan(oldObj, newObj any) {
	oldVlan := oldObj.(*fabricv1.Vlan)
	newVlan := newObj.(*fabricv1.Vlan)
	if oldVlan.Spec.ID != newVlan.Spec.ID {
		klog.V(3).Infof("enqueue update provider network %q", newVlan.Spec.Provider)
		c.addOrUpdateProviderNetworkQueue.Add(newVlan.Spec.Provider)
	}
}

type subnetEvent struct {
	oldObj, newObj any
}

type serviceEvent struct {
	oldObj, newObj any
}

func (c *Controller) enqueueAddSubnet(obj any) {
	c.subnetQueue.Add(&subnetEvent{newObj: obj})
}

func (c *Controller) enqueueUpdateSubnet(oldObj, newObj any) {
	c.subnetQueue.Add(&subnetEvent{oldObj: oldObj, newObj: newObj})
}

func (c *Controller) enqueueDeleteSubnet(obj any) {
	switch t := obj.(type) {
	case *fabricv1.Subnet:
		c.subnetQueue.Add(&subnetEvent{oldObj: t})
	case cache.DeletedFinalStateUnknown:
		subnet, ok := t.Obj.(*fabricv1.Subnet)
		if !ok {
			klog.Warningf("unexpected object type in tombstone: %T", t.Obj)
			return
		}
		c.subnetQueue.Add(&subnetEvent{oldObj: subnet})
	default:
		klog.Warningf("unexpected type: %T", obj)
	}
}

func (c *Controller) runSubnetWorker() {
	for c.processNextSubnetWorkItem() {
	}
}

func (c *Controller) enqueueAddService(obj any) {
	c.serviceQueue.Add(&serviceEvent{newObj: obj})
}

func (c *Controller) enqueueUpdateService(oldObj, newObj any) {
	c.serviceQueue.Add(&serviceEvent{oldObj: oldObj, newObj: newObj})
}

func (c *Controller) enqueueDeleteService(obj any) {
	switch t := obj.(type) {
	case *v1.Service:
		c.serviceQueue.Add(&serviceEvent{oldObj: t})
	case cache.DeletedFinalStateUnknown:
		svc, ok := t.Obj.(*v1.Service)
		if !ok {
			klog.Warningf("unexpected object type in tombstone: %T", t.Obj)
			return
		}
		c.serviceQueue.Add(&serviceEvent{oldObj: svc})
	default:
		klog.Warningf("unexpected type: %T", obj)
	}
}

func (c *Controller) runAddOrUpdateServiceWorker() {
	for c.processNextServiceWorkItem() {
	}
}

func (c *Controller) processNextSubnetWorkItem() bool {
	obj, shutdown := c.subnetQueue.Get()
	if shutdown {
		return false
	}

	err := func(obj *subnetEvent) error {
		defer c.subnetQueue.Done(obj)
		c.requestFdbSync()
		if err := c.reconcileRouters(obj); err != nil {
			c.subnetQueue.AddRateLimited(obj)
			return fmt.Errorf("error syncing %v: %w, requeuing", obj, err)
		}
		c.subnetQueue.Forget(obj)
		return nil
	}(obj)
	if err != nil {
		utilruntime.HandleError(err)
		return true
	}
	return true
}

func (c *Controller) processNextServiceWorkItem() bool {
	obj, shutdown := c.serviceQueue.Get()
	if shutdown {
		return false
	}

	err := func(obj *serviceEvent) error {
		defer c.serviceQueue.Done(obj)
		if err := c.reconcileServices(obj); err != nil {
			c.serviceQueue.AddRateLimited(obj)
			return fmt.Errorf("error syncing %v: %w, requeuing", obj, err)
		}
		c.serviceQueue.Forget(obj)
		return nil
	}(obj)
	if err != nil {
		utilruntime.HandleError(err)
		return true
	}
	return true
}

func (c *Controller) enqueueUpdatePod(oldObj, newObj any) {
	oldPod := oldObj.(*v1.Pod)
	newPod := newObj.(*v1.Pod)
	key := cache.MetaObjectToName(newPod).String()

	if oldPod.Annotations[util.IngressRateAnnotation] != newPod.Annotations[util.IngressRateAnnotation] ||
		oldPod.Annotations[util.EgressRateAnnotation] != newPod.Annotations[util.EgressRateAnnotation] ||
		effectiveRatesChanged(oldPod, newPod, util.OvnProvider) ||
		oldPod.Annotations[util.IngressBurstAnnotation] != newPod.Annotations[util.IngressBurstAnnotation] ||
		oldPod.Annotations[util.EgressBurstAnnotation] != newPod.Annotations[util.EgressBurstAnnotation] ||
		oldPod.Annotations[util.NetemQosLatencyAnnotation] != newPod.Annotations[util.NetemQosLatencyAnnotation] ||
		oldPod.Annotations[util.NetemQosJitterAnnotation] != newPod.Annotations[util.NetemQosJitterAnnotation] ||
		oldPod.Annotations[util.NetemQosLimitAnnotation] != newPod.Annotations[util.NetemQosLimitAnnotation] ||
		oldPod.Annotations[util.NetemQosLossAnnotation] != newPod.Annotations[util.NetemQosLossAnnotation] ||
		oldPod.Annotations[util.MirrorControlAnnotation] != newPod.Annotations[util.MirrorControlAnnotation] ||
		oldPod.Annotations[util.IPAddressAnnotation] != newPod.Annotations[util.IPAddressAnnotation] {
		c.updatePodQueue.Add(key)
		return
	}

	attachNets, err := nadutils.ParsePodNetworkAnnotation(newPod)
	if err != nil {
		return
	}
	for _, multiNet := range attachNets {
		provider := fmt.Sprintf("%s.%s.%s", multiNet.Name, multiNet.Namespace, util.OvnProvider)
		if newPod.Annotations[fmt.Sprintf(util.AllocatedAnnotationTemplate, provider)] == "true" {
			if oldPod.Annotations[fmt.Sprintf(util.IngressRateAnnotationTemplate, provider)] != newPod.Annotations[fmt.Sprintf(util.IngressRateAnnotationTemplate, provider)] ||
				oldPod.Annotations[fmt.Sprintf(util.EgressRateAnnotationTemplate, provider)] != newPod.Annotations[fmt.Sprintf(util.EgressRateAnnotationTemplate, provider)] ||
				effectiveRatesChanged(oldPod, newPod, provider) ||
				oldPod.Annotations[fmt.Sprintf(util.IngressBurstAnnotationTemplate, provider)] != newPod.Annotations[fmt.Sprintf(util.IngressBurstAnnotationTemplate, provider)] ||
				oldPod.Annotations[fmt.Sprintf(util.EgressBurstAnnotationTemplate, provider)] != newPod.Annotations[fmt.Sprintf(util.EgressBurstAnnotationTemplate, provider)] ||
				oldPod.Annotations[fmt.Sprintf(util.NetemQosLatencyAnnotationTemplate, provider)] != newPod.Annotations[fmt.Sprintf(util.NetemQosLatencyAnnotationTemplate, provider)] ||
				oldPod.Annotations[fmt.Sprintf(util.NetemQosJitterAnnotationTemplate, provider)] != newPod.Annotations[fmt.Sprintf(util.NetemQosJitterAnnotationTemplate, provider)] ||
				oldPod.Annotations[fmt.Sprintf(util.NetemQosLimitAnnotationTemplate, provider)] != newPod.Annotations[fmt.Sprintf(util.NetemQosLimitAnnotationTemplate, provider)] ||
				oldPod.Annotations[fmt.Sprintf(util.NetemQosLossAnnotationTemplate, provider)] != newPod.Annotations[fmt.Sprintf(util.NetemQosLossAnnotationTemplate, provider)] ||
				oldPod.Annotations[fmt.Sprintf(util.MirrorControlAnnotationTemplate, provider)] != newPod.Annotations[fmt.Sprintf(util.MirrorControlAnnotationTemplate, provider)] {
				c.updatePodQueue.Add(key)
			}
		}
	}
}

// effectiveRatesChanged says whether the controller wrote other limits for an interface.
func effectiveRatesChanged(oldPod, newPod *v1.Pod, provider string) bool {
	return slices.ContainsFunc([]string{util.EffectiveIngressRateAnnotationTemplate, util.EffectiveEgressRateAnnotationTemplate}, func(template string) bool {
		key := fmt.Sprintf(template, provider)
		return oldPod.Annotations[key] != newPod.Annotations[key]
	})
}

func (c *Controller) runUpdatePodWorker() {
	for c.processNextUpdatePodWorkItem() {
	}
}

func (c *Controller) processNextUpdatePodWorkItem() bool {
	key, shutdown := c.updatePodQueue.Get()
	if shutdown {
		return false
	}

	err := func(key string) error {
		defer c.updatePodQueue.Done(key)
		if err := c.handleUpdatePod(key); err != nil {
			c.updatePodQueue.AddRateLimited(key)
			return fmt.Errorf("error syncing %q: %w, requeuing", key, err)
		}
		c.updatePodQueue.Forget(key)
		return nil
	}(key)
	if err != nil {
		utilruntime.HandleError(err)
		return true
	}
	return true
}

func (c *Controller) isVMLauncherPodAlive(namespace, vmiName, iface string) bool {
	selector := labels.SelectorFromSet(map[string]string{kubevirtv1.VirtualMachineInstanceIDLabel: vmiName})
	launcherPods, err := c.podsLister.Pods(namespace).List(selector)
	if err != nil {
		klog.Errorf("failed to list launcher pods by %s for vmi %s/%s: %v",
			kubevirtv1.VirtualMachineInstanceIDLabel, namespace, vmiName, err)
		return false
	}
	if len(launcherPods) > 0 {
		klog.V(5).Infof("found %d launcher pod(s) by %s for vmi %s/%s, keeping ovs interface %s",
			len(launcherPods), kubevirtv1.VirtualMachineInstanceIDLabel, namespace, vmiName, iface)
		return true
	}

	selector = labels.SelectorFromSet(map[string]string{kubevirtv1.DeprecatedVirtualMachineNameLabel: vmiName})
	launcherPods, err = c.podsLister.Pods(namespace).List(selector)
	if err != nil {
		klog.Errorf("failed to list launcher pods by %s for vmi %s/%s: %v",
			kubevirtv1.DeprecatedVirtualMachineNameLabel, namespace, vmiName, err)
		return false
	}
	if len(launcherPods) > 0 {
		klog.V(5).Infof("found %d launcher pod(s) by %s for vmi %s/%s, keeping ovs interface %s",
			len(launcherPods), kubevirtv1.DeprecatedVirtualMachineNameLabel, namespace, vmiName, iface)
		return true
	}

	selector = labels.Everything()
	if req, err := labels.NewRequirement(kubevirtv1.DeprecatedVirtualMachineNameLabel, selection.Exists, nil); err == nil {
		selector = selector.Add(*req)
	}
	candidates, err := c.podsLister.Pods(namespace).List(selector)
	if err != nil {
		klog.Errorf("failed to list virt-launcher pods in namespace %s for vmi annotation lookup: %v", namespace, err)
		return false
	}
	for _, p := range candidates {
		if p.Annotations[kubevirtv1.DomainAnnotation] == vmiName {
			klog.V(5).Infof("found launcher pod %s by %s annotation for vmi %s/%s, keeping ovs interface %s",
				p.Name, kubevirtv1.DomainAnnotation, namespace, vmiName, iface)
			return true
		}
	}

	return false
}

func (c *Controller) gcInterfaces() {
	interfacePodMap, err := ovs.ListInterfacePodMap()
	if err != nil {
		klog.Errorf("failed to list interface pod map: %v", err)
		return
	}
	for iface, pod := range interfacePodMap {
		parts := strings.Split(pod, "/")
		if len(parts) < 3 {
			klog.Errorf("malformed pod string %q for interface %s, expected format 'namespace/name/errText'", pod, iface)
			continue
		}

		podNamespace, podName, errText := parts[0], parts[1], parts[2]
		if strings.Contains(errText, "No such device") {
			klog.Infof("pod %s/%s not found, delete ovs interface %s", podNamespace, podName, iface)
			if err := ovs.CleanInterface(iface); err != nil {
				klog.Errorf("failed to clean ovs interface %s: %v", iface, err)
			}
			continue
		}

		if _, err = c.podsLister.Pods(podNamespace).Get(podName); err != nil {
			if !k8serrors.IsNotFound(err) {
				klog.Errorf("failed to get pod %s/%s: %v", podNamespace, podName, err)
				continue
			}

			if c.isVMLauncherPodAlive(podNamespace, podName, iface) {
				continue
			}

			klog.Infof("pod %s/%s not found on this node, delete ovs interface %s", podNamespace, podName, iface)
			if err = ovs.CleanInterface(iface); err != nil {
				klog.Errorf("failed to clean ovs interface %s: %v", iface, err)
			}
		}
	}
}

func (c *Controller) runIPSecWorker() {
	for c.processNextIPSecWorkItem() {
	}
}

func (c *Controller) processNextIPSecWorkItem() bool {
	key, shutdown := c.ipsecQueue.Get()
	if shutdown {
		return false
	}
	defer c.ipsecQueue.Done(key)

	err := func(key string) error {
		if err := c.SyncIPSecKeys(key); err != nil {
			c.ipsecQueue.AddRateLimited(key)
			return fmt.Errorf("error syncing %q: %w, requeuing", key, err)
		}
		c.ipsecQueue.Forget(key)
		return nil
	}(key)
	if err != nil {
		utilruntime.HandleError(err)
		return true
	}
	return true
}

func (c *Controller) runUpdateNodeWorker() {
	for c.processNextUpdateNodeWorkItem() {
	}
}

func (c *Controller) processNextUpdateNodeWorkItem() bool {
	key, shutdown := c.updateNodeQueue.Get()
	if shutdown {
		return false
	}

	err := func(key string) error {
		defer c.updateNodeQueue.Done(key)
		if err := c.handleUpdateNode(key); err != nil {
			c.updateNodeQueue.AddRateLimited(key)
			return fmt.Errorf("error syncing node %q: %w, requeuing", key, err)
		}
		c.updateNodeQueue.Forget(key)
		return nil
	}(key)
	if err != nil {
		utilruntime.HandleError(err)
		return true
	}
	return true
}

func (c *Controller) handleUpdateNode(key string) error {
	node, err := c.nodesLister.Get(key)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		klog.Error(err)
		return err
	}

	klog.Infof("updating node networks for node %s", key)
	return c.config.UpdateNodeNetworks(node)
}

func (c *Controller) Run(stopCh <-chan struct{}) {
	defer utilruntime.HandleCrash()
	defer c.addOrUpdateProviderNetworkQueue.ShutDown()
	defer c.deleteProviderNetworkQueue.ShutDown()
	defer c.subnetQueue.ShutDown()
	defer c.serviceQueue.ShutDown()
	defer c.updatePodQueue.ShutDown()
	defer c.ipsecQueue.ShutDown()
	defer c.updateNodeQueue.ShutDown()
	defer c.vswitchClient.Close()

	go wait.Until(c.gcInterfaces, time.Minute, stopCh)
	go wait.Until(recompute, 10*time.Minute, stopCh)
	go wait.Until(rotateLog, 1*time.Hour, stopCh)

	if err := c.setIPSet(); err != nil {
		util.LogFatalAndExit(err, "failed to set ipsets")
	}

	klog.Info("Started workers")
	go wait.Until(c.loopOvn0Check, 5*time.Second, stopCh)
	go wait.Until(c.loopTunnelCheck, 5*time.Second, stopCh)
	go wait.Until(c.loopProviderUplinkCheck, providerUplinkCheckInterval, stopCh)
	go wait.Until(c.loopGatewayHoldCheck, gatewayHoldCheckInterval, stopCh)
	go wait.Until(c.runAddOrUpdateProviderNetworkWorker, time.Second, stopCh)
	go wait.Until(c.runAddOrUpdateServiceWorker, time.Second, stopCh)
	go wait.Until(c.runDeleteProviderNetworkWorker, time.Second, stopCh)
	go wait.Until(c.runSubnetWorker, time.Second, stopCh)
	go wait.Until(c.runUpdatePodWorker, time.Second, stopCh)
	go wait.Until(c.runUpdateNodeWorker, time.Second, stopCh)
	go wait.Until(c.runIPSecWorker, 3*time.Second, stopCh)
	if c.config.EnableNonPrimaryCNI {
		if err := c.cleanupIptablesInNonPrimaryCNIMode(); err != nil {
			klog.Errorf("failed to cleanup iptables in non-primary CNI mode: %v", err)
		}
	} else {
		go wait.Until(c.runGateway, 3*time.Second, stopCh)
	}
	go wait.Until(c.loopEncapIPCheck, 3*time.Second, stopCh)
	go wait.Until(c.ovnMetricsUpdate, 3*time.Second, stopCh)
	go wait.Until(func() {
		if err := c.reconcileRouters(nil); err != nil {
			klog.Errorf("failed to reconcile %s routes: %v", util.NodeNic, err)
		}
	}, 3*time.Second, stopCh)

	if c.config.EnableTProxy {
		go c.StartTProxyForwarding()
		go wait.Until(c.runTProxyConfigWorker, 3*time.Second, stopCh)

		go wait.Until(c.StartTProxyTCPPortProbe, 1*time.Second, stopCh)
	} else {
		c.cleanTProxyConfig()
	}

	if !c.config.EnableOVNIPSec {
		if err := c.StopAndClearIPSecResource(); err != nil {
			klog.Errorf("stop and clear ipsec resource error: %v", err)
		}
	}

	go c.runFlowSync(stopCh)

	go c.runFdbSync(stopCh)

	<-stopCh
	klog.Info("Shutting down workers")
}

func recompute() {
	output, err := ovs.Appctl(ovs.OvnController, "inc-engine/recompute")
	if err != nil {
		klog.Errorf("failed to trigger force recompute for %s: %q", ovs.OvnController, output)
	}
}
