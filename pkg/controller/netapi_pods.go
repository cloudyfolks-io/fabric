package controller

import (
	"context"
	"fmt"
	"maps"
	"net"
	"slices"
	"strings"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/labels"
	toolscache "k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/ovs"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

// recordedPod is the pod with the address, MAC, switch and router of the IP records of
// its restricted interfaces in place of its annotations, which whoever may patch the pod
// writes. It puts the subnets of the records on the podNets.
func (c *Controller) recordedPod(pod *v1.Pod, podNets []*fabricNet) (*v1.Pod, error) {
	out := pod
	for _, podNet := range podNets {
		portName := ovs.PodNameToPortName(c.getNameByPod(pod), pod.Namespace, podNet.ProviderName)
		record, err := c.ipsLister.Get(portName)
		if k8serrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("IP record %s: %w", portName, err)
		}
		// A port name can be read two ways, because pod names have dots.
		if record.Spec.Namespace != pod.Namespace || record.Spec.PodName != c.getNameByPod(pod) {
			continue
		}
		subnet, err := c.subnetsLister.Get(record.Spec.Subnet)
		if k8serrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("subnet %s: %w", record.Spec.Subnet, err)
		}
		if !isOvnSubnet(subnet) {
			continue
		}
		recorded := map[string]string{
			util.IPAddressAnnotationTemplate:     record.Spec.IPAddress,
			util.MacAddressAnnotationTemplate:    record.Spec.MacAddress,
			util.LogicalSwitchAnnotationTemplate: subnet.Name,
			util.LogicalRouterAnnotationTemplate: subnet.Spec.Vpc,
		}
		// Nothing to ask anybody while the annotations say what the record says.
		if podNet.Subnet.Name == subnet.Name && !slices.ContainsFunc(slices.Collect(maps.Keys(recorded)), func(template string) bool {
			value := pod.Annotations[fmt.Sprintf(template, podNet.ProviderName)]
			return value != recorded[template] && (value != "" || template != util.LogicalRouterAnnotationTemplate)
		}) {
			continue
		}
		// At start-up the network API cannot say who is restricted: every pod on a public
		// Subnet then takes its record, which is never older than its annotations.
		restricted := subnet.Labels[netv1.LabelOwnerUID] != ""
		if c.publicAPI.reader != nil {
			if restricted, err = c.isRestricted(pod.Namespace, subnet); err != nil {
				return nil, err
			}
		}
		if !restricted {
			continue
		}
		if out == pod {
			out = pod.DeepCopy()
		}
		for template, value := range recorded {
			out.Annotations[fmt.Sprintf(template, podNet.ProviderName)] = value
		}
		podNet.Subnet = subnet
	}
	return out, nil
}

// forwards says whether a static route of the Network of the Subnet sends to one of the
// addresses of the interface: its port then forwards what is not its own.
func (c *Controller) forwards(namespace string, record *fabricv1.Subnet, addresses string) (bool, error) {
	if c.publicAPI.reader == nil || record.Labels[netv1.LabelOwnerKind] != ownerKindSubnet || record.Labels[netv1.LabelOwnerNamespace] != namespace {
		return false, nil
	}
	subnet := &netv1.Subnet{}
	if err := c.publicObject(ownerKindSubnet, namespace, record.Labels[netv1.LabelOwnerName], subnet); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	ref := subnet.Spec.NetworkRef
	if !netapi.MayForward(namespace, subnet) || (ref.Namespace != "" && ref.Namespace != namespace) {
		return false, nil
	}
	network := &netv1.Network{}
	if err := c.publicObject(ownerKindNetwork, namespace, ref.Name, network); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	own := strings.Split(addresses, ",")
	return slices.ContainsFunc(network.Spec.StaticRoutes, func(route netv1.StaticRoute) bool {
		hop := net.ParseIP(route.NextHop)
		return slices.ContainsFunc(own, func(address string) bool { return hop.Equal(net.ParseIP(address)) })
	}), nil
}

