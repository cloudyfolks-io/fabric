package privateip

import (
	"context"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"
	kubevirtv1 "kubevirt.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/ovs"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

// vmName is the virtual machine that the pod runs, or empty.
func vmName(pod *corev1.Pod) string {
	for _, owner := range pod.OwnerReferences {
		if owner.Kind == util.KindVirtualMachineInstance && strings.HasPrefix(owner.APIVersion, kubevirtv1.SchemeGroupVersion.Group+"/") {
			return owner.Name
		}
	}
	return ""
}

func holds(pip *netv1.PrivateIP, pod *corev1.Pod) bool {
	vm := vmName(pod)
	return slices.ContainsFunc(pip.Spec.Holders, func(h netv1.WorkloadRef) bool {
		if h.Kind == netv1.WorkloadVirtualMachine {
			return h.Name == vm
		}
		return h.Name == pod.Name
	})
}

// PortVIPs returns the addresses that the pod holds, by the name of the Subnet record. The
// engine puts them into the port security that it writes for the pod.
func PortVIPs(ctx context.Context, c client.Reader, pod *corev1.Pod) (map[string][]string, error) {
	list := &netv1.PrivateIPList{}
	if err := c.List(ctx, list, client.InNamespace(pod.Namespace)); err != nil {
		if meta.IsNoMatchError(err) {
			return nil, nil
		}
		return nil, err
	}
	out := map[string][]string{}
	for i := range list.Items {
		pip := &list.Items[i]
		// Not by generation: an edit of the holders must not take the address from those who
		// stay. Not only once accepted: the converter writes the addresses of what runs
		// before the controller looks at them.
		if !pip.DeletionTimestamp.IsZero() || meta.IsStatusConditionFalse(pip.Status.Conditions, netv1.ConditionAccepted) || !holds(pip, pod) {
			continue
		}
		pool, err := poolOf(ctx, c, pip)
		if err != nil {
			return nil, err
		}
		if pool != "" {
			out[pool] = append(out[pool], pip.Status.Addresses...)
		}
	}
	return out, nil
}

// Programmed returns the addresses whose virtual port has the port of a pod as a parent. It
// says what a pod holds while its PrivateIPs cannot be read, or nothing may change. isVip
// names the ports that an earlier release made, which no PrivateIP has taken yet.
func Programmed(nb ovs.NbClient, pool, port string, isVip func(string) (bool, error)) ([]string, error) {
	ports, err := nb.ListLogicalSwitchPorts(false, map[string]string{switchKey: pool}, func(lsp *ovnnb.LogicalSwitchPort) bool {
		return lsp.Type == "virtual" && slices.Contains(splitList(lsp.Options[parentsKey]), port)
	})
	if err != nil {
		return nil, err
	}
	var out []string
	for _, lsp := range ports {
		if _, owned := ownerOf(&lsp); !owned {
			// A legacy object can require an API read. Keep it outside
			// the OVN cache predicate and never return a partial set.
			ok, err := isVip(lsp.Name)
			if err != nil {
				return nil, err
			}
			if !ok {
				continue
			}
		}
		out = append(out, lsp.Options[virtualIP])
	}
	slices.Sort(out)
	return out, nil
}

// poolOf is the name of the record of the Subnet of pip, empty while there is none.
func poolOf(ctx context.Context, c client.Reader, pip *netv1.PrivateIP) (string, error) {
	subnet := &netv1.Subnet{}
	if err := c.Get(ctx, types.NamespacedName{Namespace: pip.Namespace, Name: pip.Spec.SubnetRef.Name}, subnet); err != nil {
		return "", client.IgnoreNotFound(err)
	}
	return subnet.Status.OVNName, nil
}
