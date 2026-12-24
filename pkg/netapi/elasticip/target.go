package elasticip

import (
	"cmp"
	"context"
	"net/netip"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/ovs"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

const (
	vmNameLabel        = "vm.kubevirt.io/name"
	ipAnnotationSuffix = ".cloudyfolks.io/ip_address"
)

// endpoint is one private address of a workload.
type endpoint struct {
	router string
	ip     netip.Addr
	// mac and port of the interface. They are empty for an address that no single port has.
	mac, port string
}

// resolve returns the addresses of the workload, one per family.
func (r *reconciler) resolve(ctx context.Context, namespace string, ref netv1.WorkloadRef) ([]endpoint, error) {
	switch ref.Kind {
	case netv1.WorkloadPod:
		return r.podEndpoints(ctx, namespace, ref)
	case netv1.WorkloadVirtualMachine:
		return r.vmEndpoints(ctx, namespace, ref)
	case netv1.WorkloadPrivateIP:
		return r.privateIPEndpoints(ctx, namespace, ref.Name)
	case netv1.WorkloadAddress:
		return r.addressEndpoint(ctx, namespace, ref)
	}
	return nil, refusal(netv1.ReasonUnsupported, "the target kind %s is not supported", ref.Kind)
}

func (r *reconciler) podEndpoints(ctx context.Context, namespace string, ref netv1.WorkloadRef) ([]endpoint, error) {
	pod := &corev1.Pod{}
	if err := r.client.Get(ctx, types.NamespacedName{Namespace: namespace, Name: ref.Name}, pod); err != nil {
		return nil, notFound(err, "there is no Pod "+ref.Name)
	}
	record, err := r.switchOf(ctx, namespace, ref.SubnetRef)
	if err != nil {
		return nil, err
	}
	if terminated(pod) {
		return nil, pending("the Pod %s has ended", ref.Name)
	}
	return interfaceOf(pod, record)
}

// vmEndpoints takes the newest pod that has an address. During a migration both pods of
// a virtual machine have the same one.
func (r *reconciler) vmEndpoints(ctx context.Context, namespace string, ref netv1.WorkloadRef) ([]endpoint, error) {
	var pods corev1.PodList
	if err := r.client.List(ctx, &pods, client.InNamespace(namespace), client.MatchingLabels{vmNameLabel: ref.Name}); err != nil {
		return nil, err
	}
	record, err := r.switchOf(ctx, namespace, ref.SubnetRef)
	if err != nil {
		return nil, err
	}
	slices.SortFunc(pods.Items, func(a, b corev1.Pod) int {
		if deleted := a.DeletionTimestamp.IsZero(); deleted != b.DeletionTimestamp.IsZero() {
			if deleted {
				return -1
			}
			return 1
		}
		return cmp.Or(b.CreationTimestamp.Compare(a.CreationTimestamp.Time), strings.Compare(a.Name, b.Name))
	})
	problem := pending("the VirtualMachine %s has no running pod with an address", ref.Name)
	for i := range pods.Items {
		if terminated(&pods.Items[i]) {
			continue
		}
		endpoints, err := interfaceOf(&pods.Items[i], record)
		if err == nil {
			return endpoints, nil
		}
		problem = err
	}
	return nil, problem
}

func terminated(pod *corev1.Pod) bool {
	return pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed
}

// switchOf is the switch of the Subnet that a target names, or nothing.
func (r *reconciler) switchOf(ctx context.Context, namespace string, ref *netv1.LocalRef) (string, error) {
	if ref == nil {
		return "", nil
	}
	subnet := &netv1.Subnet{}
	if err := r.client.Get(ctx, types.NamespacedName{Namespace: namespace, Name: ref.Name}, subnet); err != nil {
		return "", notFound(err, "there is no Subnet "+ref.Name)
	}
	return netapi.OVNName(subnet, subnet.Status.OVNName, netv1.RecordName), nil
}

// interfaceOf reads the interface of the pod on the switch. Without a switch it is the
// default one, or the only one that is on a router.
func interfaceOf(pod *corev1.Pod, record string) ([]endpoint, error) {
	annotation := func(template, provider string) string {
		return pod.Annotations[strings.Replace(template, "%s", provider, 1)]
	}
	var providers []string
	for key := range pod.Annotations {
		provider, found := strings.CutSuffix(key, ipAnnotationSuffix)
		if found && annotation(util.AllocatedAnnotationTemplate, provider) == "true" &&
			annotation(util.LogicalRouterAnnotationTemplate, provider) != "" &&
			(record == "" || annotation(util.LogicalSwitchAnnotationTemplate, provider) == record) {
			providers = append(providers, provider)
		}
	}
	if slices.Contains(providers, util.OvnProvider) {
		providers = []string{util.OvnProvider}
	}
	switch {
	case len(providers) == 0:
		return nil, pending("the pod %s has no address yet", pod.Name)
	case len(providers) > 1:
		return nil, refusal(netv1.ReasonInvalid, "the pod %s has several interfaces, set subnetRef", pod.Name)
	}
	provider := providers[0]
	name := cmp.Or(annotation(util.VMAnnotationTemplate, provider), pod.Name)
	var out []endpoint
	for value := range strings.SplitSeq(annotation(util.IPAddressAnnotationTemplate, provider), ",") {
		ip, err := netip.ParseAddr(value)
		if err != nil {
			return nil, pending("the pod %s has no address yet", pod.Name)
		}
		out = append(out, endpoint{
			router: annotation(util.LogicalRouterAnnotationTemplate, provider),
			ip:     ip,
			mac:    annotation(util.MacAddressAnnotationTemplate, provider),
			port:   ovs.PodNameToPortName(name, pod.Namespace, provider),
		})
	}
	return out, nil
}

func (r *reconciler) privateIPEndpoints(ctx context.Context, namespace, name string) ([]endpoint, error) {
	private := &netv1.PrivateIP{}
	if err := r.client.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, private); err != nil {
		return nil, notFound(err, "there is no PrivateIP "+name)
	}
	record, err := r.switchOf(ctx, namespace, &private.Spec.SubnetRef)
	if err != nil {
		return nil, err
	}
	subnet, err := r.subnetRecord(ctx, record)
	if err != nil {
		return nil, err
	}
	var out []endpoint
	for _, value := range private.Status.Addresses {
		if ip, err := netip.ParseAddr(value); err == nil {
			out = append(out, endpoint{router: subnet.Spec.Vpc, ip: ip})
		}
	}
	if len(out) == 0 {
		return nil, pending("the PrivateIP %s has no address yet", name)
	}
	return out, nil
}

