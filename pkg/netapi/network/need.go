package network

import (
	"context"
	"maps"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
)

const (
	vmNameLabel            = "vm.kubevirt.io/name"
	routerAnnotationSuffix = ".cloudyfolks.io/logical_router"
	ipAnnotationSuffix     = ".cloudyfolks.io/ip_address"
)

// needs is what the objects that use public addresses ask of one Network.
type needs struct {
	// externalNetworks are the names of the ExternalNetworks the router needs a port on.
	externalNetworks []string
	// dedicated are the ranges and addresses that leave with a public address of their own.
	dedicated []string
}

type needReader struct {
	client.Reader
	network  *netv1.Network
	record   string
	fallback string // the default ExternalNetwork
	platform []string
}

// admits says whether objects of the namespace may ask something of the router. Any
// namespace can name a Network, so what it says counts only when the Network allows it.
func (n needReader) admits(ctx context.Context, namespace string) (bool, error) {
	if slices.Contains(n.platform, namespace) {
		return true, nil
	}
	return netapi.Permitted(ctx, n.Reader, n.network.Namespace, n.network.Spec.AllowedNamespaces, namespace)
}

// needsOf reads the gateways, addresses and balancers that use the Network.
func (n needReader) needsOf(ctx context.Context) (needs, error) {
	external := map[string]bool{}
	var out needs
	use := func(eip *netv1.ElasticIP) {
		name := eip.Status.ExternalNetwork
		if name == "" && eip.Spec.ExternalNetworkRef != nil {
			name = eip.Spec.ExternalNetworkRef.Name
		}
		if name == "" {
			name = n.fallback
		}
		if name != "" {
			external[name] = true
		}
	}

	var gateways netv1.InternetGatewayList
	if err := n.List(ctx, &gateways, client.InNamespace(n.network.Namespace)); err != nil {
		return out, err
	}
	for _, gateway := range gateways.Items {
		if gateway.Spec.NetworkRef.Name != n.network.Name {
			continue
		}
		eip := &netv1.ElasticIP{}
		if err := n.Get(ctx, types.NamespacedName{Namespace: gateway.Namespace, Name: gateway.Spec.ElasticIPRef.Name}, eip); client.IgnoreNotFound(err) != nil {
			return out, err
		}
		use(eip)
		// A gateway with an address has its rows, also while it is not Ready.
		if gateway.Status.Address == "" {
			continue
		}
		if len(gateway.Spec.SubnetRefs) == 0 {
			out.dedicated = append(out.dedicated, n.network.Spec.CIDRs...)
			continue
		}
		for _, ref := range gateway.Spec.SubnetRefs {
			subnet, err := n.subnet(ctx, gateway.Namespace, ref.Name)
			if err != nil {
				return out, err
			}
			if subnet != nil {
				out.dedicated = append(out.dedicated, subnet.Spec.CIDRs...)
			}
		}
	}

	var eips netv1.ElasticIPList
	if err := n.List(ctx, &eips); err != nil {
		return out, err
	}
	for _, eip := range eips.Items {
		admitted, err := n.admits(ctx, eip.Namespace)
		if err != nil {
			return out, err
		}
		if !admitted {
			continue
		}
		var targets []netv1.WorkloadRef
		if eip.Spec.Target != nil {
			targets = append(targets, *eip.Spec.Target)
		}
		for _, forward := range eip.Spec.PortForwards {
			targets = append(targets, forward.Target)
		}
		for _, target := range targets {
			here, addresses, err := n.workload(ctx, eip.Namespace, target)
			if err != nil {
				return out, err
			}
			if !here {
				continue
			}
			use(&eip)
			if eip.Spec.Target != nil && meta.IsStatusConditionTrue(eip.Status.Conditions, netv1.ConditionReady) {
				out.dedicated = append(out.dedicated, addresses...)
			}
		}
	}

	var balancers netv1.LoadBalancerList
	if err := n.List(ctx, &balancers); err != nil {
		return out, err
	}
	for _, balancer := range balancers.Items {
		if balancer.Spec.Frontend.ElasticIPRef == nil {
			continue
		}
		admitted, err := n.admits(ctx, balancer.Namespace)
		if err != nil {
			return out, err
		}
		if !admitted {
			continue
		}
		here, err := n.hasTargets(ctx, &balancer)
		if err != nil {
			return out, err
		}
		if !here {
			continue
		}
		eip := &netv1.ElasticIP{}
		if err := n.Get(ctx, types.NamespacedName{Namespace: balancer.Namespace, Name: balancer.Spec.Frontend.ElasticIPRef.Name}, eip); client.IgnoreNotFound(err) != nil {
			return out, err
		}
		use(eip)
	}

	out.externalNetworks = slices.SortedFunc(maps.Keys(external), func(a, b string) int {
		// The default one comes first: it has the default route.
		if (a == n.fallback) != (b == n.fallback) {
			if a == n.fallback {
				return -1
			}
			return 1
		}
		return strings.Compare(a, b)
	})
	slices.Sort(out.dedicated)
	out.dedicated = slices.Compact(out.dedicated)
	return out, nil
}

