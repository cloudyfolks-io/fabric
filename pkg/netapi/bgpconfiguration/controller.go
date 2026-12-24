package bgpconfiguration

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
)

// retry is how long the controller waits for what no watch reports: the end of the dry
// run, and the release of a record by another object.
const retry = 30 * time.Second

type reconciler struct {
	client client.Client
	// reader reads records from the API server: a record is compared right after it is written.
	reader client.Reader
	config func() netapi.Config
	// namespace is Fabric's: the only one whose Secrets the agent may read.
	namespace string
}

func (r *reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	obj := &netv1.BGPConfiguration{}
	if err := r.client.Get(ctx, req.NamespacedName, obj); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	owner := netapi.Owner{Kind: kind, Name: obj.Name, UID: obj.UID}
	records := &fabricv1.BgpConfList{}
	if err := r.client.List(ctx, records, client.MatchingLabels{netv1.LabelOwnerKind: kind, netv1.LabelOwnerName: obj.Name}); err != nil {
		return ctrl.Result{}, err
	}
	dryRun := r.config().DryRun

	if !obj.DeletionTimestamp.IsZero() {
		if dryRun {
			return ctrl.Result{RequeueAfter: retry}, nil
		}
		for i := range records.Items {
			if err := netapi.DeleteRecord(ctx, r.client, owner, &records.Items[i]); err != nil {
				return ctrl.Result{}, err
			}
		}
		if !controllerutil.RemoveFinalizer(obj, netv1.Finalizer) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, r.client.Update(ctx, obj)
	}
	if !dryRun && controllerutil.AddFinalizer(obj, netv1.Finalizer) {
		if err := r.client.Update(ctx, obj); err != nil {
			return ctrl.Result{}, err
		}
	}

	before := obj.DeepCopy()
	// The record that the object has stays its record, whatever the annotation says now.
	pinned := ""
	if len(records.Items) != 0 {
		pinned = records.Items[0].Name
	}
	name := netapi.OVNName(obj, pinned, func(_, name string) string { return name })
	result, err := r.apply(ctx, obj, owner, name, dryRun)
	if err != nil {
		return ctrl.Result{}, err
	}
	return result, netapi.Publish(ctx, r.client, obj, before)
}

// apply writes the record and sets the status of obj.
func (r *reconciler) apply(ctx context.Context, obj *netv1.BGPConfiguration, owner netapi.Owner, name string, dryRun bool) (ctrl.Result, error) {
	if ref := obj.Spec.PasswordRef; ref != nil && ref.Namespace != r.namespace {
		netapi.Refuse(&obj.Status.Status, obj.Generation, netv1.ReasonInvalid,
			"spec.passwordRef must name a Secret in the namespace "+r.namespace)
		return ctrl.Result{}, nil
	}
	record := &fabricv1.BgpConf{}
	if err := r.reader.Get(ctx, client.ObjectKey{Name: name}, record); client.IgnoreNotFound(err) != nil {
		return ctrl.Result{}, err
	}
	labels := record.Labels
	// ApplyRecord refuses this too, but a dry run does not get there.
	if labels[netv1.LabelOwnerUID] != "" && (labels[netv1.LabelOwnerKind] != owner.Kind || labels[netv1.LabelOwnerName] != owner.Name) {
		netapi.Refuse(&obj.Status.Status, obj.Generation, netv1.ReasonConflict,
			fmt.Sprintf("the record %s belongs to another object", name))
		return ctrl.Result{RequeueAfter: retry}, nil
	}
	if labels[netv1.LabelOwnerUID] == "" {
		var missing string
		switch {
		case record.Spec.Password != "" && obj.Spec.PasswordRef == nil:
			missing = "holds a password: put it into a Secret and name that in spec.passwordRef"
		// Without a selector no node takes the record, and every session of it drops.
		case len(record.Spec.NodeSelector) != 0 && len(obj.Spec.NodeSelector) == 0:
			missing = "has a node selector: set spec.nodeSelector"
		}
		if missing != "" {
			netapi.Refuse(&obj.Status.Status, obj.Generation, netv1.ReasonInvalid, "the record "+name+" "+missing)
			return ctrl.Result{}, nil
		}
	}

	want := recordSpec(obj)
	// The public API has no router id. An adopted one stays, or the node that owns it
	// resets its sessions.
	want.RouterID = record.Spec.RouterID
	if labels[netv1.LabelOwnerUID] != string(owner.UID) || !equality.Semantic.DeepEqual(record.Spec, want) {
		if dryRun {
			netapi.Accept(&obj.Status.Status, obj.Generation)
			netapi.NotReady(&obj.Status.Status, obj.Generation, netv1.ReasonPending, "dry run: the record "+name+" would be written")
			return ctrl.Result{RequeueAfter: retry}, nil
		}
		err := r.write(ctx, owner, name, want)
		if errors.Is(err, netapi.ErrRecordTaken) {
			netapi.Refuse(&obj.Status.Status, obj.Generation, netv1.ReasonConflict, err.Error())
			return ctrl.Result{RequeueAfter: retry}, nil
		}
		if err != nil {
			return ctrl.Result{}, err
		}
	}

	nodes, err := r.selected(ctx, obj.Spec.NodeSelector, record.Status.Nodes)
	if err != nil {
		return ctrl.Result{}, err
	}
	netapi.Accept(&obj.Status.Status, obj.Generation)
	report(obj, nodes)
	return ctrl.Result{}, nil
}

