package dnszone

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
)

// A change of the ConfigMap triggers nothing, so a dry run looks again by itself.
const dryRunRequeue = 30 * time.Second

type reconciler struct {
	client client.Client
	config func() netapi.Config
}

// attachment is what the Subnets that name a zone say about where it resolves.
type attachment struct {
	// vpcs maps the Vpc of each Network to the Network.
	vpcs map[string]types.NamespacedName
	// reason and message say why a Network of a Subnet is not among them.
	reason, message string
	// pending has the Vpcs that Networks without status.ovnName are going to have.
	// A record in one of them stays as it is.
	pending map[string]bool
}

func (r *reconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	zone := &netv1.DNSZone{}
	if err := r.client.Get(ctx, req.NamespacedName, zone); err != nil {
		return reconcile.Result{}, client.IgnoreNotFound(err)
	}
	dryRun := r.config().DryRun
	if !zone.DeletionTimestamp.IsZero() {
		return r.finalize(ctx, zone, dryRun)
	}
	if !dryRun && controllerutil.AddFinalizer(zone, netv1.Finalizer) {
		if err := r.client.Update(ctx, zone); err != nil {
			return reconcile.Result{}, err
		}
	}
	before := zone.DeepCopy()
	result, err := r.program(ctx, zone, dryRun)
	if err != nil {
		return reconcile.Result{}, err
	}
	return result, netapi.Publish(ctx, r.client, zone, before)
}

func (r *reconciler) finalize(ctx context.Context, zone *netv1.DNSZone, dryRun bool) (reconcile.Result, error) {
	if !controllerutil.ContainsFinalizer(zone, netv1.Finalizer) {
		return reconcile.Result{}, nil
	}
	records, err := r.ownedRecords(ctx, zone)
	if err != nil {
		return reconcile.Result{}, err
	}
	if dryRun && len(records) > 0 {
		return reconcile.Result{RequeueAfter: dryRunRequeue}, nil
	}
	if err := r.delete(ctx, records); err != nil {
		return reconcile.Result{}, err
	}
	controllerutil.RemoveFinalizer(zone, netv1.Finalizer)
	return reconcile.Result{}, client.IgnoreNotFound(r.client.Update(ctx, zone))
}

// program writes the records of the zone and sets its conditions.
func (r *reconciler) program(ctx context.Context, zone *netv1.DNSZone, dryRun bool) (reconcile.Result, error) {
	records, err := engineRecords(zone.Spec.Zone, zone.Spec.Records)
	if err != nil {
		netapi.Refuse(&zone.Status.Status, zone.Generation, netv1.ReasonInvalid, err.Error())
		return reconcile.Result{}, nil
	}
	at, err := r.attachment(ctx, zone)
	if err != nil {
		return reconcile.Result{}, err
	}
	owned, err := r.ownedRecords(ctx, zone)
	if err != nil {
		return reconcile.Result{}, err
	}
	wanted, err := r.wantedRecords(ctx, zone, at, owned, records)
	if err != nil {
		return reconcile.Result{}, err
	}
	var unwanted []fabricv1.DNSZone
	for _, record := range owned {
		if !at.pending[record.Spec.Vpc] && !slices.ContainsFunc(wanted, func(w fabricv1.DNSZone) bool { return w.Name == record.Name }) {
			unwanted = append(unwanted, record)
		}
	}

	if dryRun {
		changes, err := r.changes(ctx, wanted)
		if err != nil {
			return reconcile.Result{}, err
		}
		if changes > 0 || len(unwanted) > 0 {
			netapi.Accept(&zone.Status.Status, zone.Generation)
			netapi.NotReady(&zone.Status.Status, zone.Generation, netv1.ReasonPending,
				fmt.Sprintf("dry run: %d records to write, %d to delete", changes, len(unwanted)))
			return reconcile.Result{RequeueAfter: dryRunRequeue}, nil
		}
	} else {
		// First, so that a refused record does not keep a dropped one alive.
		if err := r.delete(ctx, unwanted); err != nil {
			return reconcile.Result{}, err
		}
		owner := netapi.Owner{Kind: kind, Namespace: zone.Namespace, Name: zone.Name, UID: zone.UID}
		for _, record := range wanted {
			err := r.apply(ctx, owner, record.DeepCopy())
			if errors.Is(err, netapi.ErrRecordTaken) {
				netapi.Refuse(&zone.Status.Status, zone.Generation, netv1.ReasonConflict, err.Error())
				return reconcile.Result{}, nil
			}
			if err != nil {
				return reconcile.Result{}, err
			}
		}
	}

	netapi.Accept(&zone.Status.Status, zone.Generation)
	if err := r.conclude(ctx, zone, at, wanted); err != nil {
		return reconcile.Result{}, err
	}
	if dryRun {
		return reconcile.Result{RequeueAfter: dryRunRequeue}, nil
	}
	return reconcile.Result{}, nil
}

