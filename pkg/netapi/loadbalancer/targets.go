package loadbalancer

import (
	"context"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/ovs"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

const kubevirtVMNameLabel = "vm.kubevirt.io/name"

func init() { netapi.RegisterRestorer(restoreHealthSources) }

// podInterface is one interface of a pod that Fabric has given an address.
type podInterface struct {
	provider, logicalSwitch, router, addresses string
}

// interfacesOf returns the interfaces of a pod, the default one first.
func interfacesOf(pod *corev1.Pod) []podInterface {
	suffix := strings.TrimPrefix(util.AllocatedAnnotationTemplate, "%s")
	var providers []string
	for key, value := range pod.Annotations {
		if provider, ok := strings.CutSuffix(key, suffix); ok && value == "true" {
			providers = append(providers, provider)
		}
	}
	slices.SortFunc(providers, func(a, b string) int {
		switch util.OvnProvider {
		case a:
			return -1
		case b:
			return 1
		}
		return strings.Compare(a, b)
	})
	out := make([]podInterface, len(providers))
	for i, provider := range providers {
		out[i] = podInterface{
			provider:      provider,
			logicalSwitch: pod.Annotations[fmt.Sprintf(util.LogicalSwitchAnnotationTemplate, provider)],
			router:        pod.Annotations[fmt.Sprintf(util.LogicalRouterAnnotationTemplate, provider)],
			addresses:     pod.Annotations[fmt.Sprintf(util.IPAddressAnnotationTemplate, provider)],
		}
	}
	return out
}

// portName is the logical switch port of an interface, which is named after the VM when
// the address stays with it.
func portName(pod *corev1.Pod, provider string) string {
	name := pod.Annotations[fmt.Sprintf(util.VMAnnotationTemplate, provider)]
	if name == "" {
		name = pod.Name
	}
	return ovs.PodNameToPortName(name, pod.Namespace, provider)
}

func answers(pod *corev1.Pod) bool {
	return !pod.Spec.HostNetwork && pod.DeletionTimestamp == nil &&
		pod.Status.Phase != corev1.PodSucceeded && pod.Status.Phase != corev1.PodFailed
}

func ofVM(pod *corev1.Pod, vm string) bool {
	return pod.Labels[kubevirtVMNameLabel] == vm || pod.Annotations[fmt.Sprintf(util.VMAnnotationTemplate, util.OvnProvider)] == vm
}

// candidate is a pod that a listener names, on the interface of subnet when it names one.
type candidate struct {
	pod    *corev1.Pod
	subnet *netv1.LocalRef
}

func candidates(ctx context.Context, c client.Reader, namespace string, targets netv1.Targets) ([]candidate, error) {
	if targets.Selector == nil && len(targets.Members) == 0 {
		return nil, nil
	}
	var pods corev1.PodList
	if targets.Selector != nil {
		selector, err := metav1.LabelSelectorAsSelector(targets.Selector)
		if err != nil {
			return nil, &netapi.Refusal{Reason: netv1.ReasonInvalid, Message: "selector: " + err.Error()}
		}
		if err := c.List(ctx, &pods, client.InNamespace(namespace), client.MatchingLabelsSelector{Selector: selector}); err != nil {
			return nil, err
		}
	} else if err := c.List(ctx, &pods, client.InNamespace(namespace)); err != nil {
		return nil, err
	}
	slices.SortFunc(pods.Items, func(a, b corev1.Pod) int { return strings.Compare(a.Name, b.Name) })

	var out []candidate
	for i := range pods.Items {
		pod := &pods.Items[i]
		if !answers(pod) {
			continue
		}
		if targets.Selector != nil {
			out = append(out, candidate{pod: pod})
			continue
		}
		for _, m := range targets.Members {
			if (m.Kind == netv1.WorkloadPod && m.Name == pod.Name) || (m.Kind == netv1.WorkloadVirtualMachine && ofVM(pod, m.Name)) {
				out = append(out, candidate{pod: pod, subnet: m.SubnetRef})
			}
		}
	}
	return out, nil
}

// placement says which interface of a target serves a listener.
type placement struct {
	// public holds the switches of the public Subnets: only their ports are targets.
	public map[string]bool
	// frontend is the switch of an internal frontend, router its router.
	frontend, router string
	// strict takes only the interface on the frontend: it is in another namespace.
	strict bool
}

func (p placement) choose(interfaces []podInterface, subnet string) (podInterface, bool) {
	usable := func(i podInterface) bool {
		switch {
		case i.router == "" || !p.public[i.logicalSwitch]:
			return false
		case subnet != "":
			return i.logicalSwitch == subnet
		case p.strict:
			return i.logicalSwitch == p.frontend
		}
		return p.router == "" || i.router == p.router
	}
	if p.frontend != "" && subnet == "" {
		if i := slices.IndexFunc(interfaces, func(i podInterface) bool { return usable(i) && i.logicalSwitch == p.frontend }); i >= 0 {
			return interfaces[i], true
		}
	}
	if i := slices.IndexFunc(interfaces, usable); i >= 0 {
		return interfaces[i], true
	}
	return podInterface{}, false
}

func placementOf(ctx context.Context, c client.Reader, d *netapi.Deps, lb *netv1.LoadBalancer) (placement, error) {
	var subnets netv1.SubnetList
	if err := c.List(ctx, &subnets); err != nil {
		return placement{}, err
	}
	p := placement{public: map[string]bool{}}
	for _, s := range subnets.Items {
		if s.Status.OVNName != "" {
			p.public[s.Status.OVNName] = true
		}
	}
	if lb.Spec.Frontend.Internal == nil {
		return p, nil
	}
	front, err := frontendSubnet(ctx, c, d, lb)
	if err != nil {
		return placement{}, err
	}
	p.frontend, p.router = front.logicalSwitch, front.router
	p.strict = front.namespace != lb.Namespace
	return p, nil
}

// resolveTargets returns the targets of one listener, the one router that they are on and
// where the health check of each comes from, by address.
func resolveTargets(ctx context.Context, c client.Client, d *netapi.Deps, lb *netv1.LoadBalancer, listener netv1.Listener) (string, []netapi.Backend, map[string]string, error) {
	found, err := candidates(ctx, c, lb.Namespace, listener.Targets)
	if err != nil || len(found) == 0 {
		return "", nil, nil, err
	}
	p, err := placementOf(ctx, c, d, lb)
	if err != nil || (lb.Spec.Frontend.Internal != nil && p.router == "") {
		return "", nil, nil, err
	}

	// OVN checks TCP and UDP only.
	checked := (listener.HealthCheck.Enabled == nil || *listener.HealthCheck.Enabled) && listener.Protocol != netv1.ProtocolSCTP
	var router string
	var backends []netapi.Backend
	sources := map[string]string{}
	bySwitch := map[string][]string{}
	seen := map[string]bool{}
	for _, t := range found {
		subnet := ""
		if t.subnet != nil {
			if subnet, err = switchOf(ctx, c, lb.Namespace, t.subnet.Name); err != nil {
				return "", nil, nil, err
			}
			if subnet == "" {
				continue
			}
		}
		i, ok := p.choose(interfacesOf(t.pod), subnet)
		if !ok {
			continue
		}
		for value := range strings.SplitSeq(i.addresses, ",") {
			address, err := netip.ParseAddr(value)
			// Two launcher pods of a migrating VM have one address.
			if err != nil || seen[value] {
				continue
			}
			if router != "" && i.router != router {
				return "", nil, nil, &netapi.Refusal{Reason: netv1.ReasonInvalid, Message: "the targets are on several Networks"}
			}
			router, seen[value] = i.router, true
			backends = append(backends, netapi.Backend{Address: value, Port: listener.TargetPort, LogicalPort: portName(t.pod, i.provider)})
			if !checked {
				continue
			}
			of, ok := bySwitch[i.logicalSwitch]
			if !ok {
				if of, err = healthSource(ctx, c, d, i.logicalSwitch); err != nil {
					return "", nil, nil, err
				}
				bySwitch[i.logicalSwitch] = of
			}
			for _, source := range of {
				if s, err := netip.ParseAddr(source); err == nil && s.Is4() == address.Is4() {
					sources[value] = source
				}
			}
		}
	}
	slices.SortFunc(backends, func(a, b netapi.Backend) int { return strings.Compare(a.Address, b.Address) })
	return router, backends, sources, nil
}

// switchOf is the switch of a Subnet of the namespace, or empty while it has none.
func switchOf(ctx context.Context, c client.Reader, namespace, name string) (string, error) {
	s := &netv1.Subnet{}
	if err := c.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, s); err != nil {
		return "", client.IgnoreNotFound(err)
	}
	return s.Status.OVNName, nil
}

