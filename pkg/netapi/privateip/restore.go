package privateip

import (
	"context"

	"k8s.io/apimachinery/pkg/api/meta"
	"sigs.k8s.io/controller-runtime/pkg/client"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
)

func init() {
	netapi.RegisterRestorer(restore)
}

func restore(ctx context.Context, c client.Reader) ([]netapi.Claim, error) {
	list := &netv1.PrivateIPList{}
	if err := c.List(ctx, list); err != nil {
		if meta.IsNoMatchError(err) {
			return nil, nil
		}
		return nil, err
	}
	var claims []netapi.Claim
	for i := range list.Items {
		pip := &list.Items[i]
		if len(pip.Status.Addresses) == 0 {
			continue
		}
		pool, err := poolOf(ctx, c, pip)
		if err != nil {
			return nil, err
		}
		if pool != "" {
			claims = append(claims, netapi.Claim{Pool: pool, Key: claimKey(pip.Namespace, pip.Name), Addresses: pip.Status.Addresses, MAC: pip.Status.MAC})
		}
	}
	return claims, nil
}