func networkOf(s *netv1.Subnet) types.NamespacedName {
	namespace := s.Spec.NetworkRef.Namespace
	if namespace == "" {
		namespace = s.Namespace
	}
	return types.NamespacedName{Namespace: namespace, Name: s.Spec.NetworkRef.Name}
}

func (r *reconciler) attachment(ctx context.Context, zone *netv1.DNSZone) (attachment, error) {
	at := attachment{vpcs: map[string]types.NamespacedName{}, pending: map[string]bool{}}
	var subnets netv1.SubnetList
	if err := r.client.List(ctx, &subnets, client.InNamespace(zone.Namespace)); err != nil {
		return at, err
	}
	var networks []types.NamespacedName
	for i := range subnets.Items {
		if slices.Contains(subnets.Items[i].Spec.DNSZoneRefs, netv1.LocalRef{Name: zone.Name}) {
			networks = append(networks, networkOf(&subnets.Items[i]))
		}
	}
	slices.SortFunc(networks, func(a, b types.NamespacedName) int { return strings.Compare(a.String(), b.String()) })
	for _, key := range slices.Compact(networks) {
		// Every port of a Network resolves its zones, so another namespace gets no say,
		// also when it may attach to the Network.
		if key.Namespace != zone.Namespace {
			at.reason, at.message = netv1.ReasonNotPermitted, fmt.Sprintf("Network %s is of another namespace; a zone resolves only in Networks of its own", key)
			continue
		}
		network := &netv1.Network{}
		if err := r.client.Get(ctx, key, network); k8serrors.IsNotFound(err) {
			at.reason, at.message = netv1.ReasonRefNotFound, "there is no Network "+key.String()
		} else if err != nil {
			return at, err
		} else if network.Status.OVNName == "" {
			at.pending[netapi.OVNName(network, "", netv1.RecordName)] = true
			at.reason, at.message = netv1.ReasonPending, "waiting for Network "+key.String()
		} else {
			at.vpcs[network.Status.OVNName] = key
		}
	}
	return at, nil
}

func (r *reconciler) ownedRecords(ctx context.Context, zone *netv1.DNSZone) ([]fabricv1.DNSZone, error) {
	var list fabricv1.DNSZoneList
	err := r.client.List(ctx, &list, client.MatchingLabels{
		netv1.LabelOwnerKind:      kind,
		netv1.LabelOwnerNamespace: zone.Namespace,
		netv1.LabelOwnerName:      zone.Name,
	})
	return list.Items, err
}

