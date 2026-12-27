package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"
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

// IPAM can only release by key. Include the UID even before status is written,
// so that a delayed deletion cannot give back a replacement's claim or reservation.
type serviceOwner struct {
	key string
	uid types.UID
}

func serviceOwnerOf(svc *corev1.Service) serviceOwner {
	return serviceOwner{key: cache.MetaObjectToName(svc).String(), uid: svc.UID}
}

func (o serviceOwner) claimKey() string {
	return "Service/" + o.key + "/" + string(o.uid)
}

func (o serviceOwner) moveKey() string {
	return o.claimKey() + "/next"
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

// A different spelling of an IPv6 address is not a request to move.
func containsServiceIP(ips []string, ip string) bool {
	addr := canonicalIP(ip)
	return addr != "" && slices.ContainsFunc(ips, func(held string) bool { return canonicalIP(held) == addr })
}

// The VIP annotation is writable by the requester. Only status proves an allocation.
// A failed move changes the condition to False but keeps the old ingress in service.
func serviceAddresses(svc *corev1.Service) []string {
	if !servedByOvnLb(svc) {
		return nil
	}
	return ingressIPs(svc)
}

func servedByOvnLb(svc *corev1.Service) bool {
	return meta.FindStatusCondition(svc.Status.Conditions, ovnLbSvcReadyCondition) != nil
}

func intersects(a, b []string) bool {
	return slices.ContainsFunc(a, func(ip string) bool { return containsServiceIP(b, ip) })
}

func (c *Controller) otherOvnLbServices(svc *corev1.Service) ([]*corev1.Service, error) {
	claimed, err := c.claimedOvnLbServices()
	if err != nil {
		return nil, err
	}
	// The live read can already see a replacement while the informer still has its predecessor.
	return slices.DeleteFunc(claimed, func(o *corev1.Service) bool {
		return o.Namespace == svc.Namespace && o.Name == svc.Name
	}), nil
}

func sharesAddress(svc, other *corev1.Service) bool {
	key := svc.Annotations[util.LoadBalancerSharedIPAnnotation]
	return key != "" && other.Annotations[util.LoadBalancerSharedIPAnnotation] == key
}

// serviceAddressUsers returns the other Services that use one of the addresses, and
// refuses when the Service cannot use it with them.
func serviceAddressUsers(svc *corev1.Service, others []*corev1.Service, ips []string) ([]serviceOwner, error) {
	var users []serviceOwner
	for _, o := range others {
		if !intersects(ips, serviceAddresses(o)) {
			continue
		}
		owner := serviceOwnerOf(o)
		if !sharesAddress(svc, o) {
			return nil, &netapi.Refusal{Reason: netv1.ReasonAddressInUse, Message: fmt.Sprintf("ip %s is in use by service %s", strings.Join(ips, ","), owner.key)}
		}
		if servicePortsOverlap(svc.Spec.Ports, o.Spec.Ports) {
			return nil, &netapi.Refusal{Reason: netv1.ReasonConflict, Message: fmt.Sprintf("cannot share ip with service %s: port/protocol overlap", owner.key)}
		}
		users = append(users, owner)
	}
	return users, nil
}

// newServiceAddresses resolves and checks the whole destination before a new
// claim or a move. An unchanged claim comes from status and never passes here.
func newServiceAddresses(svc *corev1.Service, network *netv1.ExternalNetwork, others []*corev1.Service, requested []string) ([]string, error) {
	want := requested
	for _, o := range others {
		ips := serviceAddresses(o)
		if !sharesAddress(svc, o) || len(ips) == 0 || !networkContains(network, ips) {
			continue
		}
		if slices.ContainsFunc(requested, func(ip string) bool { return !containsServiceIP(ips, ip) }) {
			return nil, &netapi.Refusal{Reason: netv1.ReasonConflict, Message: fmt.Sprintf("requested ip %s differs from %s of service %s, which shares with this one",
				strings.Join(requested, ","), strings.Join(ips, ","), cache.MetaObjectToName(o))}
		}
		want = ips
		break
	}
	for _, ip := range want {
		if err := netapi.CheckExternalAddress(network, ip); err != nil {
			return nil, err
		}
	}
	return want, nil
}

// holdServedAddresses takes the addresses of the other Services into IPAM before it
// hands out one: a Service that was not synced since the start may not have a claim.
func (c *Controller) holdServedAddresses(ctx context.Context, pool string, network *netv1.ExternalNetwork, others []*corev1.Service) error {
	for _, o := range others {
		ips := slices.DeleteFunc(serviceAddresses(o), func(ip string) bool { return !networkContains(network, []string{ip}) })
		if len(ips) == 0 {
			continue
		}
		owner := serviceOwnerOf(o)
		_, err := c.serviceAddressClaims.Claim(ctx, netapi.Claim{Pool: pool, Key: owner.claimKey(), Addresses: ips})
		var refusal *netapi.Refusal
		// a refusal says that somebody holds it, which is enough here
		if err != nil && !errors.As(err, &refusal) {
			return fmt.Errorf("hold %s of service %s: %w", strings.Join(ips, ","), owner.key, err)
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
	owner := serviceOwnerOf(svc)
	pool := network.Status.OVNName

	want := ingressIPs(svc)
	if len(want) == 0 {
		if want, err = newServiceAddresses(svc, network, others, requested); err != nil {
			return nil, err
		}
	}
	users, err := serviceAddressUsers(svc, others, want)
	if err != nil {
		return nil, err
	}
	c.serviceAddressClaims.Release(pool, owner.moveKey())

	holder := owner
	if len(want) == 0 {
		if err = c.holdServedAddresses(ctx, pool, network, others); err != nil {
			return nil, err
		}
	} else {
		for _, user := range users {
			if user.key < holder.key {
				holder = user
			}
		}
		for _, user := range append(users, owner) {
			if user != holder {
				c.serviceAddressClaims.Release(pool, user.claimKey())
			}
		}
	}
	claim, err := c.serviceAddressClaims.Claim(ctx, netapi.Claim{Pool: pool, Key: holder.claimKey(), Addresses: want})
	if err != nil {
		return nil, err
	}
	if len(want) == 0 {
		if _, err = serviceAddressUsers(svc, others, claim.Addresses); err != nil {
			c.serviceAddressClaims.Release(pool, holder.claimKey())
			return nil, err
		}
	}
	return claim.Addresses, nil
}

// reserveServiceAddresses makes sure that a Service which leaves its address can have
// the next one. It changes nothing that the Service uses now.
func (c *Controller) reserveServiceAddresses(ctx context.Context, svc *corev1.Service, network *netv1.ExternalNetwork, requested []string) error {
	others, err := c.otherOvnLbServices(svc)
	if err != nil {
		return err
	}
	pool := network.Status.OVNName
	want, err := newServiceAddresses(svc, network, others, requested)
	if err != nil {
		return err
	}
	users, err := serviceAddressUsers(svc, others, want)
	if err != nil {
		return err
	}
	if len(users) != 0 {
		return nil
	}
	current := ingressIPs(svc)
	next := slices.DeleteFunc(slices.Clone(want), func(ip string) bool { return containsServiceIP(current, ip) })
	if len(want) == 0 {
		if err = c.holdServedAddresses(ctx, pool, network, others); err != nil {
			return err
		}
	} else if len(next) == 0 {
		return nil
	}
	claim := netapi.Claim{Pool: pool, Key: serviceOwnerOf(svc).moveKey(), Addresses: next}
	_, err = c.serviceAddressClaims.Claim(ctx, claim)
	return err
}

// releaseServiceAddresses gives the addresses of a released Service back. What other
// Services still use stays claimed by the first of them.
func (c *Controller) releaseServiceAddresses(ctx context.Context, networks []*netv1.ExternalNetwork, rel *ovnLbSvcRelease, remaining *corev1.Service, moving bool) error {
	for _, network := range networks {
		pool := network.Status.OVNName
		if pool == "" {
			continue
		}
		if !moving {
			c.serviceAddressClaims.Release(pool, rel.moveKey())
		}
		c.serviceAddressClaims.Release(pool, rel.claimKey())
		if remaining == nil || !networkContains(network, rel.addresses) {
			continue
		}
		claim := netapi.Claim{Pool: pool, Key: serviceOwnerOf(remaining).claimKey(), Addresses: serviceAddresses(remaining)}
		if _, err := c.serviceAddressClaims.Claim(ctx, claim); err != nil {
			return fmt.Errorf("keep %s claimed: %w", strings.Join(claim.Addresses, ","), err)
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
		return !isOvnLbSvc(&svc, true) || len(serviceAddresses(&svc)) == 0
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
		claims = append(claims, netapi.Claim{Pool: pool, Key: serviceOwnerOf(&svc).claimKey(), Addresses: free})
	}
	return claims, nil
}
