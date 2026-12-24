package netapi

import (
	"context"
	"fmt"
	"slices"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
)

// Permitted says whether objects of userNS may use an object of ownerNS. A cluster object
// has no namespace, so Same permits nobody.
func Permitted(ctx context.Context, c client.Reader, ownerNS string, a netv1.AllowedNamespaces, userNS string) (bool, error) {
	switch a.From {
	case netv1.NamespacesFromAll:
		return true, nil
	case netv1.NamespacesFromSelector:
		selector, err := metav1.LabelSelectorAsSelector(a.Selector)
		if err != nil {
			return false, fmt.Errorf("allowedNamespaces selector: %w", err)
		}
		ns := &corev1.Namespace{}
		if err := c.Get(ctx, types.NamespacedName{Name: userNS}, ns); err != nil {
			return false, client.IgnoreNotFound(err)
		}
		return selector.Matches(labels.Set(ns.Labels)), nil
	default:
		return ownerNS == userNS, nil
	}
}

// MayAttach says whether pods of podNS may attach to the Subnet.
func MayAttach(ctx context.Context, c client.Reader, cfg Config, podNS string, s *netv1.Subnet) (bool, error) {
	if slices.Contains(cfg.PlatformNamespaces, podNS) {
		return true, nil
	}
	return Permitted(ctx, c, s.Namespace, s.Spec.AllowedNamespaces, podNS)
}
