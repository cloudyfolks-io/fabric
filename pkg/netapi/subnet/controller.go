package subnet

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"math/big"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/feature/rangepolicy"
	"github.com/cloudyfolks-io/fabric/pkg/handoff/route"
	"github.com/cloudyfolks-io/fabric/pkg/internal"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/ovs"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

const kind = "Subnet"

// optionalFields of the record are removed when the Subnet does not ask for them, also
// when another writer set them before the record was taken over.
var optionalFields = []string{"enableDHCP", "dhcpV4Options", "dhcpV6Options", "mtu"}

// libraries is what other packages decide or write for a Subnet.
type libraries struct {
	checkRange      func(netip.Prefix, rangepolicy.Policy, []rangepolicy.Named) *netapi.Refusal
	syncIsolation   func(ovs.NbClient, netapi.Owner, string, []netip.Addr, netv1.IsolationExceptions) error
	deleteIsolation func(ovs.NbClient, netapi.Owner, string) error
	configureIPv6   func(*fabricv1.SubnetSpec) error
}

type reconciler struct {
	client client.Client
	mapper meta.RESTMapper
	deps   *netapi.Deps
	libs   libraries
}

func ownerOf(s *netv1.Subnet) netapi.Owner {
	return netapi.Owner{Kind: kind, Namespace: s.Namespace, Name: s.Name, UID: s.UID}
}

func (r *reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	subnet := &netv1.Subnet{}
	if err := r.client.Get(ctx, req.NamespacedName, subnet); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	cfg := r.deps.Config()
	if !subnet.DeletionTimestamp.IsZero() {
		return r.finalize(ctx, cfg, subnet)
	}
	if !cfg.DryRun && !controllerutil.ContainsFinalizer(subnet, netv1.Finalizer) {
		before := subnet.DeepCopy()
		controllerutil.AddFinalizer(subnet, netv1.Finalizer)
		if err := r.client.Patch(ctx, subnet, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
			return ctrl.Result{}, err
		}
	}

	before := subnet.DeepCopy()
	result, err := r.program(ctx, cfg, subnet)
	var refusal *netapi.Refusal
	switch {
	case errors.As(err, &refusal):
		netapi.Refuse(&subnet.Status.Status, subnet.Generation, refusal.Reason, refusal.Message)
		// The configuration has no watch, and it may permit this later.
		result = ctrl.Result{RequeueAfter: resync}
	case err != nil:
		return ctrl.Result{}, err
	}
	return result, netapi.Publish(ctx, r.client, subnet, before)
}

