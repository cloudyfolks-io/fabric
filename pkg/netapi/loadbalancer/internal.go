package loadbalancer

import (
	"context"
	"fmt"
	"slices"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
)

func init() { netapi.RegisterRestorer(restoreFrontends) }

// internalSubnet is where the address of an internal frontend is.
type internalSubnet struct {
	namespace     string
	logicalSwitch string // empty while the Subnet is not programmed
	router        string // empty while the Network is not programmed
}

func subnetKey(lb *netv1.LoadBalancer) types.NamespacedName {
	ref := lb.Spec.Frontend.Internal.SubnetRef
	if ref.Namespace == "" {
		ref.Namespace = lb.Namespace
	}
	return types.NamespacedName{Namespace: ref.Namespace, Name: ref.Name}
}

// frontendSubnet reads the Subnet and the Network of an internal frontend. Only platform
// namespaces name a Subnet of another namespace.
func frontendSubnet(ctx context.Context, c client.Reader, d *netapi.Deps, lb *netv1.LoadBalancer) (internalSubnet, error) {
	key := subnetKey(lb)
	out := internalSubnet{namespace: key.Namespace}
	if key.Namespace != lb.Namespace && !slices.Contains(d.Config().PlatformNamespaces, lb.Namespace) {
		return out, &netapi.Refusal{Reason: netv1.ReasonNotPermitted, Message: "only platform namespaces use a Subnet of another namespace"}
	}
	subnet := &netv1.Subnet{}
	if err := c.Get(ctx, key, subnet); err != nil {
		if client.IgnoreNotFound(err) != nil {
			return out, err
		}
		return out, &netapi.Refusal{Reason: netv1.ReasonRefNotFound, Message: "Subnet " + key.Name + " does not exist"}
	}
	if subnet.Status.OVNName == "" || meta.IsStatusConditionFalse(subnet.Status.Conditions, netv1.ConditionAccepted) {
		return out, nil
	}
	out.logicalSwitch = subnet.Status.OVNName

	ref := subnet.Spec.NetworkRef
	if ref.Namespace == "" {
		ref.Namespace = subnet.Namespace
	}
	network := &netv1.Network{}
	if err := c.Get(ctx, types.NamespacedName{Namespace: ref.Namespace, Name: ref.Name}, network); err != nil {
		return out, client.IgnoreNotFound(err)
	}
	out.router = network.Status.OVNName
	return out, nil
}

func frontendClaimKey(lb *netv1.LoadBalancer) string {
	return "LoadBalancer/" + lb.Namespace + "/" + lb.Name
}

// internalFrontend claims the address of an internal frontend and returns it with the
// router of its Subnet. It returns nothing while the Subnet is not programmed. The status
// is the claim, so it is written before the address is used.
func internalFrontend(ctx context.Context, c client.Client, d *netapi.Deps, lb *netv1.LoadBalancer) ([]string, string, error) {
	front, err := frontendSubnet(ctx, c, d, lb)
	if err != nil || front.router == "" {
		return nil, "", err
	}
	address := lb.Status.Address
	if address == "" {
		address = lb.Spec.Frontend.Internal.Address
	}
	claim := netapi.Claim{Pool: front.logicalSwitch, Key: frontendClaimKey(lb)}
	if address != "" {
		claim.Addresses = []string{address}
	}
	if claim, err = d.Addresses.Claim(ctx, claim); err != nil {
		return nil, "", err
	}
	// A dual stack Subnet gives one address of each family; the frontend has one.
	if address == "" {
		address = claim.Addresses[0]
	}
	if lb.Status.Address != address {
		before := lb.DeepCopy()
		lb.Status.Address = address
		if err := c.Status().Patch(ctx, lb, client.MergeFrom(before)); err != nil {
			return nil, "", fmt.Errorf("keep the address of the frontend: %w", err)
		}
	}
	return []string{address}, front.router, nil
}

// releaseInternal gives the address of an internal frontend back.
func releaseInternal(ctx context.Context, c client.Reader, d *netapi.Deps, lb *netv1.LoadBalancer) error {
	subnet := &netv1.Subnet{}
	if err := c.Get(ctx, subnetKey(lb), subnet); err != nil {
		// The pool goes with its Subnet.
		return client.IgnoreNotFound(err)
	}
	d.Addresses.Release(netapi.OVNName(subnet, subnet.Status.OVNName, netv1.RecordName), frontendClaimKey(lb))
	return nil
}

func restoreFrontends(ctx context.Context, c client.Reader) ([]netapi.Claim, error) {
	var list netv1.LoadBalancerList
	if err := c.List(ctx, &list); err != nil {
		if meta.IsNoMatchError(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("list the load balancers: %w", err)
	}
	var claims []netapi.Claim
	for i := range list.Items {
		lb := &list.Items[i]
		if lb.Spec.Frontend.Internal == nil || lb.Status.Address == "" {
			continue
		}
		subnet := &netv1.Subnet{}
		if err := c.Get(ctx, subnetKey(lb), subnet); err != nil {
			if client.IgnoreNotFound(err) != nil {
				return nil, err
			}
			continue
		}
		claims = append(claims, netapi.Claim{
			Pool:      netapi.OVNName(subnet, subnet.Status.OVNName, netv1.RecordName),
			Key:       frontendClaimKey(lb),
			Addresses: []string{lb.Status.Address},
		})
	}
	return claims, nil
}
