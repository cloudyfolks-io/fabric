package netconvert

import (
	"context"
	"fmt"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
)

// GoneResources are the kinds of the engine that the public API replaces.
var GoneResources = []string{
	"loadbalancers", "switch-lb-rules", "router-lb-rules", "ovn-snat-rules", "ovn-dnat-rules", "ovn-fips",
	"ovn-eips", "vips", "loadbalancer-pools",
}

// Removed says what Cleanup did with one kind.
type Removed struct {
	CRD     string
	Objects int
}

// Cleanup removes the finalizers of the objects of the gone kinds and then their CRDs, with
// which the objects go. No controller of those kinds runs any more, so nothing else
// changes. Without confirm it only says what it would do.
func Cleanup(ctx context.Context, c client.Client, confirm bool) ([]Removed, error) {
	var out []Removed
	for _, resource := range GoneResources {
		crd := &apiextensionsv1.CustomResourceDefinition{}
		name := resource + "." + fabricv1.SchemeGroupVersion.Group
		if err := c.Get(ctx, client.ObjectKey{Name: name}, crd); apierrors.IsNotFound(err) {
			continue
		} else if err != nil {
			return out, err
		}
		version := ""
		for _, v := range crd.Spec.Versions {
			if v.Storage {
				version = v.Name
			}
		}
		list := &unstructured.UnstructuredList{}
		list.SetGroupVersionKind(schema.GroupVersionKind{Group: crd.Spec.Group, Version: version, Kind: crd.Spec.Names.ListKind})
		if err := c.List(ctx, list); err != nil {
			return out, fmt.Errorf("list %s: %w", resource, err)
		}
		out = append(out, Removed{CRD: name, Objects: len(list.Items)})
		if !confirm {
			continue
		}
		for i := range list.Items {
			item := &list.Items[i]
			if len(item.GetFinalizers()) == 0 {
				continue
			}
			patch := client.MergeFrom(item.DeepCopy())
			item.SetFinalizers(nil)
			if err := c.Patch(ctx, item, patch); client.IgnoreNotFound(err) != nil {
				return out, fmt.Errorf("remove the finalizers of %s %s: %w", resource, item.GetName(), err)
			}
		}
		if err := c.Delete(ctx, crd); client.IgnoreNotFound(err) != nil {
			return out, fmt.Errorf("delete the CRD %s: %w", name, err)
		}
	}
	return out, nil
}
