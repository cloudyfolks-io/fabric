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
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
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

// podInterface is one interface of a pod that has an address.
type podInterface struct {
	provider, logicalSwitch string
	// router and addresses come from the records, see placement.recorded.
	router, addresses string
}

// interfacesOf returns the interfaces that the annotations of a pod name, the default one
// first.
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
		}
	}
	return out
}

// portOwner is what the logical switch port of an interface is named after: the VM when
// the address stays with it, else the pod.
func portOwner(pod *corev1.Pod, provider string) string {
	if vm := pod.Annotations[fmt.Sprintf(util.VMAnnotationTemplate, provider)]; vm != "" {
		return vm
	}
	return pod.Name
}

func portName(pod *corev1.Pod, provider string) string {
	return ovs.PodNameToPortName(portOwner(pod, provider), pod.Namespace, provider)
}

// recorded keeps the interfaces on public Subnets that the pod really has. Whoever writes a
// pod writes its annotations, so they only say where to look: the IP record, which Fabric
// alone writes, has the switch and the address, and the Subnet record has the router.
func (p placement) recorded(ctx context.Context, c client.Reader, cfg netapi.Config, pod *corev1.Pod, interfaces []podInterface) ([]podInterface, error) {
	var out []podInterface
	for _, i := range interfaces {
		subnet := p.public[i.logicalSwitch]
		if subnet == nil {
			continue
		}
		ip := &fabricv1.IP{}
		if err := c.Get(ctx, types.NamespacedName{Name: portName(pod, i.provider)}, ip); err != nil {
			if client.IgnoreNotFound(err) != nil {
				return nil, err
			}
			continue
		}
		// A port name can be read two ways, because pod names have dots.
		if ip.Spec.Namespace != pod.Namespace || ip.Spec.PodName != portOwner(pod, i.provider) || ip.Spec.Subnet != i.logicalSwitch {
			continue
		}
		allowed, err := netapi.MayAttach(ctx, c, cfg, pod.Namespace, subnet)
		if err != nil {
			return nil, err
		}
		if !allowed {
			continue
		}
		record := &fabricv1.Subnet{}
		if err := c.Get(ctx, types.NamespacedName{Name: i.logicalSwitch}, record); err != nil {
			if client.IgnoreNotFound(err) != nil {
				return nil, err
			}
			continue
		}
		i.router, i.addresses = record.Spec.Vpc, ip.Spec.IPAddress
		out = append(out, i)
	}
	return out, nil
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
	// public holds the public Subnets by their switch: only their ports are targets.
	public map[string]*netv1.Subnet
	// frontend is the switch of an internal frontend, router its router.
	frontend, router string
	// strict takes only the interface on the frontend: it is in another namespace.
	strict bool
}