// wantedRecords has one record for each Vpc. A record keeps its name: the one that the
// zone owns for the Vpc, else the one of the annotation when it is of this Vpc.
func (r *reconciler) wantedRecords(ctx context.Context, zone *netv1.DNSZone, at attachment, owned []fabricv1.DNSZone, records []fabricv1.DNSZoneRecord) ([]fabricv1.DNSZone, error) {
	names := map[string]string{}
	if name := zone.Annotations[netv1.AnnotationRecordName]; name != "" {
		adopted := &fabricv1.DNSZone{}
		err := r.client.Get(ctx, types.NamespacedName{Name: name}, adopted)
		if client.IgnoreNotFound(err) != nil {
			return nil, err
		}
		if err == nil {
			names[adopted.Spec.Vpc] = name
		}
	}
	for _, record := range owned {
		names[record.Spec.Vpc] = record.Name
	}
	var out []fabricv1.DNSZone
	for _, vpc := range slices.Sorted(maps.Keys(at.vpcs)) {
		name := names[vpc]
		if name == "" {
			network := at.vpcs[vpc]
			name = netv1.RecordName(zone.Namespace, zone.Name+"."+network.Namespace+"."+network.Name)
		}
		out = append(out, fabricv1.DNSZone{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec:       fabricv1.DNSZoneSpec{Vpc: vpc, Records: records},
		})
	}
	return out, nil
}

func (r *reconciler) apply(ctx context.Context, owner netapi.Owner, record *fabricv1.DNSZone) error {
	empty := len(record.Spec.Records) == 0
	if err := netapi.ApplyRecord(ctx, r.client, owner, record); err != nil {
		return err
	}
	if !empty {
		return nil
	}
	// Apply leaves a list that it does not send to the other writers of an adopted record.
	current := &fabricv1.DNSZone{}
	if err := r.client.Get(ctx, client.ObjectKeyFromObject(record), current); err != nil {
		return client.IgnoreNotFound(err)
	}
	if len(current.Spec.Records) == 0 {
		return nil
	}
	before := current.DeepCopy()
	current.Spec.Records = nil
	return r.client.Patch(ctx, current, client.MergeFrom(before))
}

// changes counts the records whose content differs from what is wanted.
func (r *reconciler) changes(ctx context.Context, wanted []fabricv1.DNSZone) (int, error) {
	n := 0
	for _, w := range wanted {
		current := &fabricv1.DNSZone{}
		err := r.client.Get(ctx, client.ObjectKeyFromObject(&w), current)
		if client.IgnoreNotFound(err) != nil {
			return 0, err
		}
		if err != nil || !equality.Semantic.DeepEqual(current.Spec, w.Spec) {
			n++
		}
	}
	return n, nil
}

func (r *reconciler) delete(ctx context.Context, records []fabricv1.DNSZone) error {
	for _, record := range records {
		if err := client.IgnoreNotFound(r.client.Delete(ctx, &record)); err != nil {
			return err
		}
	}
	return nil
}

// conclude sets Ready: the engine has programmed every record and no Network is missing.
func (r *reconciler) conclude(ctx context.Context, zone *netv1.DNSZone, at attachment, wanted []fabricv1.DNSZone) error {
	status, generation := &zone.Status.Status, zone.Generation
	if at.reason != "" {
		netapi.NotReady(status, generation, at.reason, at.message)
		return nil
	}
	if len(wanted) == 0 {
		netapi.NotReady(status, generation, netv1.ReasonPending, "no Subnet of this namespace names this zone in dnsZoneRefs")
		return nil
	}
	for _, w := range wanted {
		record := &fabricv1.DNSZone{}
		if err := r.client.Get(ctx, client.ObjectKeyFromObject(&w), record); client.IgnoreNotFound(err) != nil {
			return err
		}
		ready := slices.IndexFunc(record.Status.Conditions, func(c fabricv1.Condition) bool { return c.Type == fabricv1.ConditionType(netv1.ConditionReady) })
		if ready < 0 || record.Status.Conditions[ready].Status != "True" {
			message := "waiting for the engine to program the zone"
			if ready >= 0 && record.Status.Conditions[ready].Message != "" {
				message = record.Status.Conditions[ready].Message
			}
			netapi.NotReady(status, generation, netv1.ReasonNotProgrammed, message)
			return nil
		}
	}
	netapi.Ready(status, generation)
	return nil
}
