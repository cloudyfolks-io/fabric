package netapi

import (
	"context"
	"slices"

	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
)

// ClusterNetwork is the Network that stands for the router of the cluster. Fabric
// makes it, so that Subnets of the platform can be on that router.
var ClusterNetwork = types.NamespacedName{Namespace: ConfigMapNamespace, Name: "default"}

// MayJoinNetwork says whether Subnets of the namespace may be in the Network.
func MayJoinNetwork(ctx context.Context, c client.Reader, cfg Config, network *netv1.Network, namespace string) (bool, error) {
	if client.ObjectKeyFromObject(network) == ClusterNetwork && slices.Contains(cfg.PlatformNamespaces, namespace) {
		return true, nil
	}
	return Permitted(ctx, c, network.Namespace, network.Spec.AllowedNamespaces, namespace)
}