// selected keeps the entries of the nodes that selector matches now: the speaker of a node
// that is not selected any more leaves its entry in the record.
func (r *reconciler) selected(ctx context.Context, selector map[string]string, entries []fabricv1.BgpNodeStatus) ([]fabricv1.BgpNodeStatus, error) {
	// An empty selector selects no node here, and every node in a list.
	if len(selector) == 0 || len(entries) == 0 {
		return nil, nil
	}
	nodes := &corev1.NodeList{}
	if err := r.client.List(ctx, nodes, client.MatchingLabels(selector)); err != nil {
		return nil, err
	}
	names := map[string]bool{}
	for i := range nodes.Items {
		names[nodes.Items[i].Name] = true
	}
	var out []fabricv1.BgpNodeStatus
	for _, entry := range entries {
		if names[entry.Node] {
			out = append(out, entry)
		}
	}
	return out, nil
}

// write makes the spec of the record exactly want. ApplyRecord claims the record, and the
// update removes what another writer set in an adopted one.
func (r *reconciler) write(ctx context.Context, owner netapi.Owner, name string, want fabricv1.BgpConfSpec) error {
	if err := netapi.ApplyRecord(ctx, r.client, owner, &fabricv1.BgpConf{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: *want.DeepCopy()}); err != nil {
		return err
	}
	record := &fabricv1.BgpConf{}
	if err := r.reader.Get(ctx, client.ObjectKey{Name: name}, record); err != nil {
		return err
	}
	if equality.Semantic.DeepEqual(record.Spec, want) {
		return nil
	}
	record.Spec = want
	return r.client.Update(ctx, record)
}

func recordSpec(obj *netv1.BGPConfiguration) fabricv1.BgpConfSpec {
	in := obj.Spec
	spec := fabricv1.BgpConfSpec{
		LocalASN:        uint32(in.LocalASN), // #nosec G115 -- the CRD bounds it
		NodeSelector:    in.NodeSelector,
		EbgpMultiHop:    in.EBGPMultiHop,
		GracefulRestart: in.GracefulRestart,
		AdvertiseFilter: in.AdvertiseFilter,
	}
	for _, p := range in.Peers {
		spec.Peers = append(spec.Peers, fabricv1.BgpPeer{Address: p.Address, ASN: uint32(p.ASN), BFD: p.BFD}) // #nosec G115 -- the CRD bounds it
	}
	for _, table := range in.RedistributeTables {
		spec.RedistributeTables = append(spec.RedistributeTables, uint32(table)) // #nosec G115 -- the CRD bounds it
	}
	if ref := in.PasswordRef; ref != nil {
		spec.PasswordSecretRef = &fabricv1.BgpSecretKeyRef{Namespace: ref.Namespace, Name: ref.Name, Key: ref.Key}
	}
	if in.HoldTime != nil {
		spec.HoldTime = *in.HoldTime
	}
	if in.KeepaliveTime != nil {
		spec.KeepaliveTime = *in.KeepaliveTime
	}
	if in.ConnectTime != nil {
		spec.ConnectTime = *in.ConnectTime
	}
	if bfd := in.BFD; bfd != nil {
		spec.BFD = &fabricv1.BgpBFD{
			DetectMultiplier:   uint32(bfd.DetectMultiplier),   // #nosec G115 -- the CRD bounds it
			ReceiveIntervalMs:  uint32(bfd.ReceiveIntervalMs),  // #nosec G115 -- the CRD bounds it
			TransmitIntervalMs: uint32(bfd.TransmitIntervalMs), // #nosec G115 -- the CRD bounds it
		}
	}
	return spec
}

// report copies what the speakers say about the record into the status of obj.
func report(obj *netv1.BGPConfiguration, nodes []fabricv1.BgpNodeStatus) {
	obj.Status.Nodes = nil
	var failed, pending []string
	for _, n := range nodes {
		obj.Status.Nodes = append(obj.Status.Nodes, netv1.BGPNodeStatus{
			Node: n.Node, Serial: n.Serial, State: n.State, Message: n.Message, LastUpdateTime: n.LastUpdateTime,
		})
		switch n.State {
		case fabricv1.BgpNodeStateApplied:
		case fabricv1.BgpNodeStateFailed:
			failed = append(failed, fmt.Sprintf("node %s: %s", n.Node, n.Message))
		default:
			pending = append(pending, n.Node)
		}
	}
	status, generation := &obj.Status.Status, obj.Generation
	switch {
	case len(failed) != 0:
		netapi.NotReady(status, generation, netv1.ReasonNotProgrammed, strings.Join(failed, "; "))
	case len(pending) != 0:
		netapi.NotReady(status, generation, netv1.ReasonPending, "waiting for node "+strings.Join(pending, ", "))
	case len(nodes) == 0:
		netapi.NotReady(status, generation, netv1.ReasonPending,
			"no node reports: speakers run on the external gateway nodes, and spec.nodeSelector must select among them")
	default:
		netapi.Ready(status, generation)
	}
}
