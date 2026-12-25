package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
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

// A Service that moves holds its next address under this key until the old one is given up.
func serviceMoveKey(key string) string {
	return serviceClaimKey(key) + "/next"
}

func (c *Controller) otherOvnLbServices(svc *corev1.Service) ([]*corev1.Service, error) {
	claimed, err := c.claimedOvnLbServices()
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(claimed, func(o *corev1.Service) bool { return o.UID == svc.UID }), nil
}

func sharesAddress(svc, other *corev1.Service) bool {
	key := svc.Annotations[util.LoadBalancerSharedIPAnnotation]
	return key != "" && other.Annotations[util.LoadBalancerSharedIPAnnotation] == key
}

// serviceAddressUsers returns the other Services that use one of the addresses, and
// refuses when the Service cannot use it with them.
func serviceAddressUsers(svc *corev1.Service, others []*corev1.Service, ips []string) ([]string, error) {
	var users []string
	for _, o := range others {
		if !intersects(ips, serviceAddresses(o)) {
			continue
		}
		name := cache.MetaObjectToName(o).String()
		if !sharesAddress(svc, o) {
			return nil, &netapi.Refusal{Reason: netv1.ReasonAddressInUse, Message: fmt.Sprintf("ip %s is in use by service %s", strings.Join(ips, ","), name)}
		}
		if servicePortsOverlap(svc.Spec.Ports, o.Spec.Ports) {
			return nil, &netapi.Refusal{Reason: netv1.ReasonConflict, Message: fmt.Sprintf("cannot share ip with service %s: port/protocol overlap", name)}
		}
		users = append(users, name)
	}
	return users, nil
}

// sharedServiceAddresses returns the addresses in the network of a Service that shares
// with this one.
func sharedServiceAddresses(svc *corev1.Service, network *netv1.ExternalNetwork, others []*corev1.Service, requested []string) ([]string, error) {
	for _, o := range others {
		ips := serviceAddresses(o)
		if !sharesAddress(svc, o) || len(ips) == 0 || !networkContains(network, ips) {
			continue
		}
		if slices.ContainsFunc(requested, func(ip string) bool { return !slices.Contains(ips, ip) }) {
			return nil, &netapi.Refusal{Reason: netv1.ReasonConflict, Message: fmt.Sprintf("requested ip %s differs from %s of service %s, which shares with this one",
				strings.Join(requested, ","), strings.Join(ips, ","), cache.MetaObjectToName(o))}
		}
		return ips, nil
	}
	return nil, nil
}

// holdServedAddresses takes the addresses of the other Services into IPAM before it
// hands out one: a Service that was not synced since the start may not have a claim.
func (c *Controller) holdServedAddresses(ctx context.Context, pool string, network *netv1.ExternalNetwork, others []*corev1.Service) error {
	for _, o := range others {
		ips := slices.DeleteFunc(serviceAddresses(o), func(ip string) bool { return !networkContains(network, []string{ip}) })
		if len(ips) == 0 {
			continue
		}
		key := cache.MetaObjectToName(o).String()
		if err := c.releaseServiceEipHolds(pool, ips); err != nil {
			return err
		}
		_, err := c.serviceAddressClaims.Claim(ctx, netapi.Claim{Pool: pool, Key: serviceClaimKey(key), Addresses: ips})
		var refusal *netapi.Refusal
		// a refusal says that somebody holds it, which is enough here
		if err != nil && !errors.As(err, &refusal) {
			return fmt.Errorf("hold %s of service %s: %w", strings.Join(ips, ","), key, err)
		}
	}
	return nil
}

