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
	vmNameLabel               = "vm.kubevirt.io/name"
	allocatedAnnotationSuffix = ".cloudyfolks.io/allocated"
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
	return r.interfaceOf(ctx, pod, record)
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
		endpoints, err := r.interfaceOf(ctx, &pods.Items[i], record)
		if err == nil {
			return endpoints, nil
		}
		if !isProblem(err) {
			return nil, err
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

// interfaceOf finds the interface of the pod on the switch. Without a switch it is the
// default one, or the only one that is on a router.
//
// Whoever may patch a pod can write any router and address into its annotations, so they
// only name the interfaces. The rest comes from the IP record, which only Fabric writes.
func (r *reconciler) interfaceOf(ctx context.Context, pod *corev1.Pod, record string) ([]endpoint, error) {
	found := map[string]iface{}
	for key, value := range pod.Annotations {
		provider, ok := strings.CutSuffix(key, allocatedAnnotationSuffix)
		if !ok || value != "true" {
			continue
		}
		i, ok, err := r.interfaceRecord(ctx, pod, provider)
		if err != nil {
			return nil, err
		}
		if ok && (record == "" || i.subnet.Name == record) {
			found[provider] = i
		}
	}
	if i, ok := found[util.OvnProvider]; ok {
		found = map[string]iface{util.OvnProvider: i}
	}
	switch {
	case len(found) == 0:
		return nil, pending("the pod %s has no address yet", pod.Name)
	case len(found) > 1:
		return nil, refusal(netv1.ReasonInvalid, "the pod %s has several interfaces, set subnetRef", pod.Name)
	}
	var i iface
	for _, only := range found {
		i = only
	}
	if err := r.mayUse(ctx, pod.Namespace, i.subnet); err != nil {
		return nil, err
	}
	var out []endpoint
	for value := range strings.SplitSeq(i.ip.Spec.IPAddress, ",") {
		ip, err := netip.ParseAddr(value)
		if err != nil {
			return nil, pending("the pod %s has no address yet", pod.Name)
		}
		out = append(out, endpoint{router: i.subnet.Spec.Vpc, ip: ip, mac: i.ip.Spec.MacAddress, port: i.ip.Name})
	}
	return out, nil
}

// iface is what the engine records about an interface of a pod.
type iface struct {
	ip     *fabricv1.IP
	subnet *fabricv1.Subnet
}

// interfaceRecord returns the records of the interface of a provider, if it is on a router.
func (r *reconciler) interfaceRecord(ctx context.Context, pod *corev1.Pod, provider string) (iface, bool, error) {
	name := cmp.Or(pod.Annotations[strings.Replace(util.VMAnnotationTemplate, "%s", provider, 1)], pod.Name)
	ip := &fabricv1.IP{}
	if err := r.client.Get(ctx, types.NamespacedName{Name: ovs.PodNameToPortName(name, pod.Namespace, provider)}, ip); err != nil {
		return iface{}, false, client.IgnoreNotFound(err)
	}
	// Names with dots can make the port name of another namespace.
	if ip.Spec.Namespace != pod.Namespace || ip.Spec.PodName != name {
		return iface{}, false, nil
	}
	subnet := &fabricv1.Subnet{}
	if err := r.client.Get(ctx, types.NamespacedName{Name: ip.Spec.Subnet}, subnet); err != nil {
		return iface{}, false, client.IgnoreNotFound(err)
	}
	onRouter := subnet.Spec.Vpc != "" && (subnet.Spec.Vlan == "" || subnet.Spec.LogicalGateway || subnet.Spec.U2OInterconnection)
	return iface{ip: ip, subnet: subnet}, onRouter, nil
}

// mayUse refuses a switch that is not the record of a Subnet that the namespace may attach to.
func (r *reconciler) mayUse(ctx context.Context, namespace string, record *fabricv1.Subnet) error {
	denied := refusal(netv1.ReasonNotPermitted, "the namespace %s may not use the switch %s", namespace, record.Name)
	l := record.Labels
	if l[netv1.LabelOwnerKind] != "Subnet" {
		return denied
	}
	subnet := &netv1.Subnet{}
	if err := r.client.Get(ctx, types.NamespacedName{Namespace: l[netv1.LabelOwnerNamespace], Name: l[netv1.LabelOwnerName]}, subnet); err != nil {
		if k8serrors.IsNotFound(err) {
			return denied
		}
		return err
	}
	if netapi.OVNName(subnet, subnet.Status.OVNName, netv1.RecordName) != record.Name {
		return denied
	}
	permitted, err := netapi.MayAttach(ctx, r.client, r.deps.Config(), namespace, subnet)
	if err != nil {
		return err
	}
	if !permitted {
		return denied
	}
	return nil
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
