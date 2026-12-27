// Package sweep removes what deleted objects left behind: the rows of the programmer and
// the records. Every other writer of rows sweeps its own.
package sweep

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/program"
)

const (
	interval = 10 * time.Minute
	minAge   = time.Minute
)

// recordKinds are the records, in the order in which they go: what uses another one first.
var recordKinds = []string{"DNSZone", "IPPool", "BgpConf", "SecurityGroup", "Subnet", "Vlan", "Vpc", "ProviderNetwork"}

type sweeper struct {
	client client.Client
	scheme *k8sruntime.Scheme
	deps   *netapi.Deps
	now    func() time.Time
}

// Setup adds the controller to the manager.
func Setup(mgr manager.Manager, d *netapi.Deps) error {
	// The sweep reads live and keeps no cache of the kinds it looks at.
	c, err := client.New(mgr.GetConfig(), client.Options{Scheme: mgr.GetScheme(), Mapper: mgr.GetRESTMapper()})
	if err != nil {
		return fmt.Errorf("create the client of the sweep: %w", err)
	}
	return mgr.Add(&sweeper{client: c, scheme: mgr.GetScheme(), deps: d, now: time.Now})
}

// Start sweeps every interval. The first sweep comes after one, so that the controllers
// have written their objects before.
func (s *sweeper) Start(ctx context.Context) error {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			if err := s.sweep(ctx); err != nil {
				klog.Errorf("sweep what deleted objects left: %v", err)
			}
		}
	}
}

// sweep removes rows first and then records. An object counts as gone when none of its
// kind has its name: the controller of an object that was made again takes its rows over.
func (s *sweeper) sweep(ctx context.Context) error {
	return errors.Join(s.sweepRows(ctx), s.sweepWriters(ctx), s.sweepRecords(ctx))
}

// sweepWriters runs the sweeper of every other writer of owned rows.
func (s *sweeper) sweepWriters(ctx context.Context) error {
	if s.deps.Config().DryRun {
		return nil
	}
	var failed []error
	gone := func(owner netapi.Owner) bool {
		yes, err := s.gone(ctx, owner)
		if err != nil {
			failed = append(failed, err)
		}
		return yes && err == nil
	}
	for writer, sweep := range netapi.Sweepers() {
		if err := sweep(ctx, s.deps.NB, gone); err != nil {
			failed = append(failed, fmt.Errorf("sweep the rows of %s: %w", writer, err))
		}
	}
	return errors.Join(failed...)
}

func (s *sweeper) sweepRows(ctx context.Context) error {
	owners, err := program.Owners(s.deps.NB)
	if err != nil {
		return err
	}
	var failed []error
	for _, owner := range owners {
		gone, err := s.gone(ctx, owner)
		if err == nil && gone {
			klog.Infof("remove the rows of %s %s/%s, which is gone", owner.Kind, owner.Namespace, owner.Name)
			err = s.deps.Program.Remove(ctx, owner)
		}
		failed = append(failed, err)
	}
	return errors.Join(failed...)
}

func (s *sweeper) sweepRecords(ctx context.Context) error {
	var failed []error
	for _, kind := range recordKinds {
		records := &metav1.PartialObjectMetadataList{}
		records.SetGroupVersionKind(fabricv1.SchemeGroupVersion.WithKind(kind + "List"))
		if err := s.client.List(ctx, records, client.HasLabels{netv1.LabelOwnerUID}); err != nil {
			if !meta.IsNoMatchError(err) {
				failed = append(failed, fmt.Errorf("list the %s records: %w", kind, err))
			}
			continue
		}
		slices.SortFunc(records.Items, func(a, b metav1.PartialObjectMetadata) int { return strings.Compare(a.Name, b.Name) })
		for i := range records.Items {
			record := &records.Items[i]
			record.SetGroupVersionKind(fabricv1.SchemeGroupVersion.WithKind(kind))
			failed = append(failed, s.sweepRecord(ctx, record))
		}
	}
	return errors.Join(failed...)
}

func (s *sweeper) sweepRecord(ctx context.Context, record *metav1.PartialObjectMetadata) error {
	if s.now().Sub(record.CreationTimestamp.Time) < minAge || record.DeletionTimestamp != nil {
		return nil
	}
	owner := netapi.Owner{
		Kind:      record.Labels[netv1.LabelOwnerKind],
		Namespace: record.Labels[netv1.LabelOwnerNamespace],
		Name:      record.Labels[netv1.LabelOwnerName],
		UID:       types.UID(record.Labels[netv1.LabelOwnerUID]),
	}
	gone, err := s.gone(ctx, owner)
	if err != nil || !gone {
		return err
	}
	// ExternalNetworks share a Vlan record, and only one of them owns it.
	if record.Kind == "Vlan" {
		var subnets fabricv1.SubnetList
		if err := s.client.List(ctx, &subnets); err != nil {
			return err
		}
		if slices.ContainsFunc(subnets.Items, func(n fabricv1.Subnet) bool { return n.Spec.Vlan == record.Name }) {
			return nil
		}
	}
	if s.deps.Config().DryRun {
		klog.Infof("dry run: would delete the %s record %s of %s %s/%s", record.Kind, record.Name, owner.Kind, owner.Namespace, owner.Name)
		return nil
	}
	klog.Infof("delete the %s record %s: %s %s/%s is gone", record.Kind, record.Name, owner.Kind, owner.Namespace, owner.Name)
	return netapi.DeleteRecord(ctx, s.client, owner, record)
}

// gone says whether no public object of the owner exists. What it cannot tell stays: an
// owner of a kind that this API does not have, or one whose CRD is not installed.
func (s *sweeper) gone(ctx context.Context, owner netapi.Owner) (bool, error) {
	kind := netv1.GroupVersion.WithKind(owner.Kind)
	if owner.Name == "" || !s.scheme.Recognizes(kind) {
		return false, nil
	}
	object := &metav1.PartialObjectMetadata{}
	object.SetGroupVersionKind(kind)
	err := s.client.Get(ctx, client.ObjectKey{Namespace: owner.Namespace, Name: owner.Name}, object)
	switch {
	case k8serrors.IsNotFound(err):
		return true, nil
	case meta.IsNoMatchError(err):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("get %s %s/%s: %w", owner.Kind, owner.Namespace, owner.Name, err)
	}
	return false, nil
}