// program writes what the Subnet wants and sets its status. A *netapi.Refusal says that
// the spec is not accepted; what was programmed before then stays.
func (r *reconciler) program(ctx context.Context, cfg netapi.Config, subnet *netv1.Subnet) (ctrl.Result, error) {
	wait := ctrl.Result{RequeueAfter: retry}
	network, err := r.network(ctx, subnet)
	if err != nil {
		return ctrl.Result{}, err
	}
	name := netapi.OVNName(subnet, subnet.Status.OVNName, netv1.RecordName)
	if route.Reserved(name) {
		return ctrl.Result{}, &netapi.Refusal{Reason: netv1.ReasonNotPermitted, Message: "Subnet cannot own handoff switch " + name}
	}
	existing, err := r.record(ctx, name)
	if err != nil {
		return ctrl.Result{}, err
	}
	if network.Status.OVNName == "" {
		netapi.Accept(&subnet.Status.Status, subnet.Generation)
		netapi.NotReady(&subnet.Status.Status, subnet.Generation, netv1.ReasonPending, "the Network has no router yet")
		return wait, nil
	}

	prefixes := ranges(subnet)
	addresses := gateways(subnet, prefixes)
	excluded, err := excludeIPs(subnet.Spec.ExcludeIPs, prefixes, addresses)
	if err != nil {
		return ctrl.Result{}, &netapi.Refusal{Reason: netv1.ReasonInvalid, Message: err.Error()}
	}
	desired := desiredRecord(subnet, cfg, name, network.Status.OVNName, prefixes, addresses, excluded)
	taken, err := r.defaultOf(ctx, subnet)
	if err != nil {
		return ctrl.Result{}, err
	}
	unbound := bind(desired, existing, subnet.Namespace, subnet.Spec.Default && taken == "")
	if err := r.libs.configureIPv6(&desired.Spec); err != nil && !errors.Is(err, netapi.ErrNotBuilt) {
		return ctrl.Result{}, err
	}
	if existing != nil {
		keepDHCPOptions(&existing.Spec, &desired.Spec, subnet.Annotations[netv1.AnnotationRecordName] == name)
	}
	if existing != nil && foreignRecord(existing, subnet) {
		return ctrl.Result{}, &netapi.Refusal{Reason: netv1.ReasonConflict, Message: fmt.Sprintf("the record %s belongs to another object", name)}
	}
	// A record without an owner is what runs: it is taken over only when nothing of it changes.
	if existing != nil && existing.Labels[netv1.LabelOwnerUID] == "" {
		if fields := adoptionChanges(existing, desired); len(fields) != 0 {
			return ctrl.Result{}, &netapi.Refusal{Reason: netv1.ReasonConflict, Message: fmt.Sprintf("taking over the record %s would change %s", name, strings.Join(fields, ", "))}
		}
	}
	if err := r.checkRanges(ctx, cfg, subnet, network, existing != nil && sameSwitch(existing, desired)); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.checkZones(ctx, subnet); err != nil {
		return ctrl.Result{}, err
	}

	attach, err := r.attachmentsInstalled()
	if err != nil {
		return ctrl.Result{}, err
	}
	// A record with a provider of its own has its attachment elsewhere.
	if existing != nil && !slices.Contains([]string{"", util.OvnProvider, providerOf(subnet)}, existing.Spec.Provider) {
		attach = false
	}
	var nad string
	if attach {
		found, err := r.attachment(ctx, subnet)
		if err != nil {
			return ctrl.Result{}, err
		}
		if found != nil {
			if foreignAttachment(found, subnet) {
				return ctrl.Result{}, &netapi.Refusal{Reason: netv1.ReasonConflict, Message: fmt.Sprintf("the NetworkAttachmentDefinition %s belongs to another owner", subnet.Name)}
			}
			nad = found.Spec.Config
		}
		desired.Spec.Provider = providerOf(subnet)
	}

	netapi.Accept(&subnet.Status.Status, subnet.Generation)
	owner := ownerOf(subnet)
	if cfg.DryRun {
		changes, err := pending(existing, desired)
		if err != nil {
			return ctrl.Result{}, err
		}
		if unbound {
			changes = append(changes, "namespaces")
		}
		if attach && nad != attachmentConfig(subnet) {
			changes = append(changes, "NetworkAttachmentDefinition")
		}
		if len(changes) != 0 {
			message := fmt.Sprintf("dry run: would write record %s: %s", name, strings.Join(changes, ", "))
			klog.Infof("subnet %s/%s: %s", subnet.Namespace, subnet.Name, message)
			netapi.NotReady(&subnet.Status.Status, subnet.Generation, netv1.ReasonNotProgrammed, message)
			return wait, nil
		}
	} else {
		fields := optionalFields
		if unbound {
			fields = append(slices.Clone(fields), "namespaces")
		}
		if err := r.applyRecord(ctx, owner, desired, fields); err != nil {
			return ctrl.Result{}, err
		}
		if attach {
			if err := r.applyAttachment(ctx, owner, subnet); err != nil {
				return ctrl.Result{}, err
			}
		}
	}
	subnet.Status.OVNName = name
	subnet.Status.Attachment = ""
	if attach {
		subnet.Status.Attachment = subnet.Name
	}

	record, err := r.record(ctx, name)
	if err != nil {
		return ctrl.Result{}, err
	}
	if record == nil {
		netapi.NotReady(&subnet.Status.Status, subnet.Generation, netv1.ReasonPending, "the record is not there yet")
		return wait, nil
	}
	subnet.Status.Addresses = usage(record, prefixes)

	exists, err := r.deps.NB.LogicalSwitchExists(name)
	if err != nil {
		return ctrl.Result{}, err
	}
	if exists && !cfg.DryRun {
		if err := r.isolate(subnet, owner, name, addresses); err != nil {
			if !errors.Is(err, netapi.ErrNotBuilt) {
				return ctrl.Result{}, err
			}
			netapi.NotReady(&subnet.Status.Status, subnet.Generation, netv1.ReasonNotProgrammed, err.Error())
			return wait, nil
		}
	}
	if !exists || !record.Status.IsReady() {
		netapi.NotReady(&subnet.Status.Status, subnet.Generation, netv1.ReasonPending, recordMessage(record))
		return wait, nil
	}
	if subnet.Spec.Default && taken != "" {
		netapi.NotReady(&subnet.Status.Status, subnet.Generation, netv1.ReasonConflict, "the Subnet "+taken+" is the default of the namespace")
		return ctrl.Result{RequeueAfter: resync}, nil
	}
	netapi.Ready(&subnet.Status.Status, subnet.Generation)
	return ctrl.Result{RequeueAfter: resync}, nil
}

