package elasticip

import (
	"context"
	"fmt"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
)

const kind = "ElasticIP"

func claimKey(eip *netv1.ElasticIP) string {
	return kind + "/" + eip.Namespace + "/" + eip.Name
}

// restore returns the addresses that ElasticIPs hold in their status.
func restore(ctx context.Context, reader client.Reader) ([]netapi.Claim, error) {
	var eips netv1.ElasticIPList
	if err := reader.List(ctx, &eips); err != nil {
		if meta.IsNoMatchError(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("list ElasticIPs: %w", err)
	}
	var networks netv1.ExternalNetworkList
	if err := reader.List(ctx, &networks); err != nil {
		return nil, fmt.Errorf("list ExternalNetworks: %w", err)
	}
	pools := map[string]string{}
	for _, n := range networks.Items {
		// A converted or restored network has no status yet. This is the name that the
		// ExternalNetwork controller gives its record.
		pools[n.Name] = netapi.OVNName(&n, n.Status.OVNName, func(_, name string) string { return name })
	}
	var claims []netapi.Claim
	for _, eip := range eips.Items {
		if pool := pools[eip.Status.ExternalNetwork]; pool != "" && len(eip.Status.Addresses) != 0 {
			claims = append(claims, netapi.Claim{Pool: pool, Key: claimKey(&eip), Addresses: eip.Status.Addresses})
		}
	}
	return claims, nil
}

// externalNetwork is where the address of the ElasticIP comes from.
func (r *reconciler) externalNetwork(ctx context.Context, eip *netv1.ElasticIP) (*netv1.ExternalNetwork, error) {
	name := eip.Status.ExternalNetwork
	if name == "" && eip.Spec.ExternalNetworkRef != nil {
		name = eip.Spec.ExternalNetworkRef.Name
	}
	if name == "" {
		var list netv1.ExternalNetworkList
		if err := r.client.List(ctx, &list); err != nil {
			return nil, err
		}
		var fallback *netv1.ExternalNetwork
		for i := range list.Items {
			n := &list.Items[i]
			if n.Spec.Default && addressPurpose(n) && (fallback == nil || netapi.Older(n, fallback)) {
				fallback = n
			}
		}
		if fallback == nil {
			return nil, refusal(netv1.ReasonRefNotFound, "there is no default ExternalNetwork")
		}
		return fallback, nil
	}
	n := &netv1.ExternalNetwork{}
	if err := r.client.Get(ctx, types.NamespacedName{Name: name}, n); err != nil {
		return nil, notFound(err, "there is no ExternalNetwork "+name)
	}
	return n, nil
}

func addressPurpose(n *netv1.ExternalNetwork) bool {
	return n.Spec.Purpose == "" || n.Spec.Purpose == netv1.PurposeAddresses
}

// claim takes the address of the ElasticIP into IPAM. An address in the status never
// changes, so only a new one is checked.
func (r *reconciler) claim(ctx context.Context, eip *netv1.ElasticIP, n *netv1.ExternalNetwork) error {
	wanted := eip.Status.Addresses
	if len(wanted) == 0 {
		if !addressPurpose(n) {
			return refusal(netv1.ReasonInvalid, "the ExternalNetwork %s has the purpose %s", n.Name, n.Spec.Purpose)
		}
		permitted, err := netapi.Permitted(ctx, r.client, "", n.Spec.AllowedNamespaces, eip.Namespace)
		if err != nil {
			return err
		}
		if !permitted {
			return refusal(netv1.ReasonNotPermitted, "the ExternalNetwork %s does not allow the namespace %s", n.Name, eip.Namespace)
		}
		if eip.Spec.Address != "" {
			if err := netapi.CheckExternalAddress(n, eip.Spec.Address); err != nil {
				return err
			}
			wanted = []string{eip.Spec.Address}
		}
	}
	if n.Status.OVNName == "" {
		return pending("the ExternalNetwork %s is not programmed yet", n.Name)
	}
	claim, err := r.deps.Addresses.Claim(ctx, netapi.Claim{Pool: n.Status.OVNName, Key: claimKey(eip), Addresses: wanted})
	if err != nil {
		return err
	}
	if len(eip.Status.Addresses) == 0 {
		eip.Status.Addresses = claim.Addresses
	}
	eip.Status.ExternalNetwork = n.Name
	return nil
}
