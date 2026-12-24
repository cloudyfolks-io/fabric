package controller

import (
	"context"
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

// The addresses of a Service are durable in status.loadBalancer.ingress. Services that
// share an address have one claim, held by the first of them by key.

func init() {
	netapi.RegisterRestorer(restoreServiceClaims)
}

func serviceClaimKey(key string) string {
	return "Service/" + key
}

func ingressIPs(svc *corev1.Service) []string {
	var ips []string
	for _, ingress := range svc.Status.LoadBalancer.Ingress {
		if ingress.IP != "" {
			ips = append(ips, ingress.IP)
		}
	}
	return ips
}

// serviceAddresses also counts the addresses that are programmed and not yet in the status.
func serviceAddresses(svc *corev1.Service) []string {
	ips := splitAnnotationIPs(svc.Annotations[util.RouterLBRuleVipsAnnotation])
	for _, ip := range ingressIPs(svc) {
		if !slices.Contains(ips, ip) {
			ips = append(ips, ip)
		}
	}
	return ips
}

func servedByOvnLb(svc *corev1.Service) bool {
	return meta.FindStatusCondition(svc.Status.Conditions, ovnLbSvcReadyCondition) != nil
}

func intersects(a, b []string) bool {
	return slices.ContainsFunc(a, func(ip string) bool { return slices.Contains(b, ip) })
}

// claimServiceAddresses returns the addresses of the Service in the network and holds them
// in IPAM. It keeps the ones of the status, else takes those of a Service that shares with
// it, else the requested ones, else new ones.
func (c *Controller) claimServiceAddresses(ctx context.Context, svc *corev1.Service, network *netv1.ExternalNetwork, requested []string) ([]string, error) {
	claimed, err := c.claimedOvnLbServices()
	if err != nil {
		return nil, err
	}
	others := slices.DeleteFunc(claimed, func(o *corev1.Service) bool { return o.UID == svc.UID })
	sharedKey := svc.Annotations[util.LoadBalancerSharedIPAnnotation]
	shares := func(o *corev1.Service) bool {
		return sharedKey != "" && o.Annotations[util.LoadBalancerSharedIPAnnotation] == sharedKey
	}
	key := cache.MetaObjectToName(svc).String()
	pool := network.Status.OVNName

	want := ingressIPs(svc)
	if slices.ContainsFunc(others, func(o *corev1.Service) bool { return !shares(o) && intersects(want, serviceAddresses(o)) }) {
		c.serviceAddressClaims.Release(pool, serviceClaimKey(key))
		want = nil
	}
	if len(want) == 0 {
		for _, o := range others {
			ips := serviceAddresses(o)
			if !shares(o) || len(ips) == 0 || !networkContains(network, ips) {
				continue
			}
			if servicePortsOverlap(svc.Spec.Ports, o.Spec.Ports) {
				return nil, &netapi.Refusal{Reason: netv1.ReasonConflict, Message: fmt.Sprintf("cannot share ip with service %s: port/protocol overlap", cache.MetaObjectToName(o))}
			}
			want = ips
			break
		}
	}
	if len(want) == 0 {
		want = requested
	}

	holder := key
	var users []string
	for _, o := range others {
		if intersects(want, serviceAddresses(o)) {
			if !shares(o) {
				return nil, &netapi.Refusal{Reason: netv1.ReasonAddressInUse, Message: fmt.Sprintf("requested ip is in use by service %s", cache.MetaObjectToName(o))}
			}
			users = append(users, cache.MetaObjectToName(o).String())
			holder = min(holder, users[len(users)-1])
		}
	}
	for _, user := range append(users, key) {
		if user != holder {
			c.serviceAddressClaims.Release(pool, serviceClaimKey(user))
		}
	}
	claim, err := c.serviceAddressClaims.Claim(ctx, netapi.Claim{Pool: pool, Key: serviceClaimKey(holder), Addresses: want})
	if err != nil {
		return nil, err
	}
	return claim.Addresses, nil
}

// releaseServiceAddresses gives the addresses of a released Service back. What other
// Services still use stays claimed by the first of them.
func (c *Controller) releaseServiceAddresses(ctx context.Context, rel *ovnLbSvcRelease, remaining []string) error {
	networks, err := addressNetworks(ctx, c.externalNetworks)
	if err != nil {
		return err
	}
	for _, network := range networks {
		pool := network.Status.OVNName
		if pool == "" {
			continue
		}
		c.serviceAddressClaims.Release(pool, serviceClaimKey(rel.key))
		if len(remaining) == 0 || len(rel.vips) == 0 || !networkContains(network, rel.vips) {
			continue
		}
		claim := netapi.Claim{Pool: pool, Key: serviceClaimKey(slices.Min(remaining)), Addresses: rel.vips}
		if _, err := c.serviceAddressClaims.Claim(ctx, claim); err != nil {
			return fmt.Errorf("keep %s claimed: %w", strings.Join(rel.vips, ","), err)
		}
	}
	return nil
}

func restoreServiceClaims(ctx context.Context, reader client.Reader) ([]netapi.Claim, error) {
	services := &corev1.ServiceList{}
	if err := reader.List(ctx, services); err != nil {
		return nil, fmt.Errorf("list services: %w", err)
	}
	served := slices.DeleteFunc(services.Items, func(svc corev1.Service) bool {
		return !isOvnLbSvc(&svc, true) || !servedByOvnLb(&svc) || len(ingressIPs(&svc)) == 0
	})
	if len(served) == 0 {
		return nil, nil
	}
	networks, err := addressNetworks(ctx, reader)
	if meta.IsNoMatchError(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	slices.SortFunc(served, func(a, b corev1.Service) int {
		return strings.Compare(cache.MetaObjectToName(&a).String(), cache.MetaObjectToName(&b).String())
	})

	var claims []netapi.Claim
	taken := map[string]bool{}
	for _, svc := range served {
		current := ingressIPs(&svc)
		i := slices.IndexFunc(networks, func(n *netv1.ExternalNetwork) bool {
			return n.Status.OVNName != "" && networkContains(n, current)
		})
		if i < 0 {
			continue
		}
		pool := networks[i].Status.OVNName
		free := slices.DeleteFunc(current, func(ip string) bool { return taken[pool+"/"+ip] })
		if len(free) == 0 {
			continue
		}
		for _, ip := range free {
			taken[pool+"/"+ip] = true
		}
		claims = append(claims, netapi.Claim{Pool: pool, Key: serviceClaimKey(cache.MetaObjectToName(&svc).String()), Addresses: free})
	}
	return claims, nil
}