// defaultOf names the Subnet that is the default of the namespace before this one.
func (r *reconciler) defaultOf(ctx context.Context, subnet *netv1.Subnet) (string, error) {
	if !subnet.Spec.Default {
		return "", nil
	}
	list := &netv1.SubnetList{}
	if err := r.client.List(ctx, list, client.InNamespace(subnet.Namespace)); err != nil {
		return "", err
	}
	for i := range list.Items {
		other := &list.Items[i]
		if other.UID != subnet.UID && other.Spec.Default && other.DeletionTimestamp.IsZero() && netapi.Older(other, subnet) {
			return other.Name, nil
		}
	}
	return "", nil
}

// bind writes the binding of the default Subnet into desired, beside those of others.
// It says whether the record loses its last namespace, which an empty list does not say.
func bind(desired, existing *fabricv1.Subnet, namespace string, bound bool) (unbound bool) {
	var have []string
	marked := false
	if existing != nil {
		have, marked = existing.Spec.Namespaces, existing.Annotations[netapi.AnnotationDefaultBinding] == "true"
	}
	switch {
	case bound:
		desired.Spec.Namespaces = have
		if !slices.Contains(have, namespace) {
			desired.Spec.Namespaces = append(slices.Clone(have), namespace)
		}
	case marked:
		desired.Spec.Namespaces = slices.DeleteFunc(slices.Clone(have), func(v string) bool { return v == namespace })
	default:
		return false
	}
	desired.Annotations = map[string]string{netapi.AnnotationDefaultBinding: strconv.FormatBool(bound)}
	return len(desired.Spec.Namespaces) == 0 && len(have) != 0
}

func (r *reconciler) isolate(subnet *netv1.Subnet, owner netapi.Owner, name string, addresses []netip.Addr) error {
	if subnet.Spec.Isolated {
		exceptions := netv1.IsolationExceptions{}
		if subnet.Spec.IsolationExceptions != nil {
			exceptions = *subnet.Spec.IsolationExceptions
		}
		return r.libs.syncIsolation(r.deps.NB, owner, name, addresses, exceptions)
	}
	// Without the library there is nothing to remove.
	if err := r.libs.deleteIsolation(r.deps.NB, owner, name); !errors.Is(err, netapi.ErrNotBuilt) {
		return err
	}
	return nil
}

func (r *reconciler) network(ctx context.Context, subnet *netv1.Subnet) (*netv1.Network, error) {
	key := networkKey(subnet)
	network := &netv1.Network{}
	if err := r.client.Get(ctx, key, network); err != nil {
		if k8serrors.IsNotFound(err) {
			return nil, &netapi.Refusal{Reason: netv1.ReasonRefNotFound, Message: fmt.Sprintf("the Network %s does not exist", key)}
		}
		return nil, err
	}
	permitted, err := netapi.MayJoinNetwork(ctx, r.client, r.deps.Config(), network, subnet.Namespace)
	if err != nil {
		return nil, err
	}
	if !permitted {
		return nil, &netapi.Refusal{Reason: netv1.ReasonNotPermitted, Message: fmt.Sprintf("the Network %s does not allow the namespace %s", key, subnet.Namespace)}
	}
	return network, nil
}