// claimServiceAddresses returns the addresses of the Service in the network and holds them
// in IPAM. It keeps the ones of the status, else takes those of a Service that shares with
// it, else the requested ones, else new ones. It never replaces the ones of the status.
func (c *Controller) claimServiceAddresses(ctx context.Context, svc *corev1.Service, network *netv1.ExternalNetwork, requested []string) ([]string, error) {
	others, err := c.otherOvnLbServices(svc)
	if err != nil {
		return nil, err
	}
	key := cache.MetaObjectToName(svc).String()
	pool := network.Status.OVNName

	want := ingressIPs(svc)
	if len(want) == 0 {
		if want, err = sharedServiceAddresses(svc, network, others, requested); err != nil {
			return nil, err
		}
	}
	if len(want) == 0 {
		want = requested
	}
	users, err := serviceAddressUsers(svc, others, want)
	if err != nil {
		return nil, err
	}
	c.serviceAddressClaims.Release(pool, serviceMoveKey(key))

	holder := key
	if len(want) == 0 {
		if err = c.holdServedAddresses(ctx, pool, network, others); err != nil {
			return nil, err
		}
	} else {
		for _, user := range users {
			holder = min(holder, user)
		}
		for _, user := range append(users, key) {
			if user != holder {
				c.serviceAddressClaims.Release(pool, serviceClaimKey(user))
			}
		}
		if err = c.releaseServiceEipHolds(pool, want); err != nil {
			return nil, err
		}
	}
	claim, err := c.serviceAddressClaims.Claim(ctx, netapi.Claim{Pool: pool, Key: serviceClaimKey(holder), Addresses: want})
	if err != nil {
		return nil, err
	}
	if len(want) == 0 {
		if _, err = serviceAddressUsers(svc, others, claim.Addresses); err != nil {
			c.serviceAddressClaims.Release(pool, serviceClaimKey(holder))
			return nil, err
		}
	}
	return claim.Addresses, c.deleteServiceEips(pool, claim.Addresses)
}

// reserveServiceAddresses makes sure that a Service which leaves its address can have
// the next one. It changes nothing that the Service uses now.
func (c *Controller) reserveServiceAddresses(ctx context.Context, svc *corev1.Service, network *netv1.ExternalNetwork, requested []string) error {
	others, err := c.otherOvnLbServices(svc)
	if err != nil {
		return err
	}
	pool := network.Status.OVNName
	shared, err := sharedServiceAddresses(svc, network, others, requested)
	if err != nil {
		return err
	}
	users, err := serviceAddressUsers(svc, others, requested)
	if err != nil {
		return err
	}
	if len(shared) != 0 || len(users) != 0 {
		return nil
	}
	current := ingressIPs(svc)
	next := slices.DeleteFunc(slices.Clone(requested), func(ip string) bool { return slices.Contains(current, ip) })
	if len(requested) == 0 {
		if err = c.holdServedAddresses(ctx, pool, network, others); err != nil {
			return err
		}
	} else if len(next) == 0 {
		return nil
	}
	claim := netapi.Claim{Pool: pool, Key: serviceMoveKey(cache.MetaObjectToName(svc).String()), Addresses: next}
	_, err = c.serviceAddressClaims.Claim(ctx, claim)
	return err
}

func (c *Controller) releaseServiceReservation(ctx context.Context, key string) error {
	networks, err := addressNetworks(ctx, c.externalNetworks)
	if err != nil {
		return err
	}
	for _, network := range networks {
		c.serviceAddressClaims.Release(network.Status.OVNName, serviceMoveKey(key))
	}
	return nil
}

// Before the addresses of a Service were claims, each was an OvnEip that held it in IPAM.
func (c *Controller) serviceEips(pool string, ips []string) ([]*fabricv1.OvnEip, error) {
	requirement, err := labels.NewRequirement(util.LoadBalancerServiceLabel, selection.Exists, nil)
	if err != nil {
		return nil, err
	}
	eips, err := c.ovnEipsLister.List(labels.NewSelector().Add(*requirement))
	if err != nil {
		return nil, fmt.Errorf("list ovn eips: %w", err)
	}
	return slices.DeleteFunc(eips, func(eip *fabricv1.OvnEip) bool {
		return eip.Spec.ExternalSubnet != pool || !intersects(ips, []string{eip.Status.V4Ip, eip.Status.V6Ip})
	}), nil
}

func (c *Controller) releaseServiceEipHolds(pool string, ips []string) error {
	eips, err := c.serviceEips(pool, ips)
	for _, eip := range eips {
		c.ipam.ReleaseAddressByPod(eip.Name, pool)
	}
	return err
}

func (c *Controller) deleteServiceEips(pool string, ips []string) error {
	eips, err := c.serviceEips(pool, ips)
	if err != nil {
		return err
	}
	for _, eip := range eips {
		err = c.config.FabricClient.FabricV1().OvnEips().Delete(context.Background(), eip.Name, metav1.DeleteOptions{})
		if err != nil && !k8serrors.IsNotFound(err) {
			return fmt.Errorf("delete ovn eip %s: %w", eip.Name, err)
		}
	}
	return nil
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
		if len(rel.vips) == 0 || !networkContains(network, rel.vips) {
			continue
		}
		if len(remaining) == 0 {
			if err := c.releaseServiceEipHolds(pool, rel.vips); err != nil {
				return err
			}
			if err := c.deleteServiceEips(pool, rel.vips); err != nil {
				return err
			}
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