func (p placement) choose(interfaces []podInterface, subnet string) (podInterface, bool) {
	usable := func(i podInterface) bool {
		switch {
		case i.router == "":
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
	p := placement{public: map[string]*netv1.Subnet{}}
	for i := range subnets.Items {
		if s := &subnets.Items[i]; s.Status.OVNName != "" {
			p.public[s.Status.OVNName] = s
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
	var severalNetworks error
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
		interfaces, err := p.recorded(ctx, c, d.Config(), t.pod, interfacesOf(t.pod))
		if err != nil {
			return "", nil, nil, err
		}
		i, ok := p.choose(interfaces, subnet)
		if !ok {
			continue
		}
		for value := range strings.SplitSeq(i.addresses, ",") {
			address, err := netip.ParseAddr(value)
			// Two launcher pods of a migrating VM have one address.
			if err != nil || seen[value] {
				continue
			}
			// Those of the first Network keep their traffic.
			if router != "" && i.router != router {
				severalNetworks = &netapi.Refusal{Reason: netv1.ReasonInvalid, Message: "the targets are on several Networks"}
				continue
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
	return router, backends, sources, severalNetworks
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
// The engine uses the same key and annotation for the checks of Services.
func healthSourceClaim(record string, addresses []string) netapi.Claim {
	return netapi.Claim{Pool: record, Key: netapi.HealthCheckSourceKey(record), Addresses: addresses}
}

// healthSource returns the addresses that health checks of the ports of a switch come
// from. The Subnet record keeps them.
func healthSource(ctx context.Context, c client.Client, d *netapi.Deps, record string) ([]string, error) {
	s := &fabricv1.Subnet{}
	if err := c.Get(ctx, types.NamespacedName{Name: record}, s); err != nil {
		return nil, fmt.Errorf("record of Subnet %s: %w", record, err)
	}
	if v := s.Annotations[util.HealthCheckSourceAnnotation]; v != "" {
		return strings.Split(v, ","), nil
	}
	addresses, err := claimHealthSource(ctx, c, d, record)
	if err != nil || d.Config().DryRun {
		return addresses, err
	}
	before := s.DeepCopy()
	s.Annotations = maps.Clone(s.Annotations)
	if s.Annotations == nil {
		s.Annotations = map[string]string{}
	}
	s.Annotations[util.HealthCheckSourceAnnotation] = strings.Join(addresses, ",")
	// A value that the engine wrote meanwhile is never written over.
	if err := c.Patch(ctx, s, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
		return nil, fmt.Errorf("keep the health check source of Subnet %s: %w", record, err)
	}
	return addresses, nil
}

// claimHealthSource takes over the address of the Vip that is named like the Subnet record,
// which an earlier release probed from, and else allocates one.
func claimHealthSource(ctx context.Context, c client.Reader, d *netapi.Deps, record string) ([]string, error) {
	existing, err := probeVip(ctx, c, record)
	if err != nil || (len(existing) != 0 && d.Config().DryRun) {
		return existing, err
	}
	if len(existing) != 0 {
		// The engine holds the address under the name of the Vip.
		d.Addresses.Release(record, record)
	}
	claim, err := d.Addresses.Claim(ctx, healthSourceClaim(record, existing))
	if err != nil {
		if len(existing) != 0 {
			if _, held := d.Addresses.Claim(ctx, netapi.Claim{Pool: record, Key: record, Addresses: existing}); held != nil {
				ctrl.LoggerFrom(ctx).Error(held, "hold the address of the Vip again", "vip", record)
			}
		}
		return nil, err
	}
	return claim.Addresses, nil
}

// probeVip returns the addresses of the Vip of the name, when it is on the Subnet record of
// that name. It reads the object untyped: the kind goes away.
func probeVip(ctx context.Context, c client.Reader, record string) ([]string, error) {
	vip := &unstructured.Unstructured{}
	vip.SetGroupVersionKind(fabricv1.SchemeGroupVersion.WithKind("Vip"))
	if err := c.Get(ctx, types.NamespacedName{Name: record}, vip); err != nil {
		if meta.IsNoMatchError(err) {
			return nil, nil
		}
		return nil, client.IgnoreNotFound(err)
	}
	if subnet, _, _ := unstructured.NestedString(vip.Object, "spec", "subnet"); subnet != record {
		return nil, nil
	}
	var addresses []string
	for _, field := range []string{"v4ip", "v6ip"} {
		if address, _, _ := unstructured.NestedString(vip.Object, "status", field); address != "" {
			addresses = append(addresses, address)
		}
	}
	return addresses, nil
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
		if v := s.Annotations[util.HealthCheckSourceAnnotation]; v != "" {
			claims = append(claims, healthSourceClaim(s.Name, strings.Split(v, ",")))
		}
	}
	return claims, nil
}

// watchTargets looks again at the balancers of a namespace when one of its pods changes,
// or the IP record of one, which may reach the cache after the pod.
func watchTargets(c client.Reader) func(*builder.Builder) {
	balancersOf := func(ctx context.Context, namespace string) []reconcile.Request {
		var list netv1.LoadBalancerList
		if err := c.List(ctx, &list, client.InNamespace(namespace)); err != nil {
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
	}
	return func(b *builder.Builder) {
		b.Watches(&corev1.Pod{}, handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, pod client.Object) []reconcile.Request {
			return balancersOf(ctx, pod.GetNamespace())
		}))
		b.Watches(&fabricv1.IP{}, handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, o client.Object) []reconcile.Request {
			ip, ok := o.(*fabricv1.IP)
			if !ok || ip.Spec.Namespace == "" {
				return nil
			}
			return balancersOf(ctx, ip.Spec.Namespace)
		}))
	}
}
