package netapi

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"

	"k8s.io/apimachinery/pkg/api/equality"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
)

// FieldOwner is the field manager of the records.
const FieldOwner = "fabric-netapi"

// ErrRecordTaken says that a record belongs to another public object. The caller refuses
// its object with ReasonConflict.
var ErrRecordTaken = errors.New("the record belongs to another object")

// ApplyRecord writes a record of owner with server-side apply. obj holds only what the
// caller owns. A field of the spec that the type serialises also when empty is not sent
// when empty, so it stays with its writer, or goes when the caller set it before.
// A record without an owner is taken over, one of another object is ErrRecordTaken. The
// owner is compared by name, because an object restored from a backup has another UID.
func ApplyRecord(ctx context.Context, c client.Client, owner Owner, obj client.Object) error {
	gvk, err := apiutil.GVKForObject(obj, c.Scheme())
	if err != nil {
		return err
	}
	current := &metav1.PartialObjectMetadata{}
	current.SetGroupVersionKind(gvk)
	if err := c.Get(ctx, client.ObjectKeyFromObject(obj), current); client.IgnoreNotFound(err) != nil {
		return err
	}
	takeOver := ""
	if l := current.Labels; l[netv1.LabelOwnerUID] == "" {
		takeOver = current.ResourceVersion
	} else if l[netv1.LabelOwnerKind] != owner.Kind || l[netv1.LabelOwnerNamespace] != owner.Namespace || l[netv1.LabelOwnerName] != owner.Name {
		return fmt.Errorf("record %s %s: %w", gvk.Kind, obj.GetName(), ErrRecordTaken)
	}

	labels := map[string]string{}
	maps.Copy(labels, obj.GetLabels())
	labels[netv1.LabelOwnerKind] = owner.Kind
	labels[netv1.LabelOwnerNamespace] = owner.Namespace
	labels[netv1.LabelOwnerName] = owner.Name
	labels[netv1.LabelOwnerUID] = string(owner.UID)
	obj.SetLabels(labels)

	content, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
	if err != nil {
		return fmt.Errorf("convert record %s %s: %w", gvk.Kind, obj.GetName(), err)
	}
	if err := dropEmptySpec(obj, content); err != nil {
		return fmt.Errorf("convert record %s %s: %w", gvk.Kind, obj.GetName(), err)
	}
	u := &unstructured.Unstructured{Object: content}
	u.SetGroupVersionKind(gvk)
	// A typed object carries an empty status and creation time, which the caller does not own.
	unstructured.RemoveNestedField(u.Object, "status")
	unstructured.RemoveNestedField(u.Object, "metadata", "creationTimestamp")
	if takeOver != "" {
		// Of two objects that take over the same record at once, one gets a conflict.
		u.SetResourceVersion(takeOver)
	}
	return c.Apply(ctx, client.ApplyConfigurationFromUnstructured(u), client.FieldOwner(FieldOwner), client.ForceOwnership)
}

// dropEmptySpec takes out of content what the empty object of the type of obj has in its
// spec too: those are the fields without omitempty, such as spec.bfdPort of a Vpc.
func dropEmptySpec(obj client.Object, content map[string]any) error {
	empty, err := runtime.DefaultUnstructuredConverter.ToUnstructured(reflect.New(reflect.TypeOf(obj).Elem()).Interface())
	if err != nil {
		return err
	}
	emptySpec, _ := empty["spec"].(map[string]any)
	spec, _ := content["spec"].(map[string]any)
	for field, value := range emptySpec {
		if equality.Semantic.DeepEqual(spec[field], value) {
			delete(spec, field)
		}
	}
	return nil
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
