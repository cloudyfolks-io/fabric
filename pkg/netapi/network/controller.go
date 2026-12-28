package network

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"slices"
	"strings"
	"time"

	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/feature/alloc"
	"github.com/cloudyfolks-io/fabric/pkg/feature/rangepolicy"
	"github.com/cloudyfolks-io/fabric/pkg/handoff/route"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

const (
	pendingRequeue = 5 * time.Second
	// What a refusal waits for has no watch, and tenants can make many refused objects.
	refusedRequeue = time.Minute
	// The configuration has no watch, so a dry run looks again by itself.
	dryRunRequeue     = time.Minute
	remainingShown    = 3
	recordKindNetwork = "Network"
)

type reconciler struct {
	client client.Client
	// live reads past the cache: a VRF id or a record name is given once.
	live client.Reader
	deps *netapi.Deps

	vrf        func(low, high uint32, used map[uint32]bool) (uint32, error)
	checkRange func(netip.Prefix, rangepolicy.Policy, []rangepolicy.Named) *netapi.Refusal
}

func newReconciler(c client.Client, live client.Reader, d *netapi.Deps) *reconciler {
	return &reconciler{client: c, live: live, deps: d, vrf: alloc.VRF, checkRange: rangepolicy.Check}
}

// problem is a condition reason with its message.
type problem = netapi.Refusal

