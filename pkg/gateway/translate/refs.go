package translate

import (
	"slices"

	"k8s.io/apimachinery/pkg/types"
	gwv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// granted says whether a ReferenceGrant of the target's namespace lets objects of the kind and
// namespace name the core object target.
func (t *translation) granted(fromKind, fromNamespace, toKind string, target types.NamespacedName) bool {
	for _, g := range t.in.ReferenceGrants {
		if g.Namespace != target.Namespace {
			continue
		}
		from := slices.ContainsFunc(g.Spec.From, func(f gwv1.ReferenceGrantFrom) bool {
			return f.Group == gwv1.GroupName && string(f.Kind) == fromKind && string(f.Namespace) == fromNamespace
		})
		to := slices.ContainsFunc(g.Spec.To, func(to gwv1.ReferenceGrantTo) bool {
			return to.Group == "" && string(to.Kind) == toKind && (to.Name == nil || string(*to.Name) == target.Name)
		})
		if from && to {
			return true
		}
	}
	return false
}
