package egressgateway

import (
	"context"
	"fmt"
	"net/netip"
	"slices"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/feature/egress"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
)

const controllerName = "egressgateway"

func init() {
	netapi.RegisterContributor(controllerName, contribute, &netv1.EgressGateway{}, &corev1.Namespace{})
	netapi.RegisterRestorer(restoreClaims)
}

// selects says whether the gateway is meant for the Network and can reach it.
func selects(g *netv1.EgressGateway, namespaceLabels labels.Set, n *netv1.Network) (bool, error) {
	if !g.DeletionTimestamp.IsZero() || g.Status.RouterAddress == "" || g.Spec.NetworkSelector == nil ||
		n.Spec.InternetAccess == netv1.InternetAccessPrivate ||
		len(egress.Sources(n.Spec.CIDRs, n.Status.DedicatedSources)) == 0 ||
		!slices.ContainsFunc(n.Status.SharedServices, func(a netv1.SharedServicesAttachment) bool { return a.ExternalNetwork == g.Spec.ViaRef.Name }) {
		return false, nil
	}
	selector, err := metav1.LabelSelectorAsSelector(g.Spec.NetworkSelector)
	if err != nil {
		return false, fmt.Errorf("networkSelector of EgressGateway %s: %w", g.Name, err)
	}
	return selector.Matches(namespaceLabels), nil
}

// serving returns the gateway of the Network: the oldest one that selects it.
func serving(gateways []netv1.EgressGateway, namespaceLabels labels.Set, n *netv1.Network) *netv1.EgressGateway {
	var oldest *netv1.EgressGateway
	for i := range gateways {
		g := &gateways[i]
		// A selector that cannot be read selects nothing; its gateway reports it.
		if ok, _ := selects(g, namespaceLabels, n); ok && (oldest == nil || netapi.Older(g, oldest)) {
			oldest = g
		}
	}
	return oldest
}

// contribute leads a Network to the egress router of its gateway.
func contribute(ctx context.Context, c client.Reader, n *netv1.Network) (netapi.RouterParts, error) {
	gateways := &netv1.EgressGatewayList{}
	if err := c.List(ctx, gateways); err != nil {
		if meta.IsNoMatchError(err) {
			err = nil
		}
		return netapi.RouterParts{}, err
	}
	if len(gateways.Items) == 0 {
		return netapi.RouterParts{}, nil
	}
	ns := &corev1.Namespace{}
	if err := c.Get(ctx, types.NamespacedName{Name: n.Namespace}, ns); err != nil {
		return netapi.RouterParts{}, client.IgnoreNotFound(err)
	}
	g := serving(gateways.Items, ns.Labels, n)
	if g == nil {
		return netapi.RouterParts{}, nil
	}
	nextHop, err := netip.ParseAddr(g.Status.RouterAddress)
	if err != nil {
		return netapi.RouterParts{}, fmt.Errorf("routerAddress of EgressGateway %s: %w", g.Name, err)
	}
	parts := netapi.RouterParts{
		PolicyRoutes: egress.PolicyRoutes(egress.Sources(n.Spec.CIDRs, n.Status.DedicatedSources), n.Status.DedicatedSources, nextHop),
		Egress:       netv1.EgressShared,
	}
	// A router with a way to an ExternalNetwork has a default route already.
	if len(n.Spec.ExternalNetworkRefs) == 0 && !slices.ContainsFunc(n.Status.ExternalAddresses, func(a netv1.ExternalAddress) bool {
		return a.ExternalNetwork != g.Spec.ViaRef.Name
	}) {
		parts.StaticRoutes = []fabricv1.StaticRoute{egress.DefaultRoute(nextHop)}
	}
	return parts, nil
}

// restoreClaims gives IPAM the pool addresses that the gateways hold. The status names
// them, not the spec or a condition: a spec that was never claimed can name the address of
// another object, and IPAM does not start on two claims of one address.
func restoreClaims(ctx context.Context, c client.Reader) ([]netapi.Claim, error) {
	gateways := &netv1.EgressGatewayList{}
	if err := c.List(ctx, gateways); err != nil {
		if meta.IsNoMatchError(err) {
			err = nil
		}
		return nil, err
	}
	var claims []netapi.Claim
	for _, g := range gateways.Items {
		if len(g.Status.Addresses) == 0 {
			continue
		}
		external := &netv1.ExternalNetwork{}
		if err := c.Get(ctx, types.NamespacedName{Name: g.Spec.ExternalNetworkRef.Name}, external); err != nil {
			if client.IgnoreNotFound(err) != nil {
				return nil, err
			}
			continue
		}
		if external.Status.OVNName == "" {
			continue
		}
		for _, address := range g.Status.Addresses {
			claims = append(claims, claimOf(external.Status.OVNName, g.Name, address))
		}
	}
	return claims, nil
}

func claimOf(pool, gateway, address string) netapi.Claim {
	return netapi.Claim{Pool: pool, Key: "EgressGateway//" + gateway + "/" + address, Addresses: []string{address}}
}
