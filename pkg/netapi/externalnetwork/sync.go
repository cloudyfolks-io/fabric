package externalnetwork

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/api/equality"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/handoff/route"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/providernetwork"
)

func refuse(reason, format string, args ...any) error {
	return &netapi.Refusal{Reason: reason, Message: fmt.Sprintf(format, args...)}
}

func (r *reconciler) sync(ctx context.Context, en *netv1.ExternalNetwork, dryRun bool) error {
	ranges, err := rangesOf(&en.Spec)
	if err != nil {
		return err
	}
	if err := r.check(ctx, en, ranges); err != nil {
		return err
	}
	name := recordName(en)
	if route.Reserved(name) && !netapi.HandoffTransit(name, en) {
		return refuse(netv1.ReasonNotPermitted, "ExternalNetwork cannot own handoff switch %s", name)
	}
	owner := netapi.Owner{Kind: kind, Name: en.Name, UID: en.UID}
	current, err := r.subnet(ctx, name)
	if err != nil {
		return err
	}
	if err := mayWrite(current, en, ranges); err != nil {
		return err
	}
	if current != nil && (current.Spec.CIDRBlock != ranges.cidr || current.Spec.Gateway != ranges.gateway) {
		claims, err := r.claims(ctx, en, current)
		if err != nil {
			return err
		}
		if len(claims) != 0 {
			return refuse(netv1.ReasonInUse, "cidrs and gateways cannot change while in use by %s", strings.Join(claims, ", "))
		}
	}
	var vlan *fabricv1.Vlan
	writeVlan := false
	if en.Spec.ProviderNetworkRef != nil {
		if vlan, writeVlan, err = r.vlan(ctx, en, current, dryRun); err != nil {
			return err
		}
	}
	if vlan != nil && (route.EdgeVLAN(vlan.Spec.Provider, vlan.Spec.ID) ||
		route.TransitVLAN(vlan.Spec.Provider, vlan.Spec.ID) != route.IsTransit(name)) {
		return refuse(netv1.ReasonNotPermitted, "VLAN %d on provider %s conflicts with gateway handoff", vlan.Spec.ID, vlan.Spec.Provider)
	}
	desired := ranges.subnet(name, vlan)
	var records []client.Object
	if writeVlan {
		records = append(records, &fabricv1.Vlan{ObjectMeta: metav1.ObjectMeta{Name: vlan.Name}, Spec: fabricv1.VlanSpec{ID: vlan.Spec.ID, Provider: vlan.Spec.Provider}})
	}
	records = append(records, desired)

	for _, record := range records {
		if dryRun {
			change, err := providernetwork.Changes(ctx, r.reader, record, ownedFields(record)...)
			if err != nil {
				return err
			}
			if change != "" {
				netapi.Accept(&en.Status.Status, en.Generation)
				return refuse(netv1.ReasonPending, "dry run: would %s", change)
			}
			continue
		}
		if err := netapi.ApplyRecordFields(ctx, r.client, owner, record, ownedFields(record)...); err != nil {
			if errors.Is(err, netapi.ErrRecordTaken) {
				return refuse(netv1.ReasonConflict, "%s", err)
			}
			return err
		}
	}

	netapi.Accept(&en.Status.Status, en.Generation)
	en.Status.OVNName = name
	if current == nil {
		netapi.NotReady(&en.Status.Status, en.Generation, netv1.ReasonPending, "the Subnet "+name+" is not ready yet")
		return nil
	}
	report(en, current, vlan)
	return nil
}

