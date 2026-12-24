package netapi

import (
	"context"
	"fmt"

	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
)

// FieldOwner is the field manager of the records.
const FieldOwner = "fabric-netapi"

// ApplyRecord writes a record of owner with server-side apply. obj holds only what the
// caller owns.
func ApplyRecord(ctx context.Context, c client.Client, owner Owner, obj client.Object) error {
	gvk, err := apiutil.GVKForObject(obj, c.Scheme())
	if err != nil {
		return err
	}
	labels := map[string]string{}
	for k, v := range obj.GetLabels() {
		labels[k] = v
	}
	labels[netv1.LabelOwnerKind] = owner.Kind
	labels[netv1.LabelOwnerNamespace] = owner.Namespace
	labels[netv1.LabelOwnerName] = owner.Name
	labels[netv1.LabelOwnerUID] = string(owner.UID)
	obj.SetLabels(labels)

	content, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
	if err != nil {
		return fmt.Errorf("convert record %s %s: %w", gvk.Kind, obj.GetName(), err)
	}
	u := &unstructured.Unstructured{Object: content}
	u.SetGroupVersionKind(gvk)
	// A typed object carries an empty status and creation time, which the caller does not own.
	unstructured.RemoveNestedField(u.Object, "status")
	unstructured.RemoveNestedField(u.Object, "metadata", "creationTimestamp")
	return c.Apply(ctx, client.ApplyConfigurationFromUnstructured(u), client.FieldOwner(FieldOwner), client.ForceOwnership)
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