// healthSourceClaim is the one claim of a Subnet record for the source of health checks.
func healthSourceClaim(record string, addresses []string) netapi.Claim {
	return netapi.Claim{Pool: record, Key: "HealthSource//" + record, Addresses: addresses}
}

// healthSource returns the addresses that health checks of the ports of a switch come
// from. The Subnet record keeps them.
func healthSource(ctx context.Context, c client.Client, d *netapi.Deps, record string) ([]string, error) {
	s := &fabricv1.Subnet{}
	if err := c.Get(ctx, types.NamespacedName{Name: record}, s); err != nil {
		return nil, fmt.Errorf("record of Subnet %s: %w", record, err)
	}
	if v := s.Annotations[util.HealthSourceAnnotation]; v != "" {
		return strings.Split(v, ","), nil
	}
	claim, err := d.Addresses.Claim(ctx, healthSourceClaim(record, nil))
	if err != nil {
		return nil, err
	}
	if d.Config().DryRun {
		return claim.Addresses, nil
	}
	before := s.DeepCopy()
	s.Annotations = maps.Clone(s.Annotations)
	if s.Annotations == nil {
		s.Annotations = map[string]string{}
	}
	s.Annotations[util.HealthSourceAnnotation] = strings.Join(claim.Addresses, ",")
	if err := c.Patch(ctx, s, client.MergeFrom(before)); err != nil {
		return nil, fmt.Errorf("keep the health check source of Subnet %s: %w", record, err)
	}
	return claim.Addresses, nil
}