// check refuses what collides with the configuration or with other ExternalNetworks. Of two
// that collide, the older one wins.
func (r *reconciler) check(ctx context.Context, en *netv1.ExternalNetwork, ranges ranges) error {
	for _, reserved := range r.deps.Config().ReservedCIDRs {
		if ranges.overlaps([]string{reserved}) {
			return refuse(netv1.ReasonCIDRReserved, "cidrs overlap the reserved range %s", reserved)
		}
	}
	others := &netv1.ExternalNetworkList{}
	if err := r.reader.List(ctx, others); err != nil {
		return err
	}
	for i := range others.Items {
		other := &others.Items[i]
		if other.Name == en.Name || !other.DeletionTimestamp.IsZero() || !netapi.Older(other, en) {
			continue
		}
		if ranges.overlaps(other.Spec.CIDRs) {
			return refuse(netv1.ReasonCIDROverlap, "cidrs overlap those of the ExternalNetwork %s", other.Name)
		}
		if isDefault(en) && isDefault(other) {
			return refuse(netv1.ReasonConflict, "the ExternalNetwork %s is the default already", other.Name)
		}
	}
	if ref := en.Spec.BGPTransitRef; en.Spec.Announce == netv1.AnnounceBGP && ref != nil {
		if !slices.ContainsFunc(others.Items, func(o netv1.ExternalNetwork) bool { return o.Name == ref.Name }) {
			return refuse(netv1.ReasonRefNotFound, "there is no ExternalNetwork %s", ref.Name)
		}
	}
	return nil
}

// ownedFields are those of a record that the ExternalNetwork empties when it says nothing.
func ownedFields(record client.Object) []string {
	if _, ok := record.(*fabricv1.Vlan); ok {
		return []string{"id", "provider"}
	}
	return []string{"vlan", "excludeIps"}
}

func isDefault(en *netv1.ExternalNetwork) bool {
	return en.Spec.Default && cmp.Or(en.Spec.Purpose, netv1.PurposeAddresses) == netv1.PurposeAddresses
}

func (r *reconciler) subnet(ctx context.Context, name string) (*fabricv1.Subnet, error) {
	subnet := &fabricv1.Subnet{}
	err := r.reader.Get(ctx, types.NamespacedName{Name: name}, subnet)
	if k8serrors.IsNotFound(err) {
		return nil, nil
	}
	return subnet, err
}

func ownedBy(record client.Object, name string) bool {
	labels := record.GetLabels()
	return labels[netv1.LabelOwnerKind] == kind && labels[netv1.LabelOwnerName] == name
}

func owned(record client.Object) bool {
	return record.GetLabels()[netv1.LabelOwnerUID] != ""
}

// mayWrite says whether the Subnet that exists can become, or stay, the record.
func mayWrite(current *fabricv1.Subnet, en *netv1.ExternalNetwork, ranges ranges) error {
	if current == nil {
		return nil
	}
	if owned(current) && !ownedBy(current, en.Name) {
		return refuse(netv1.ReasonConflict, "the Subnet %s belongs to another object", current.Name)
	}
	// A record without an owner is adopted only when it is the same network.
	if !owned(current) && (current.Spec.Default || current.Spec.CIDRBlock != ranges.cidr || (current.Spec.Vlan != "") != (en.Spec.ProviderNetworkRef != nil)) {
		return refuse(netv1.ReasonConflict, "the Subnet %s exists and is another network", current.Name)
	}
	return nil
}

// sameWiring says whether two provider networks put the same interfaces of the same nodes
// on their bridge. Only then a Vlan of one serves the other.
func sameWiring(a, b fabricv1.ProviderNetworkSpec) bool {
	return a.DefaultInterface == b.DefaultInterface &&
		equality.Semantic.DeepEqual(a.CustomInterfaces, b.CustomInterfaces) &&
		equality.Semantic.DeepEqual(a.NodeSelector, b.NodeSelector) &&
		equality.Semantic.DeepEqual(a.ExcludeNodes, b.ExcludeNodes)
}