// setPortSecurity holds a port to its MAC and addresses, a forwarding one to its MAC.
func (c *Controller) setPortSecurity(namespace string, record *fabricv1.Subnet, enabled bool, portName, mac, addresses, vips string) error {
	if enabled {
		forwarding, err := c.forwards(namespace, record, addresses)
		if err != nil {
			return err
		}
		if forwarding {
			addresses = ""
		}
	}
	return c.OVNNbClient.SetLogicalSwitchPortSecurity(enabled, portName, mac, addresses, vips)
}

// watchPodPolicies writes the pods again when a public object changes what their
// ports take: the bandwidth or the sharing of a Subnet, or the static routes of a Network.
func (c *Controller) watchPodPolicies(ctx context.Context, informers cache.Informers) error {
	watch := func(obj client.Object, changed func(before, after any)) error {
		informer, err := informers.GetInformer(ctx, obj)
		if err != nil {
			return fmt.Errorf("watch %T: %w", obj, err)
		}
		_, err = informer.AddEventHandler(toolscache.ResourceEventHandlerFuncs{
			AddFunc:    func(after any) { changed(nil, after) },
			UpdateFunc: changed,
			DeleteFunc: func(before any) {
				if tombstone, ok := before.(toolscache.DeletedFinalStateUnknown); ok {
					before = tombstone.Obj
				}
				changed(before, nil)
			},
		})
		return err
	}
	if err := watch(&netv1.Subnet{}, c.publicSubnetChanged); err != nil {
		return err
	}
	return watch(&netv1.Network{}, c.publicNetworkChanged)
}

func (c *Controller) publicSubnetChanged(before, after any) {
	old, _ := before.(*netv1.Subnet)
	subnet, _ := after.(*netv1.Subnet)
	var from, to netv1.SubnetSpec
	if old != nil {
		from = old.Spec
	}
	if subnet != nil {
		to = subnet.Spec
	} else {
		subnet = old
	}
	if subnet == nil || (equality.Semantic.DeepEqual(from.Bandwidth, to.Bandwidth) &&
		equality.Semantic.DeepEqual(from.AllowedNamespaces, to.AllowedNamespaces)) {
		return
	}
	record := netapi.OVNName(subnet, subnet.Status.OVNName, netv1.RecordName)
	c.enqueuePodsForPolicy("", func(annotations map[string]string) bool {
		return slices.ContainsFunc(switchesOf(annotations), func(name string) bool { return name == record })
	})
}

func (c *Controller) publicNetworkChanged(before, after any) {
	old, _ := before.(*netv1.Network)
	network, _ := after.(*netv1.Network)
	var from, to []netv1.StaticRoute
	if old != nil {
		from = old.Spec.StaticRoutes
	}
	if network != nil {
		to = network.Spec.StaticRoutes
	} else {
		network = old
	}
	if network == nil || slices.Equal(from, to) {
		return
	}
	c.enqueuePodsForPolicy(network.Namespace, func(map[string]string) bool { return true })
}

// switchesOf are the logical switches that the annotations of a pod name.
func switchesOf(annotations map[string]string) []string {
	var out []string
	for key, value := range annotations {
		if isAnnotation(key, util.LogicalSwitchAnnotationTemplate) {
			out = append(out, value)
		}
	}
	return out
}

// isAnnotation says whether key is the annotation of the template for some provider.
func isAnnotation(key, template string) bool {
	return strings.HasSuffix(key, strings.TrimPrefix(template, "%s"))
}

func (c *Controller) enqueuePodsForPolicy(namespace string, wanted func(map[string]string) bool) {
	pods, err := c.podsLister.Pods(namespace).List(labels.Everything())
	if err != nil {
		klog.Errorf("list the pods of namespace %q: %v", namespace, err)
		return
	}
	for _, pod := range pods {
		if !pod.Spec.HostNetwork && isPodAlive(pod) && wanted(pod.Annotations) {
			c.updatePodSecurityQueue.Add(toolscache.MetaObjectToName(pod).String())
		}
	}
}