func restoreHealthSources(ctx context.Context, c client.Reader) ([]netapi.Claim, error) {
	var records fabricv1.SubnetList
	if err := c.List(ctx, &records); err != nil {
		if meta.IsNoMatchError(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("list the Subnet records: %w", err)
	}
	var claims []netapi.Claim
	for _, s := range records.Items {
		if v := s.Annotations[util.HealthSourceAnnotation]; v != "" {
			claims = append(claims, healthSourceClaim(s.Name, strings.Split(v, ",")))
		}
	}
	return claims, nil
}

// watchTargets looks again at the balancers of a namespace when one of its pods changes.
func watchTargets(c client.Reader) func(*builder.Builder) {
	return func(b *builder.Builder) {
		b.Watches(&corev1.Pod{}, handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, pod client.Object) []reconcile.Request {
			var list netv1.LoadBalancerList
			if err := c.List(ctx, &list, client.InNamespace(pod.GetNamespace())); err != nil {
				ctrl.LoggerFrom(ctx).Error(err, "list the load balancers")
				return nil
			}
			var requests []reconcile.Request
			for i := range list.Items {
				if slices.ContainsFunc(list.Items[i].Spec.Listeners, func(l netv1.Listener) bool {
					return l.Targets.Selector != nil || len(l.Targets.Members) != 0
				}) {
					requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&list.Items[i])})
				}
			}
			return requests
		}))
	}
}