func (r *reconciler) subnetRecord(ctx context.Context, name string) (*fabricv1.Subnet, error) {
	record := &fabricv1.Subnet{}
	if err := r.client.Get(ctx, types.NamespacedName{Name: name}, record); err != nil {
		if k8serrors.IsNotFound(err) {
			return nil, pending("the Subnet record %s is not there yet", name)
		}
		return nil, err
	}
	return record, nil
}

// addressEndpoint takes any address of a Subnet, so the Subnet must be the one that the
// record was made for.
func (r *reconciler) addressEndpoint(ctx context.Context, namespace string, ref netv1.WorkloadRef) ([]endpoint, error) {
	if ref.SubnetRef == nil {
		return nil, refusal(netv1.ReasonInvalid, "the target kind Address needs subnetRef")
	}
	name, err := r.switchOf(ctx, namespace, ref.SubnetRef)
	if err != nil {
		return nil, err
	}
	record, err := r.subnetRecord(ctx, name)
	if err != nil {
		return nil, err
	}
	if l := record.Labels; l[netv1.LabelOwnerKind] != "Subnet" || l[netv1.LabelOwnerNamespace] != namespace || l[netv1.LabelOwnerName] != ref.SubnetRef.Name {
		return nil, refusal(netv1.ReasonNotPermitted, "the Subnet %s does not own the record %s", ref.SubnetRef.Name, name)
	}
	ip, err := netip.ParseAddr(ref.Address)
	if err != nil || !slices.ContainsFunc(strings.Split(record.Spec.CIDRBlock, ","), func(cidr string) bool {
		prefix, err := netip.ParsePrefix(cidr)
		return err == nil && prefix.Contains(ip)
	}) {
		return nil, refusal(netv1.ReasonInvalid, "the address %s is not inside the Subnet %s", ref.Address, ref.SubnetRef.Name)
	}
	return []endpoint{{router: record.Spec.Vpc, ip: ip}}, nil
}

// sameFamily returns the endpoint with the family of the address.
func sameFamily(endpoints []endpoint, address netip.Addr) (endpoint, bool) {
	i := slices.IndexFunc(endpoints, func(e endpoint) bool { return e.ip.Is4() == address.Is4() })
	if i < 0 {
		return endpoint{}, false
	}
	return endpoints[i], true
}