// vlan returns the Vlan of the ExternalNetwork and whether to write it. One VLAN of one
// wiring has one Vlan, and a Vlan that exists never changes its provider.
func (r *reconciler) vlan(ctx context.Context, en *netv1.ExternalNetwork, subnet *fabricv1.Subnet, dryRun bool) (*fabricv1.Vlan, bool, error) {
	pn := &netv1.ProviderNetwork{}
	err := r.reader.Get(ctx, types.NamespacedName{Name: en.Spec.ProviderNetworkRef.Name}, pn)
	if k8serrors.IsNotFound(err) {
		return nil, false, refuse(netv1.ReasonRefNotFound, "there is no ProviderNetwork %s", en.Spec.ProviderNetworkRef.Name)
	}
	if err != nil {
		return nil, false, err
	}
	providers := &fabricv1.ProviderNetworkList{}
	if err := r.reader.List(ctx, providers); err != nil {
		return nil, false, err
	}
	specs := map[string]fabricv1.ProviderNetworkSpec{}
	for _, p := range providers.Items {
		specs[p.Name] = p.Spec
	}
	provider := providernetwork.RecordName(pn)
	own, found := specs[provider]
	// A dry run adopts records that no ProviderNetwork has taken over.
	if !found || (!dryRun && own.DefaultInterface != pn.Spec.DefaultInterface) {
		return nil, false, refuse(netv1.ReasonPending, "the ProviderNetwork %s is not programmed yet", pn.Name)
	}

	vlans := &fabricv1.VlanList{}
	if err := r.reader.List(ctx, vlans); err != nil {
		return nil, false, err
	}
	id := int(en.Spec.VlanID)
	// A second ProviderNetwork with identical wiring shares this bridge.
	// An alias must not make an edge or transit VLAN available to tenants.
	if route.Enabled() {
		for name, spec := range specs {
			if sameWiring(spec, own) && (route.EdgeVLAN(name, id) || route.TransitVLAN(name, id) && !route.IsTransit(recordName(en))) {
				return nil, false, refuse(netv1.ReasonNotPermitted, "VLAN %d on provider %s is reserved for gateway handoff", id, name)
			}
		}
	}
	matches := func(v *fabricv1.Vlan) bool {
		return v.Spec.ID == id && (v.Spec.Provider == provider || sameWiring(specs[v.Spec.Provider], own))
	}
	named := func(name string) *fabricv1.Vlan {
		if i := slices.IndexFunc(vlans.Items, func(v fabricv1.Vlan) bool { return v.Name == name }); i >= 0 {
			return &vlans.Items[i]
		}
		return nil
	}
	use := func(v *fabricv1.Vlan) (*fabricv1.Vlan, bool, error) {
		return v, !owned(v) || ownedBy(v, en.Name), nil
	}
	create := func(name string) (*fabricv1.Vlan, bool, error) {
		return &fabricv1.Vlan{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: fabricv1.VlanSpec{ID: id, Provider: provider}}, true, nil
	}

	// The Vlan of the Subnet comes first, so that an adopted network keeps it.
	if subnet != nil && subnet.Spec.Vlan != "" {
		v := named(subnet.Spec.Vlan)
		if v == nil {
			return create(subnet.Spec.Vlan)
		}
		if !matches(v) {
			return nil, false, refuse(netv1.ReasonConflict, "the Subnet %s uses the Vlan %s, which has id %d on %s", subnet.Name, v.Name, v.Spec.ID, v.Spec.Provider)
		}
		return use(v)
	}
	var shared []*fabricv1.Vlan
	for i := range vlans.Items {
		if matches(&vlans.Items[i]) {
			shared = append(shared, &vlans.Items[i])
		}
	}
	if len(shared) != 0 {
		return use(slices.MinFunc(shared, func(a, b *fabricv1.Vlan) int {
			if (a.Spec.Provider == provider) != (b.Spec.Provider == provider) {
				if a.Spec.Provider == provider {
					return -1
				}
				return 1
			}
			return cmp.Compare(a.Name, b.Name)
		}))
	}
	name := recordName(en)
	if v := named(name); v != nil {
		return nil, false, refuse(netv1.ReasonConflict, "the Vlan %s exists with id %d on %s", v.Name, v.Spec.ID, v.Spec.Provider)
	}
	return create(name)
}