// checkRanges refuses ranges outside of the Network, taken by another Subnet of it, or
// against the policy of the platform. A record that already has the ranges keeps them
// when only the policy changed.
func (r *reconciler) checkRanges(ctx context.Context, cfg netapi.Config, subnet *netv1.Subnet, network *netv1.Network, programmed bool) error {
	if cidr := outside(subnet, network); cidr != "" {
		return &netapi.Refusal{Reason: netv1.ReasonInvalid, Message: fmt.Sprintf("%s is not inside the cidrs of the Network", cidr)}
	}
	list := &netv1.SubnetList{}
	if err := r.client.List(ctx, list); err != nil {
		return err
	}
	var others []rangepolicy.Named
	for i := range list.Items {
		other := &list.Items[i]
		if other.UID == subnet.UID || networkKey(other) != networkKey(subnet) || !holds(other, subnet) {
			continue
		}
		for _, cidr := range parsePrefixes(other.Spec.CIDRs) {
			others = append(others, rangepolicy.Named{Name: other.Namespace + "/" + other.Name, CIDR: cidr})
		}
	}
	policy := rangepolicy.Policy{}
	if !programmed {
		foreign, err := netapi.ForeignRanges(ctx, r.client, cfg, subnet.Namespace)
		if err != nil {
			return err
		}
		policy = rangepolicy.ForNamespace(cfg, subnet.Namespace)
		policy.Reserved = append(policy.Reserved, foreign...)
	}
	for _, cidr := range parsePrefixes(subnet.Spec.CIDRs) {
		if refusal := r.libs.checkRange(cidr, policy, others); refusal != nil {
			return refusal
		}
	}
	return nil
}