// subnet returns the Subnet when it is one of the Network.
func (n needReader) subnet(ctx context.Context, namespace, name string) (*netv1.Subnet, error) {
	subnet := &netv1.Subnet{}
	if err := n.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, subnet); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	if networkOf(subnet) != client.ObjectKeyFromObject(n.network) {
		return nil, nil
	}
	return subnet, nil
}

// workload says whether the workload is on the router, and with which private addresses.
func (n needReader) workload(ctx context.Context, namespace string, ref netv1.WorkloadRef) (bool, []string, error) {
	subnetName := ""
	if ref.SubnetRef != nil {
		subnetName = ref.SubnetRef.Name
	}
	var addresses []string
	switch ref.Kind {
	case netv1.WorkloadAddress:
		addresses = []string{ref.Address}
	case netv1.WorkloadPrivateIP:
		private := &netv1.PrivateIP{}
		if err := n.Get(ctx, types.NamespacedName{Namespace: namespace, Name: ref.Name}, private); err != nil {
			return false, nil, client.IgnoreNotFound(err)
		}
		subnetName, addresses = private.Spec.SubnetRef.Name, private.Status.Addresses
	default:
		pods, err := n.pods(ctx, namespace, ref)
		if err != nil {
			return false, nil, err
		}
		here := false
		for _, pod := range pods {
			on, ips := n.onRouter(&pod)
			here = here || on
			addresses = append(addresses, ips...)
		}
		if here || len(pods) != 0 || subnetName == "" {
			return here, addresses, nil
		}
		// A stopped workload is where its Subnet says.
	}
	if subnetName == "" {
		return false, nil, nil
	}
	subnet, err := n.subnet(ctx, namespace, subnetName)
	return subnet != nil, addresses, err
}

func (n needReader) pods(ctx context.Context, namespace string, ref netv1.WorkloadRef) ([]corev1.Pod, error) {
	if ref.Kind == netv1.WorkloadVirtualMachine {
		var pods corev1.PodList
		err := n.List(ctx, &pods, client.InNamespace(namespace), client.MatchingLabels{vmNameLabel: ref.Name})
		return pods.Items, err
	}
	pod := &corev1.Pod{}
	if err := n.Get(ctx, types.NamespacedName{Namespace: namespace, Name: ref.Name}, pod); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	return []corev1.Pod{*pod}, nil
}

// onRouter says whether an interface of the pod is on the router, and with which addresses.
func (n needReader) onRouter(pod *corev1.Pod) (bool, []string) {
	on := false
	var addresses []string
	for key, value := range pod.Annotations {
		prefix, found := strings.CutSuffix(key, routerAnnotationSuffix)
		if !found || value != n.record {
			continue
		}
		on = true
		addresses = append(addresses, splitList(pod.Annotations[prefix+ipAnnotationSuffix])...)
	}
	return on, addresses
}

func (n needReader) hasTargets(ctx context.Context, balancer *netv1.LoadBalancer) (bool, error) {
	for _, listener := range balancer.Spec.Listeners {
		for _, member := range listener.Targets.Members {
			here, _, err := n.workload(ctx, balancer.Namespace, member)
			if err != nil || here {
				return here, err
			}
		}
		if listener.Targets.Selector == nil {
			continue
		}
		selector, err := metav1.LabelSelectorAsSelector(listener.Targets.Selector)
		if err != nil {
			continue // the balancer reports it
		}
		var pods corev1.PodList
		if err := n.List(ctx, &pods, client.InNamespace(balancer.Namespace), client.MatchingLabelsSelector{Selector: selector}); err != nil {
			return false, err
		}
		for _, pod := range pods.Items {
			if here, _ := n.onRouter(&pod); here {
				return true, nil
			}
		}
	}
	return false, nil
}
