package netconvert

import (
	"context"
	"errors"
	"fmt"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
)

// ApplyOptions change Apply.
type ApplyOptions struct {
	// DryRun asks the API server to check every object and keeps nothing.
	DryRun bool
}

// Applied counts what Apply did.
type Applied struct {
	Created, Completed, Unchanged int
}

// Apply creates the objects of a plan with their status. It never changes a spec, never
// replaces a status and never deletes, so it can run again after it stopped half way.
// The controllers of the public API must not run: an object without its status is one
// that they would build anew.
func Apply(ctx context.Context, c client.Client, plan *PlanFiles, opts ApplyOptions) (Applied, error) {
	var done Applied
	if n := len(plan.Report.Blocked); n != 0 {
		return done, fmt.Errorf("the plan has %d blocked findings; see %s", n, ReportFile)
	}
	// First every object that exists, so that a plan that does not fit changes nothing.
	existing := make([]*unstructured.Unstructured, len(plan.Objects))
	var clashes []error
	for i, want := range plan.Objects {
		have := &unstructured.Unstructured{}
		have.SetGroupVersionKind(want.GroupVersionKind())
		switch err := c.Get(ctx, client.ObjectKeyFromObject(want), have); {
		case apierrors.IsNotFound(err):
		case err != nil:
			return done, err
		case !equality.Semantic.DeepDerivative(want.Object["spec"], have.Object["spec"]) ||
			want.GetAnnotations()[netv1.AnnotationRecordName] != have.GetAnnotations()[netv1.AnnotationRecordName]:
			clashes = append(clashes, fmt.Errorf("%s exists with another spec", describeKind(want)))
		default:
			existing[i] = have
		}
	}
	if len(clashes) != 0 {
		return done, errors.Join(clashes...)
	}

	var dryRun []client.CreateOption
	if opts.DryRun {
		dryRun = append(dryRun, client.DryRunAll)
	}
	for i, want := range plan.Objects {
		status, hasStatus := want.Object["status"].(map[string]any)
		have := existing[i]
		switch {
		case have == nil:
			have = want.DeepCopy()
			delete(have.Object, "status")
			if err := c.Create(ctx, have, dryRun...); err != nil {
				return done, fmt.Errorf("create %s: %w", describeKind(want), err)
			}
			done.Created++
		case !hasStatus || have.Object["status"] != nil:
			done.Unchanged++
			continue
		default:
			done.Completed++
		}
		if !hasStatus || opts.DryRun {
			continue
		}
		have.Object["status"] = status
		if err := c.Status().Update(ctx, have); err != nil {
			return done, fmt.Errorf("set the status of %s: %w", describeKind(want), err)
		}
	}
	return done, nil
}

func describeKind(o *unstructured.Unstructured) string {
	return o.GetKind() + " " + describe(o)
}
