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
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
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

// MayForward says whether a workload of the Subnet may be the next hop of a static route
// of a Network of the namespace. Its port then sends from any address, so both belong to
// that namespace and no other may use the Subnet.
func MayForward(namespace string, subnet *netv1.Subnet) bool {
	from := subnet.Spec.AllowedNamespaces.From
	return subnet.Namespace == namespace && (from == "" || from == netv1.NamespacesFromSame)
}

// MayUseSecurityGroup checks the group on one interface. A tenant can
// use a platform group's rules only on a Subnet owned by that platform.
func MayUseSecurityGroup(cfg Config, podNS, groupNS, subnetNS string) bool {
	return groupNS == podNS || (slices.Contains(cfg.PlatformNamespaces, groupNS) &&
		(slices.Contains(cfg.PlatformNamespaces, podNS) || groupNS == subnetNS))
}

// MayAttach says whether pods of podNS may attach to the Subnet.
func MayAttach(ctx context.Context, c client.Reader, cfg Config, podNS string, s *netv1.Subnet) (bool, error) {
	if slices.Contains(cfg.PlatformNamespaces, podNS) {
		return true, nil
	}
	return Permitted(ctx, c, s.Namespace, s.Spec.AllowedNamespaces, podNS)
}

// AttachableSubnet returns the current owner of a switch that the workload
// namespace may use. A retained IP alone does not grant access to a switch.
func AttachableSubnet(ctx context.Context, c client.Reader, cfg Config, namespace string, record *fabricv1.Subnet) (*netv1.Subnet, error) {
	l := record.Labels
	key := types.NamespacedName{Namespace: l[netv1.LabelOwnerNamespace], Name: l[netv1.LabelOwnerName]}
	if l[netv1.LabelOwnerKind] != "Subnet" || key.Namespace == "" || key.Name == "" {
		return nil, nil
	}
	subnet := &netv1.Subnet{}
	if err := c.Get(ctx, key, subnet); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	if OVNName(subnet, subnet.Status.OVNName, netv1.RecordName) != record.Name {
		return nil, nil
	}
	if permitted, err := MayAttach(ctx, c, cfg, namespace, subnet); err != nil || !permitted {
		return nil, err
	}
	return subnet, nil
}
