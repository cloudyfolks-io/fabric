package netapi

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/api/equality"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

// ErrRecordTaken says that a record belongs to another public object. The caller refuses
// its object with ReasonConflict.
var ErrRecordTaken = errors.New("the record belongs to another object")

// engineFields are the fields of the spec of a record that the engine fills when they are
// empty. A record keeps them when the caller leaves them empty.
var engineFields = map[string][]string{
	"Subnet": {"protocol", "provider", "vpc", "gatewayType", "gateway", "enableLb", "u2oInterconnectionIP"},
	"Vlan":   {"provider"},
}

// ApplyRecord writes a record of owner. obj holds the whole spec, but for the fields of
// the engine: what it leaves empty is empty in the record, whoever wrote it before. A
// Subnet keeps its gateway in excludeIps, as the engine does; the caller sends cidrBlock
// and ranges of excludeIps in the form that the engine keeps. Labels and annotations of
// others stay.
//
// A record without an owner is taken over, one of another object is ErrRecordTaken. The
// owner is compared by name, because an object restored from a backup has another UID. A
// stale read ends in a conflict or in AlreadyExists, never in a write.
func ApplyRecord(ctx context.Context, c client.Client, owner Owner, obj client.Object) error {
	return applyRecord(ctx, c, owner, obj, nil)
}

// ApplyRecordFields writes a record of owner that others write too, as ApplyRecord does,
// but keeps every field of the spec that obj leaves empty, unless owned names it.
func ApplyRecordFields(ctx context.Context, c client.Client, owner Owner, obj client.Object, owned ...string) error {
	if owned == nil {
		owned = []string{}
	}
	return applyRecord(ctx, c, owner, obj, owned)
}

// applyRecord writes the whole spec when owned is nil.
func applyRecord(ctx context.Context, c client.Client, owner Owner, obj client.Object, owned []string) error {
	gvk, err := apiutil.GVKForObject(obj, c.Scheme())
	if err != nil {
		return err
	}
	content, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
	if err != nil {
		return fmt.Errorf("convert record %s %s: %w", gvk.Kind, obj.GetName(), err)
	}
	desired := &unstructured.Unstructured{Object: content}
	desired.SetGroupVersionKind(gvk)
	// A typed object carries an empty status and creation time, which the caller does not own.
	unstructured.RemoveNestedField(desired.Object, "status")
	unstructured.RemoveNestedField(desired.Object, "metadata", "creationTimestamp")
	spec, _ := desired.Object["spec"].(map[string]any)
	if spec == nil {
		spec = map[string]any{}
	}
	maps.DeleteFunc(spec, func(_ string, v any) bool { return v == nil })

	current := &unstructured.Unstructured{}
	current.SetGroupVersionKind(gvk)
	err = c.Get(ctx, client.ObjectKeyFromObject(obj), current)
	if client.IgnoreNotFound(err) != nil {
		return err
	}
	found := err == nil
	if l := current.GetLabels(); found && l[netv1.LabelOwnerUID] != "" &&
		(l[netv1.LabelOwnerKind] != owner.Kind || l[netv1.LabelOwnerNamespace] != owner.Namespace || l[netv1.LabelOwnerName] != owner.Name) {
		return fmt.Errorf("record %s %s: %w", gvk.Kind, obj.GetName(), ErrRecordTaken)
	}

	next := desired
	if found {
		next = current.DeepCopy()
		old, _ := current.Object["spec"].(map[string]any)
		if owned != nil {
			if spec, err = keepUnowned(obj, old, spec, owned); err != nil {
				return fmt.Errorf("convert record %s %s: %w", gvk.Kind, obj.GetName(), err)
			}
		}
		for _, field := range engineFields[gvk.Kind] {
			if value, ok := old[field]; ok && (spec[field] == nil || spec[field] == "") {
				spec[field] = value
			}
		}
	}
	if gvk.Kind == "Subnet" {
		keepGatewayExcluded(spec)
	}
	next.Object["spec"] = spec

	labels, annotations := map[string]string{}, map[string]string{}
	maps.Copy(labels, current.GetLabels())
	maps.Copy(labels, obj.GetLabels())
	labels[netv1.LabelOwnerKind] = owner.Kind
	labels[netv1.LabelOwnerNamespace] = owner.Namespace
	labels[netv1.LabelOwnerName] = owner.Name
	labels[netv1.LabelOwnerUID] = string(owner.UID)
	next.SetLabels(labels)
	maps.Copy(annotations, current.GetAnnotations())
	maps.Copy(annotations, obj.GetAnnotations())
	if len(annotations) != 0 {
		next.SetAnnotations(annotations)
	}

	if !found {
		return c.Create(ctx, next)
	}
	if equality.Semantic.DeepEqual(next.Object, current.Object) {
		return nil
	}
	return c.Update(ctx, next)
}

// keepUnowned returns the spec old with the owned fields of spec and with those that spec
// sets. A field without omitempty is set when it differs from the one of an empty record.
func keepUnowned(obj client.Object, old, spec map[string]any, owned []string) (map[string]any, error) {
	empty, err := runtime.DefaultUnstructuredConverter.ToUnstructured(reflect.New(reflect.TypeOf(obj).Elem()).Interface())
	if err != nil {
		return nil, err
	}
	emptySpec, _ := empty["spec"].(map[string]any)
	out := maps.Clone(old)
	if out == nil {
		out = map[string]any{}
	}
	for _, field := range owned {
		delete(out, field)
	}
	for field, value := range spec {
		if slices.Contains(owned, field) || !equality.Semantic.DeepEqual(value, emptySpec[field]) {
			out[field] = value
		}
	}
	return out, nil
}

// keepGatewayExcluded adds the gateway to excludeIps, as the engine does. Without it the
// engine and the caller would rewrite the record forever.
func keepGatewayExcluded(spec map[string]any) {
	gateway, _ := spec["gateway"].(string)
	if gateway == "" {
		return
	}
	list, _ := spec["excludeIps"].([]any)
	excluded := make([]string, 0, len(list)+2)
	for _, v := range list {
		excluded = append(excluded, fmt.Sprint(v))
	}
	for ip := range strings.SplitSeq(gateway, ",") {
		if !slices.ContainsFunc(excluded, func(r string) bool { return util.ContainsIPs(r, ip) }) {
			excluded = append(excluded, ip)
		}
	}
	slices.Sort(excluded)
	out := make([]any, len(excluded))
	for i, v := range excluded {
		out[i] = v
	}
	spec["excludeIps"] = out
}

// DeleteRecord deletes the record with the name of obj, unless another object owns it.
func DeleteRecord(ctx context.Context, c client.Client, owner Owner, obj client.Object) error {
	if err := c.Get(ctx, client.ObjectKeyFromObject(obj), obj); err != nil {
		return client.IgnoreNotFound(err)
	}
	if obj.GetLabels()[netv1.LabelOwnerUID] != string(owner.UID) {
		return nil
	}
	uid := obj.GetUID()
	err := c.Delete(ctx, obj, client.Preconditions{UID: &uid})
	if k8serrors.IsNotFound(err) {
		return nil
	}
	return err
}