func (r *reconciler) checkZones(ctx context.Context, subnet *netv1.Subnet) error {
	for _, ref := range subnet.Spec.DNSZoneRefs {
		err := r.client.Get(ctx, types.NamespacedName{Namespace: subnet.Namespace, Name: ref.Name}, &netv1.DNSZone{})
		if k8serrors.IsNotFound(err) {
			return &netapi.Refusal{Reason: netv1.ReasonRefNotFound, Message: fmt.Sprintf("the DNSZone %s does not exist", ref.Name)}
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func desiredRecord(subnet *netv1.Subnet, cfg netapi.Config, name, router string, prefixes []netip.Prefix, addresses []netip.Addr, excluded []string) *fabricv1.Subnet {
	cidrs := make([]string, len(prefixes))
	for i, p := range prefixes {
		cidrs[i] = p.String()
	}
	gateway := make([]string, len(addresses))
	for i, a := range addresses {
		gateway[i] = a.String()
	}
	dhcp := dhcpOf(subnet, cfg, prefixes)
	return &fabricv1.Subnet{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: fabricv1.SubnetSpec{
			Vpc:           router,
			CIDRBlock:     strings.Join(cidrs, ","),
			Gateway:       strings.Join(gateway, ","),
			ExcludeIps:    excluded,
			EnableDHCP:    dhcp.enabled,
			DHCPv4Options: dhcp.v4,
			DHCPv6Options: dhcp.v6,
			Mtu:           dhcp.mtu,
		},
	}
}

// foreignRecord says whether netapi.ApplyRecord would refuse the record.
func foreignRecord(record *fabricv1.Subnet, subnet *netv1.Subnet) bool {
	l := record.Labels
	return l[netv1.LabelOwnerUID] != "" &&
		(l[netv1.LabelOwnerKind] != kind || l[netv1.LabelOwnerNamespace] != subnet.Namespace || l[netv1.LabelOwnerName] != subnet.Name)
}

// adoptionChanges names what taking over the record would change on the running switch.
func adoptionChanges(existing, desired *fabricv1.Subnet) []string {
	have, want := existing.Spec, desired.Spec
	var out []string
	for _, field := range []struct {
		name    string
		changes bool
	}{
		{"vpc", have.Vpc != want.Vpc},
		{"cidrBlock", have.CIDRBlock != want.CIDRBlock},
		{"gateway", have.Gateway != want.Gateway},
		{"excludeIps", !covered(have.ExcludeIps, want.ExcludeIps)},
		{"enableDHCP", have.EnableDHCP != want.EnableDHCP},
		{"dhcpV4Options", have.DHCPv4Options != want.DHCPv4Options},
		{"dhcpV6Options", have.DHCPv6Options != want.DHCPv6Options},
		{"mtu", have.Mtu != want.Mtu},
	} {
		if field.changes {
			out = append(out, field.name)
		}
	}
	return out
}

func sameSwitch(existing, desired *fabricv1.Subnet) bool {
	return existing.Spec.Vpc == desired.Spec.Vpc && existing.Spec.CIDRBlock == desired.Spec.CIDRBlock
}

func (r *reconciler) record(ctx context.Context, name string) (*fabricv1.Subnet, error) {
	record := &fabricv1.Subnet{}
	if err := r.client.Get(ctx, types.NamespacedName{Name: name}, record); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	return record, nil
}

func specFields(record *fabricv1.Subnet) (map[string]any, error) {
	return runtime.DefaultUnstructuredConverter.ToUnstructured(&record.Spec)
}

// stale are the optional fields that the record has and the Subnet does not want.
func stale(existing, desired map[string]any) []string {
	var out []string
	for _, field := range optionalFields {
		if _, wanted := desired[field]; wanted {
			continue
		}
		if v, ok := existing[field]; ok && v != "" && v != false && v != int64(0) {
			out = append(out, field)
		}
	}
	return out
}

// pending names the fields of the record that a write would change.
func pending(existing, desired *fabricv1.Subnet) ([]string, error) {
	if existing == nil {
		return []string{"create"}, nil
	}
	have, err := specFields(existing)
	if err != nil {
		return nil, err
	}
	want, err := specFields(desired)
	if err != nil {
		return nil, err
	}
	empty, err := specFields(&fabricv1.Subnet{})
	if err != nil {
		return nil, err
	}
	out := stale(have, want)
	for field, value := range want {
		if !equality.Semantic.DeepEqual(value, empty[field]) && !equality.Semantic.DeepEqual(value, have[field]) {
			out = append(out, field)
		}
	}
	slices.Sort(out)
	return out, nil
}

func (r *reconciler) applyRecord(ctx context.Context, owner netapi.Owner, desired *fabricv1.Subnet, fields []string) error {
	err := netapi.ApplyRecordFields(ctx, r.client, owner, desired.DeepCopy(), fields...)
	if errors.Is(err, netapi.ErrRecordTaken) {
		return &netapi.Refusal{Reason: netv1.ReasonConflict, Message: err.Error()}
	}
	return err
}

func recordMessage(record *fabricv1.Subnet) string {
	for _, c := range record.Status.Conditions {
		if c.Status == corev1.ConditionFalse && c.Message != "" {
			return c.Message
		}
	}
	return "waiting for the switch of the record"
}

func count(values ...internal.BigInt) int64 {
	sum := new(big.Int)
	for i := range values {
		sum.Add(sum, &values[i].Int)
	}
	if !sum.IsInt64() {
		return math.MaxInt64
	}
	return sum.Int64()
}

func usage(record *fabricv1.Subnet, prefixes []netip.Prefix) []netv1.AddressUsage {
	s := record.Status
	out := make([]netv1.AddressUsage, 0, len(prefixes))
	for _, p := range prefixes {
		if p.Addr().Is4() {
			out = append(out, netv1.AddressUsage{Family: fabricv1.ProtocolIPv4, Total: count(s.V4UsingIPs, s.V4AvailableIPs), Used: count(s.V4UsingIPs)})
		} else {
			out = append(out, netv1.AddressUsage{Family: fabricv1.ProtocolIPv6, Total: count(s.V6UsingIPs, s.V6AvailableIPs), Used: count(s.V6UsingIPs)})
		}
	}
	return out
}

// users counts what has an address of the switch: the counters of the record come late,
// so the address records count too.
func (r *reconciler) users(ctx context.Context, record *fabricv1.Subnet) (int64, error) {
	ips := &fabricv1.IPList{}
	if err := r.client.List(ctx, ips); err != nil {
		return 0, err
	}
	var listed int64
	for _, ip := range ips.Items {
		if ip.Spec.Subnet == record.Name && !strings.HasPrefix(ip.Name, util.U2OInterconnName[0:20]) && !strings.HasPrefix(ip.Name, util.McastQuerierName[0:14]) {
			listed++
		}
	}
	used := max(count(record.Status.V4UsingIPs), count(record.Status.V6UsingIPs))
	// The engine counts its health check source once per family and releases it
	// only when the record is deleting. It never has a pod IP record of its own.
	if record.Annotations[util.HealthCheckSourceAnnotation] != "" {
		used--
	}
	return max(listed, used), nil
}

// claimers names the public objects that hold or show an address of the Subnet.
func (r *reconciler) claimers(ctx context.Context, cfg netapi.Config, subnet *netv1.Subnet) (string, error) {
	private := &netv1.PrivateIPList{}
	if err := r.client.List(ctx, private, client.InNamespace(subnet.Namespace)); err != nil {
		return "", err
	}
	allocations := &netv1.IPAllocationList{}
	if err := r.client.List(ctx, allocations); err != nil {
		return "", err
	}
	// An internal LoadBalancer has no IP record for the address of its frontend.
	balancers := &netv1.LoadBalancerList{}
	if err := r.client.List(ctx, balancers); err != nil {
		return "", err
	}
	var out []string
	for _, b := range balancers.Items {
		f := b.Spec.Frontend.Internal
		if f == nil || cmp.Or(f.SubnetRef.Namespace, b.Namespace) != subnet.Namespace || f.SubnetRef.Name != subnet.Name {
			continue
		}
		// Only platform namespaces can claim across namespaces. A claim in
		// status survives a later loss of that permission until release.
		if b.Namespace != subnet.Namespace && b.Status.Address == "" && !slices.Contains(cfg.PlatformNamespaces, b.Namespace) {
			continue
		}
		out = append(out, "LoadBalancer "+b.Namespace+"/"+b.Name)
	}
	for _, p := range private.Items {
		if p.Spec.SubnetRef.Name == subnet.Name {
			out = append(out, "PrivateIP "+p.Namespace+"/"+p.Name)
		}
	}
	for _, a := range allocations.Items {
		if cmp.Or(a.Spec.SubnetRef.Namespace, a.Namespace) == subnet.Namespace && a.Spec.SubnetRef.Name == subnet.Name {
			out = append(out, "IPAllocation "+a.Namespace+"/"+a.Name)
		}
	}
	slices.Sort(out)
	return strings.Join(out[:min(len(out), 5)], ", "), nil
}

func (r *reconciler) finalize(ctx context.Context, cfg netapi.Config, subnet *netv1.Subnet) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(subnet, netv1.Finalizer) {
		return ctrl.Result{}, nil
	}
	if cfg.DryRun {
		return ctrl.Result{RequeueAfter: retry}, nil
	}
	owner := ownerOf(subnet)
	name := netapi.OVNName(subnet, subnet.Status.OVNName, netv1.RecordName)
	record, err := r.record(ctx, name)
	if err != nil {
		return ctrl.Result{}, err
	}
	owned := record != nil && record.Labels[netv1.LabelOwnerUID] == string(subnet.UID)
	if owned && record.DeletionTimestamp.IsZero() {
		users, err := r.users(ctx, record)
		if err != nil {
			return ctrl.Result{}, err
		}
		// Their claims are released against the pool of the record.
		claimers, err := r.claimers(ctx, cfg, subnet)
		if err != nil {
			return ctrl.Result{}, err
		}
		var message string
		switch {
		case users != 0:
			message = fmt.Sprintf("%d addresses are in use; delete the pods of the Subnet", users)
		case claimers != "":
			message = claimers + " still use the Subnet"
		}
		if message != "" {
			before := subnet.DeepCopy()
			netapi.NotReady(&subnet.Status.Status, subnet.Generation, netv1.ReasonInUse, message)
			return ctrl.Result{RequeueAfter: retry}, netapi.Publish(ctx, r.client, subnet, before)
		}
	}
	if err := r.deleteAttachment(ctx, owner, subnet); err != nil {
		return ctrl.Result{}, err
	}
	if owned {
		if err := r.libs.deleteIsolation(r.deps.NB, owner, name); err != nil && !errors.Is(err, netapi.ErrNotBuilt) {
			return ctrl.Result{}, err
		}
		if err := netapi.DeleteRecord(ctx, r.client, owner, record); err != nil {
			return ctrl.Result{}, err
		}
		// The engine keeps the record until it has removed the switch.
		if left, err := r.record(ctx, name); err != nil || left != nil {
			return ctrl.Result{RequeueAfter: retry}, err
		}
	}
	before := subnet.DeepCopy()
	controllerutil.RemoveFinalizer(subnet, netv1.Finalizer)
	return ctrl.Result{}, client.IgnoreNotFound(r.client.Patch(ctx, subnet, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})))
}