func (r *reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	network := &netv1.Network{}
	if err := r.client.Get(ctx, req.NamespacedName, network); err != nil {
		if k8serrors.IsNotFound(err) && req.NamespacedName == netapi.ClusterNetwork {
			return r.createClusterNetwork(ctx)
		}
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if req.NamespacedName == netapi.ClusterNetwork {
		return r.clusterNetwork(ctx, network)
	}
	cfg := r.deps.Config()
	if !network.DeletionTimestamp.IsZero() {
		return r.finalize(ctx, network, cfg)
	}
	if !cfg.DryRun && !controllerutil.ContainsFinalizer(network, netv1.Finalizer) {
		before := network.DeepCopy()
		controllerutil.AddFinalizer(network, netv1.Finalizer)
		if err := r.client.Patch(ctx, network, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
			return ctrl.Result{}, err
		}
	}
	before := network.DeepCopy()
	status := &network.Status.Status
	generation := network.Generation
	refuse := func(reason, message string) (ctrl.Result, error) {
		netapi.Refuse(status, generation, reason, message)
		return ctrl.Result{RequeueAfter: refusedRequeue}, netapi.Publish(ctx, r.client, network, before)
	}

	name := netapi.OVNName(network, network.Status.OVNName, netv1.NetworkRecordName)
	if name != "" && name == os.Getenv("FABRIC_HANDOFF_EDGE_ROUTER") {
		return refuse(netv1.ReasonConflict, "router name is reserved for gateway handoff")
	}
	if name == util.DefaultVpc {
		return refuse(netv1.ReasonConflict, name+" is the router of the cluster")
	}
	holder, err := r.holder(ctx, network, name)
	if err != nil {
		return ctrl.Result{}, err
	}
	if holder != "" {
		return refuse(netv1.ReasonConflict, fmt.Sprintf("the Network %s holds the router %s", holder, name))
	}
	record := &fabricv1.Vpc{}
	exists := true
	if err := r.live.Get(ctx, types.NamespacedName{Name: name}, record); err != nil {
		if client.IgnoreNotFound(err) != nil {
			return ctrl.Result{}, err
		}
		exists = false
	}
	if exists && takenByOther(record, network) {
		return refuse(netv1.ReasonConflict, fmt.Sprintf("the Vpc record %s belongs to another object", name))
	}

	// A live router keeps working when a range becomes reserved.
	var existing []netip.Prefix
	if exists && len(cfg.RetainedSubnetCIDRs) != 0 && network.Annotations[netv1.AnnotationRecordName] == name &&
		slices.ContainsFunc(network.Spec.CIDRs, func(cidr string) bool { return slices.Contains(cfg.RetainedSubnetCIDRs, cidr) }) {
		if existing, err = r.switchRanges(ctx, name); err != nil {
			return ctrl.Result{}, err
		}
	}
	breach := r.rangeBreach(network, cfg, existing)
	if breach == nil {
		if breach, err = r.foreignBreach(ctx, network, name, exists, cfg); err != nil {
			return ctrl.Result{}, err
		}
	}
	if breach != nil && !exists {
		return refuse(breach.Reason, breach.Message)
	}

	// A contributor names rows after the router, which a new status does not hold yet.
	named := network.DeepCopy()
	named.Status.OVNName = name
	if breach != nil {
		// Keep the router working, without giving a refused range to any
		// contributor or counting it as a source of a dedicated gateway.
		named.Spec.CIDRs = slices.Clone(network.Status.AcceptedCIDRs)
	}
	parts, err := r.contributions(ctx, named)
	if err != nil {
		return ctrl.Result{}, err
	}
	external, err := r.external(ctx, named, name, cfg)
	if err != nil {
		return ctrl.Result{}, err
	}
	target, handoff := route.For(name)
	switches, transit, err := r.switches(ctx, target.Transit)
	if err != nil {
		return ctrl.Result{}, err
	}
	spec, forwardRefusal, err := r.staticRoutes(ctx, network, record.Spec.StaticRoutes)
	if err != nil {
		return ctrl.Result{}, err
	}
	in := routerInput{
		spec: spec, current: record.Spec, wanted: external.wanted,
		detach: external.detach, switches: switches, parts: parts,
	}
	if handoff {
		in.handoff(target, transit, &external)
	}
	usesBGP := slices.ContainsFunc(in.wanted, func(c carrier) bool { return c.bgp })
	in.vrf, err = r.vrfID(ctx, network, record, cfg, usesBGP)
	if refusal, ok := errors.AsType[*problem](err); ok {
		return refuse(refusal.Reason, refusal.Message)
	}
	if err != nil {
		return ctrl.Result{}, err
	}
	wanted := planRouter(in)
	if !handoff && slices.ContainsFunc(wanted.ExtraExternalSubnets, route.Reserved) {
		return refuse(netv1.ReasonConflict, "a reserved handoff switch cannot be attached to this router")
	}

	network.Status.OVNName = name
	// A dry run pins no new VRF id.
	if !cfg.DryRun || in.vrf == recordedVRF(record) {
		network.Status.VRFID = int32(in.vrf) // #nosec G115 -- the range ends at 9999
	}
	network.Status.Egress = egressMode(network.Spec, in.parts)
	network.Status.DedicatedSources = external.dedicated
	if network.Status.Subnets, err = r.subnets(ctx, network); err != nil {
		return ctrl.Result{}, err
	}
	switch {
	case breach != nil:
		netapi.Refuse(status, generation, breach.Reason, breach.Message)
	case external.invalid != nil:
		netapi.Refuse(status, generation, external.invalid.Reason, external.invalid.Message)
	case forwardRefusal != nil:
		netapi.Refuse(status, generation, forwardRefusal.Reason, forwardRefusal.Message)
	default:
		netapi.Accept(status, generation)
	}

	// A refusal already says why the object is not Ready.
	accepted := meta.IsStatusConditionTrue(status.Conditions, netv1.ConditionAccepted)
	result := ctrl.Result{}
	if cfg.DryRun {
		result.RequeueAfter = dryRunRequeue
		message := "dry run: the Vpc record needs no change"
		if changed := changedFields(record.Spec, wanted); !exists {
			message = "dry run: the Vpc record " + name + " would be created"
		} else if len(changed) != 0 {
			message = "dry run: the Vpc record would change in " + strings.Join(changed, ", ")
		}
		klog.Infof("network %s: %s", req, message)
		if accepted {
			netapi.NotReady(status, generation, netv1.ReasonNotProgrammed, message)
		}
	} else {
		applied, err := r.apply(ctx, network, name, wanted)
		if errors.Is(err, netapi.ErrRecordTaken) {
			network.Status = before.DeepCopy().Status
			return refuse(netv1.ReasonConflict, err.Error())
		}
		if err != nil {
			return ctrl.Result{}, err
		}
		if breach == nil {
			network.Status.AcceptedCIDRs = slices.Clone(network.Spec.CIDRs)
		}
		missing, err := r.observe(ctx, network, applied)
		if err != nil {
			return ctrl.Result{}, err
		}
		if handoff {
			// A transit Subnet can change without an ExternalNetwork event.
			result.RequeueAfter = refusedRequeue
			if len(in.wanted) != 0 {
				if err := netapi.HandoffReady(r.deps.NB, name, target); err != nil {
					missing = err.Error()
				}
			}
		}
		if pending := external.pending; pending != nil {
			missing = pending.Message
		}
		switch {
		case missing != "" && accepted:
			result.RequeueAfter = pendingRequeue
			netapi.NotReady(status, generation, netv1.ReasonPending, missing)
		case missing != "":
			result.RequeueAfter = refusedRequeue
		case accepted:
			netapi.Ready(status, generation)
		}
	}
	return result, netapi.Publish(ctx, r.client, network, before)
}

func takenByOther(record *fabricv1.Vpc, network *netv1.Network) bool {
	labels := record.Labels
	return labels[netv1.LabelOwnerUID] != "" && (labels[netv1.LabelOwnerKind] != recordKindNetwork ||
		labels[netv1.LabelOwnerNamespace] != network.Namespace || labels[netv1.LabelOwnerName] != network.Name)
}

func ownerOf(network *netv1.Network) netapi.Owner {
	return netapi.Owner{Kind: recordKindNetwork, Namespace: network.Namespace, Name: network.Name, UID: network.UID}
}

// holder names another Network that has the router of this name before this one: the one
// with it in its status, else the older one.
func (r *reconciler) holder(ctx context.Context, network *netv1.Network, name string) (string, error) {
	mine := network.Status.OVNName == name
	// Only a first claim of a name has to see what the cache may not hold yet.
	reader := r.live
	if mine {
		reader = r.client
	}
	var all netv1.NetworkList
	if err := reader.List(ctx, &all); err != nil {
		return "", err
	}
	for i := range all.Items {
		other := &all.Items[i]
		if other.UID == network.UID || netapi.OVNName(other, other.Status.OVNName, netv1.NetworkRecordName) != name {
			continue
		}
		theirs := other.Status.OVNName == name
		if theirs && !mine || theirs == mine && netapi.Older(other, network) {
			return other.Namespace + "/" + other.Name, nil
		}
	}
	return "", nil
}

func (r *reconciler) rangeBreach(network *netv1.Network, cfg netapi.Config, live []netip.Prefix) *problem {
	policy := rangepolicy.ForNamespace(cfg, network.Namespace)
	for _, cidr := range network.Spec.CIDRs {
		prefix, err := netip.ParsePrefix(cidr)
		if err != nil {
			return &problem{Reason: netv1.ReasonInvalid, Message: cidr + " is not a CIDR"}
		}
		if refusal := r.checkRange(prefix, policy, nil); refusal != nil && !rangepolicy.MayRetain(cfg, prefix, live) {
			return refusal
		}
	}
	return nil
}

// foreignBreach refuses a range outside of the overlay. A range that the router already
// has Subnets in stays, as after the migration.
func (r *reconciler) foreignBreach(ctx context.Context, network *netv1.Network, router string, exists bool, cfg netapi.Config) (*problem, error) {
	foreign, err := netapi.ForeignRanges(ctx, r.client, cfg, network.Namespace)
	if err != nil || len(foreign) == 0 {
		return nil, err
	}
	var live []netip.Prefix
	if exists {
		if live, err = r.switchRanges(ctx, router); err != nil {
			return nil, err
		}
	}
	for _, cidr := range network.Spec.CIDRs {
		prefix, err := netip.ParsePrefix(cidr)
		if err != nil || slices.ContainsFunc(live, prefix.Overlaps) {
			continue
		}
		if refusal := r.checkRange(prefix, rangepolicy.Policy{Reserved: foreign}, nil); refusal != nil {
			return refusal, nil
		}
	}
	return nil, nil
}

// switchRanges are the ranges of the Subnet records on the router.
func (r *reconciler) switchRanges(ctx context.Context, router string) ([]netip.Prefix, error) {
	var list fabricv1.SubnetList
	if err := r.client.List(ctx, &list); err != nil {
		return nil, err
	}
	var out []netip.Prefix
	for _, s := range list.Items {
		if s.Spec.Vpc != router {
			continue
		}
		for cidr := range strings.SplitSeq(s.Spec.CIDRBlock, ",") {
			if prefix, err := netip.ParsePrefix(cidr); err == nil {
				out = append(out, prefix)
			}
		}
	}
	return out, nil
}

func (r *reconciler) contributions(ctx context.Context, network *netv1.Network) ([]netapi.RouterParts, error) {
	var parts []netapi.RouterParts
	for _, c := range netapi.Contributions() {
		// A record that misses a part would lose its rows, so nothing is written then.
		part, err := c.Parts(ctx, r.client, network)
		if err != nil {
			return nil, fmt.Errorf("contributor %s: %w", c.Name, err)
		}
		parts = append(parts, part)
	}
	return parts, nil
}

type externalPlan struct {
	wanted    []carrier
	detach    map[string]bool
	dedicated []string
	invalid   *problem // of externalNetworkRefs
	pending   *problem // an ExternalNetwork that is not programmed yet
}

func (r *reconciler) external(ctx context.Context, network *netv1.Network, record string, cfg netapi.Config) (externalPlan, error) {
	var list netv1.ExternalNetworkList
	if err := r.client.List(ctx, &list); err != nil {
		return externalPlan{}, err
	}
	byName := map[string]*netv1.ExternalNetwork{}
	var fallback *netv1.ExternalNetwork
	for i := range list.Items {
		n := &list.Items[i]
		byName[n.Name] = n
		if n.Spec.Default && addressPurpose(n) && (fallback == nil || netapi.Older(n, fallback)) {
			fallback = n
		}
	}
	reader := needReader{Reader: r.client, network: network, record: record, platform: cfg.PlatformNamespaces}
	if fallback != nil {
		reader.fallback = fallback.Name
	}
	used, err := reader.needsOf(ctx)
	if err != nil {
		return externalPlan{}, err
	}
	out := externalPlan{dedicated: used.dedicated}

	_, handoff := route.For(record)
	refs := len(network.Spec.ExternalNetworkRefs) != 0
	names := used.externalNetworks
	if refs {
		names = nil
		for _, ref := range network.Spec.ExternalNetworkRefs {
			names = append(names, ref.Name)
		}
	}
	for _, name := range names {
		c, refusal, err := r.carrier(ctx, network, byName, name)
		if err != nil {
			return externalPlan{}, err
		}
		switch {
		case refusal == nil:
			out.wanted = append(out.wanted, c)
		case refusal.Reason == netv1.ReasonPending:
			out.pending = refusal
		case refs || handoff:
			out.invalid = refusal
		}
	}
	// Nothing is detached while a carrier is unknown: it may be an attached one.
	if refs && out.pending == nil && out.invalid == nil {
		out.detach = map[string]bool{}
		for i := range list.Items {
			n := &list.Items[i]
			// externalNetworkRefs names networks for addresses, never a transit network.
			if addressPurpose(n) && n.Status.OVNName != "" &&
				!slices.ContainsFunc(out.wanted, func(c carrier) bool { return c.record == n.Status.OVNName }) {
				out.detach[n.Status.OVNName] = true
			}
		}
	}
	return out, nil
}

func addressPurpose(n *netv1.ExternalNetwork) bool {
	return n.Spec.Purpose == "" || n.Spec.Purpose == netv1.PurposeAddresses
}

func (r *reconciler) carrier(ctx context.Context, network *netv1.Network, byName map[string]*netv1.ExternalNetwork, name string) (carrier, *problem, error) {
	n := byName[name]
	if n == nil {
		return carrier{}, &problem{Reason: netv1.ReasonRefNotFound, Message: "there is no ExternalNetwork " + name}, nil
	}
	if !addressPurpose(n) {
		return carrier{}, &problem{Reason: netv1.ReasonInvalid, Message: fmt.Sprintf("the ExternalNetwork %s has the purpose %s", name, n.Spec.Purpose)}, nil
	}
	permitted, err := netapi.Permitted(ctx, r.client, "", n.Spec.AllowedNamespaces, network.Namespace)
	if err != nil {
		return carrier{}, nil, err
	}
	if !permitted {
		return carrier{}, &problem{Reason: netv1.ReasonNotPermitted, Message: fmt.Sprintf("the ExternalNetwork %s does not allow the namespace %s", name, network.Namespace)}, nil
	}
	port, bgp := n, n.Spec.Announce == netv1.AnnounceBGP
	if bgp && n.Spec.BGPTransitRef != nil {
		if port = byName[n.Spec.BGPTransitRef.Name]; port == nil {
			return carrier{}, &problem{Reason: netv1.ReasonPending, Message: "there is no transit ExternalNetwork " + n.Spec.BGPTransitRef.Name}, nil
		}
	}
	if port.Status.OVNName == "" {
		return carrier{}, &problem{Reason: netv1.ReasonPending, Message: fmt.Sprintf("the ExternalNetwork %s is not programmed yet", port.Name)}, nil
	}
	if route.Reserved(port.Status.OVNName) {
		return carrier{}, &problem{Reason: netv1.ReasonNotPermitted, Message: "the switch " + port.Status.OVNName + " is reserved for gateway handoff"}, nil
	}
	if target, selected := route.For(network.Status.OVNName); selected && !netapi.HandoffPool(target, n, port) {
		return carrier{}, &problem{Reason: netv1.ReasonConflict, Message: "the pool " + n.Name + " does not use the authorized BGP transit"}, nil
	}
	return carrier{record: port.Status.OVNName, gateways: port.Spec.Gateways, bgp: bgp}, nil, nil
}

// switches are the ranges of the Subnet records.
func (r *reconciler) switches(ctx context.Context, transit string) (map[string]string, *fabricv1.Subnet, error) {
	var list fabricv1.SubnetList
	if err := r.client.List(ctx, &list); err != nil {
		return nil, nil, err
	}
	var handoff *fabricv1.Subnet
	out := make(map[string]string, len(list.Items))
	for i := range list.Items {
		s := &list.Items[i]
		out[s.Name] = s.Spec.CIDRBlock
		if s.Name == transit {
			handoff = s
		}
	}
	return out, handoff, nil
}

// vrfID returns the VRF of the router, or 0 when it needs none. A value in the status
// never changes, and the record of an adopted router brings its own.
func (r *reconciler) vrfID(ctx context.Context, network *netv1.Network, record *fabricv1.Vpc, cfg netapi.Config, bgp bool) (uint32, error) {
	held := uint32(network.Status.VRFID) // #nosec G115 -- never negative
	id := held
	if id == 0 {
		id = recordedVRF(record)
	}
	if !bgp {
		return id, nil
	}

	used := map[uint32]bool{}
	for _, reserved := range cfg.ReservedVRFs {
		used[reserved] = true
	}
	// Only a new id has to see what the cache may not hold yet.
	reader := r.live
	if held != 0 {
		reader = r.client
	}
	var networks netv1.NetworkList
	var records fabricv1.VpcList
	if err := errors.Join(reader.List(ctx, &networks), reader.List(ctx, &records)); err != nil {
		return 0, err
	}
	for i := range networks.Items {
		other := &networks.Items[i]
		if other.UID == network.UID || other.Status.VRFID == 0 {
			continue
		}
		taken := uint32(other.Status.VRFID) // #nosec G115 -- never negative
		used[taken] = true
		if taken == id && (held == 0 || netapi.Older(other, network)) {
			return 0, &problem{Reason: netv1.ReasonConflict, Message: fmt.Sprintf("the Network %s/%s holds the VRF id %d", other.Namespace, other.Name, id)}
		}
	}
	for _, other := range records.Items {
		if dr := other.Spec.DynamicRouting; other.Name != record.Name && dr.IsEnabled() {
			used[dr.VrfID] = true
		}
	}
	if id != 0 {
		return id, nil
	}
	var speakers netv1.BGPConfigurationList
	if err := reader.List(ctx, &speakers); err != nil {
		return 0, err
	}
	for _, speaker := range speakers.Items {
		for _, table := range speaker.Spec.RedistributeTables {
			used[uint32(table)] = true // #nosec G115 -- the CRD bounds it
		}
	}
	return r.vrf(cfg.VRFFirst, cfg.VRFLast, used)
}

func recordedVRF(record *fabricv1.Vpc) uint32 {
	if dr := record.Spec.DynamicRouting; dr.IsEnabled() {
		return dr.VrfID
	}
	return 0
}

func (r *reconciler) apply(ctx context.Context, network *netv1.Network, name string, wanted fabricv1.VpcSpec) (*fabricv1.Vpc, error) {
	record := &fabricv1.Vpc{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: *wanted.DeepCopy()}
	owned := make([]string, len(ownedFields))
	for i, f := range ownedFields {
		owned[i] = f.name
	}
	// The namespaces, the default subnet and the BFD port of the record are not of the Network.
	if err := netapi.ApplyRecordFields(ctx, r.client, ownerOf(network), record, owned...); err != nil {
		return nil, err
	}
	applied := &fabricv1.Vpc{}
	return applied, r.live.Get(ctx, types.NamespacedName{Name: name}, applied)
}

// observe reads the router ports and says what the engine has not done yet.
func (r *reconciler) observe(ctx context.Context, network *netv1.Network, record *fabricv1.Vpc) (string, error) {
	var list netv1.ExternalNetworkList
	if err := r.client.List(ctx, &list); err != nil {
		return "", err
	}
	subnets := record.Spec.ExtraExternalSubnets
	if record.Spec.EnableExternal && len(subnets) == 0 {
		subnets = []string{engineExternalSubnet}
	}
	missing := ""
	var addresses []netv1.ExternalAddress
	for _, subnet := range subnets {
		externalNetwork := subnet
		if i := slices.IndexFunc(list.Items, func(n netv1.ExternalNetwork) bool { return n.Status.OVNName == subnet }); i >= 0 {
			externalNetwork = list.Items[i].Name
		}
		values, mac, err := r.externalPort(record, subnet)
		if err != nil {
			return "", err
		}
		if len(values) == 0 {
			missing = "waiting for the router port on " + externalNetwork
			continue
		}
		for _, value := range values {
			address, _, _ := strings.Cut(value, "/")
			addresses = append(addresses, netv1.ExternalAddress{ExternalNetwork: externalNetwork, Address: address, MAC: mac})
		}
	}
	network.Status.ExternalAddresses = addresses
	if !record.Status.Standby {
		return "waiting for Fabric to program the router", nil
	}
	return missing, nil
}

// externalPort is the addresses and the MAC of the router on an external switch: those
// that the engine recorded in the Vpc, else those of a port that it has not recorded yet.
func (r *reconciler) externalPort(record *fabricv1.Vpc, subnet string) ([]string, string, error) {
	for _, port := range record.Status.ExternalPorts {
		if port.Subnet == subnet {
			return splitList(port.IP), port.MAC, nil
		}
	}
	port, err := r.deps.NB.GetLogicalRouterPort(record.Name+"-"+subnet, true)
	if err != nil || port == nil {
		return nil, "", err
	}
	return port.Networks, port.MAC, nil
}

func networkOf(s *netv1.Subnet) types.NamespacedName {
	namespace := s.Spec.NetworkRef.Namespace
	if namespace == "" {
		namespace = s.Namespace
	}
	return types.NamespacedName{Namespace: namespace, Name: s.Spec.NetworkRef.Name}
}

// staticRoutes is the spec without the routes to a next hop whose Subnet is shared. A
// route that the record already has stays: a live router keeps working.
func (r *reconciler) staticRoutes(ctx context.Context, network *netv1.Network, current []*fabricv1.StaticRoute) (netv1.NetworkSpec, *problem, error) {
	spec := network.Spec
	if len(spec.StaticRoutes) == 0 {
		return spec, nil, nil
	}
	subnets, err := r.permittedSubnets(ctx, network)
	if err != nil {
		return spec, nil, err
	}
	var refusal *problem
	var routes []netv1.StaticRoute
	for _, route := range spec.StaticRoutes {
		i := slices.IndexFunc(subnets, func(s netv1.Subnet) bool { return inside(route.NextHop, strings.Join(s.Spec.CIDRs, ",")) })
		if i >= 0 && !netapi.MayForward(network.Namespace, &subnets[i]) {
			if refusal == nil {
				refusal = &problem{Reason: netv1.ReasonNotPermitted, Message: fmt.Sprintf(
					"static route %s: its next hop is in the Subnet %s/%s, which is not of this namespace alone",
					route.CIDR, subnets[i].Namespace, subnets[i].Name,
				)}
			}
			if !slices.ContainsFunc(current, func(c *fabricv1.StaticRoute) bool { return c.CIDR == route.CIDR && c.NextHopIP == route.NextHop }) {
				continue
			}
		}
		routes = append(routes, route)
	}
	spec.StaticRoutes = routes
	return spec, refusal, nil
}

// permittedSubnets are the Subnets that name the Network and may be in it.
func (r *reconciler) permittedSubnets(ctx context.Context, network *netv1.Network) ([]netv1.Subnet, error) {
	var list netv1.SubnetList
	if err := r.client.List(ctx, &list); err != nil {
		return nil, err
	}
	var out []netv1.Subnet
	for _, s := range list.Items {
		if networkOf(&s) != client.ObjectKeyFromObject(network) {
			continue
		}
		permitted, err := netapi.MayJoinNetwork(ctx, r.client, r.deps.Config(), network, s.Namespace)
		if err != nil {
			return nil, err
		}
		if permitted {
			out = append(out, s)
		}
	}
	slices.SortFunc(out, func(a, b netv1.Subnet) int {
		return strings.Compare(a.Namespace+"/"+a.Name, b.Namespace+"/"+b.Name)
	})
	return out, nil
}

func (r *reconciler) subnets(ctx context.Context, network *netv1.Network) ([]netv1.NetworkSubnet, error) {
	subnets, err := r.permittedSubnets(ctx, network)
	if err != nil {
		return nil, err
	}
	var out []netv1.NetworkSubnet
	for _, s := range subnets {
		if meta.IsStatusConditionFalse(s.Status.Conditions, netv1.ConditionAccepted) {
			continue
		}
		for _, cidr := range s.Spec.CIDRs {
			out = append(out, netv1.NetworkSubnet{Namespace: s.Namespace, Name: s.Name, CIDR: cidr})
		}
	}
	return out, nil
}

// finalize removes the record once no Subnet uses the router.
func (r *reconciler) finalize(ctx context.Context, network *netv1.Network, cfg netapi.Config) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(network, netv1.Finalizer) {
		return ctrl.Result{}, nil
	}
	before := network.DeepCopy()
	wait := func(message string) (ctrl.Result, error) {
		netapi.NotReady(&network.Status.Status, network.Generation, netv1.ReasonInUse, message)
		return ctrl.Result{RequeueAfter: pendingRequeue}, netapi.Publish(ctx, r.client, network, before)
	}
	subnets, err := r.permittedSubnets(ctx, network)
	if err != nil {
		return ctrl.Result{}, err
	}
	if len(subnets) != 0 {
		var names []string
		for _, s := range subnets[:min(len(subnets), remainingShown)] {
			names = append(names, s.Namespace+"/"+s.Name)
		}
		return wait(fmt.Sprintf("%d subnets remain: %s", len(subnets), strings.Join(names, ", ")))
	}
	// The shared services attachment has a port on the router.
	if controllerutil.ContainsFinalizer(network, netv1.FinalizerSharedServices) {
		return wait("waiting for the shared services attachment to be removed")
	}
	if cfg.DryRun {
		return wait("dry run: the Vpc record stays")
	}
	name := netapi.OVNName(network, network.Status.OVNName, netv1.NetworkRecordName)
	record := &fabricv1.Vpc{ObjectMeta: metav1.ObjectMeta{Name: name}}
	if err := netapi.DeleteRecord(ctx, r.client, ownerOf(network), record); err != nil {
		return ctrl.Result{}, err
	}
	switch err := r.live.Get(ctx, types.NamespacedName{Name: name}, record); {
	case client.IgnoreNotFound(err) != nil:
		return ctrl.Result{}, err
	case err == nil && record.Labels[netv1.LabelOwnerUID] == string(network.UID):
		return wait("waiting for Fabric to delete the router " + name)
	}
	controllerutil.RemoveFinalizer(network, netv1.Finalizer)
	err = r.client.Patch(ctx, network, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
	return ctrl.Result{}, client.IgnoreNotFound(err)
}
