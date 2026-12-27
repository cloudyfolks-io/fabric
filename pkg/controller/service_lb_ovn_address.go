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
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

// The allocation condition records which ingress addresses Fabric assigned.
// Services that share an address have one claim, held by the first of them by key.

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

// A diagnostic alone can need cleanup after a class change. It grants no address.
func hasOvnLbSvcStatus(svc *corev1.Service) bool {
	return meta.FindStatusCondition(svc.Status.Conditions, ovnLbSvcReadyCondition) != nil ||
		meta.FindStatusCondition(svc.Status.Conditions, ovnLbSvcAllocatedCondition) != nil
}

// After a class change only a UID-bound assignment can outlive the old
// controller's ownership of the Service. A diagnostic alone cannot.
func hasOvnLbSvcReservation(svc *corev1.Service) bool {
	if meta.FindStatusCondition(svc.Status.Conditions, ovnLbSvcAllocatedCondition) == nil {
		return false
	}
	assigned, _ := serviceAssignment(svc)
	return len(assigned) != 0
}

// The allocation message is durable status. Bind its address list to the UID
// so copying an old status to a replacement cannot transfer the assignment.
func serviceAllocationPrefix(svc *corev1.Service) string {
	return "Service " + string(svc.UID) + " holds "
}

// Before the allocation had its own condition, both the pool controller and
// the ExternalNetwork controller named the allocated IPs in a successful
// Ready condition. No other message (including an empty one) binds an IP.
func legacyServiceAllocation(message string) string {
	assignment, ok := strings.CutPrefix(message, "assigned ")
	if !ok {
		return ""
	}
	ips, source, ok := strings.Cut(assignment, " from ")
	if !ok {
		return ""
	}
	for _, prefix := range []string{"pool ", "external network "} {
		if name, ok := strings.CutPrefix(source, prefix); ok && len(validation.IsDNS1123Subdomain(name)) == 0 {
			return ips
		}
	}
	return ""
}

// An assignment bound to this UID is also evidence for withdrawing a
// frontend after another controller has replaced the ingress list. A
// legacy Ready message alone cannot prove ownership of a missing address.
func serviceAssignment(svc *corev1.Service) (ips []string, lost bool) {
	condition := meta.FindStatusCondition(svc.Status.Conditions, ovnLbSvcAllocatedCondition)
	if condition == nil {
		condition = meta.FindStatusCondition(svc.Status.Conditions, ovnLbSvcReadyCondition)
	}
	if condition == nil || condition.Status != metav1.ConditionTrue || condition.Reason != reasonOvnLbSvcAllocated {
		return nil, false
	}
	var assigned string
	if condition.Type == ovnLbSvcAllocatedCondition {
		var ok bool
		if assigned, ok = strings.CutPrefix(condition.Message, serviceAllocationPrefix(svc)); !ok || svc.UID == "" {
			return nil, false
		}
		assigned, _, _ = strings.Cut(assigned, " on ")
	} else {
		assigned = legacyServiceAllocation(condition.Message)
	}
	ingress := ingressIPs(svc)
	for ip := range strings.SplitSeq(assigned, ",") {
		if ip != strings.TrimSpace(ip) || canonicalIP(ip) == "" {
			return nil, false
		}
		if !containsServiceIP(ingress, ip) {
			if condition.Type != ovnLbSvcAllocatedCondition {
				return nil, false
			}
			lost = true
		}
		if !containsServiceIP(ips, ip) {
			ips = append(ips, ip)
		}
	}
	return ips, lost
}

// IPAM holds both families under one key. Never serve part of a missing
// assignment. A refused move still has its entire old assignment.
func serviceAddresses(svc *corev1.Service) []string {
	ips, lost := serviceAssignment(svc)
	if lost {
		return nil
	}
	return ips
}

func intersects(a, b []string) bool {
	return slices.ContainsFunc(a, func(ip string) bool { return containsServiceIP(b, ip) })
}

func sameServiceIPs(a, b []string) bool {
	return len(a) == len(b) && !slices.ContainsFunc(a, func(ip string) bool { return !containsServiceIP(b, ip) })
}

func (c *Controller) otherOvnLbServices(ctx context.Context, svc *corev1.Service) ([]*corev1.Service, error) {
	if needsLiveServicePeers(svc) {
		return c.liveServicePeers(svc)
	}
	claimed, err := c.claimedOvnLbServices()
	if err != nil {
		return nil, err
	}
	// On an unchanged grant the informer can narrow the search to this
	// address. Confirm every potential donor before changing its IPAM key.
	// It may have moved or been deleted since the cached observation.
	current := serviceAddresses(svc)
	var peers []*corev1.Service
	for _, other := range claimed {
		assigned, _ := serviceAssignment(other)
		if other.Namespace == svc.Namespace && other.Name == svc.Name || !intersects(current, assigned) {
			continue
		}
		live, err := c.config.KubeClient.CoreV1().Services(other.Namespace).Get(ctx, other.Name, metav1.GetOptions{})
		if k8serrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if isOvnLbSvc(live, c.config.DefaultLoadBalancerClass) {
			peers = append(peers, live)
		}
	}
	return peers, nil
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
		assigned, _ := serviceAssignment(o)
		if !intersects(ips, assigned) {
			continue
		}
		owner := serviceOwnerOf(o)
		if !sharesAddress(svc, o) || !sameServiceIPs(assigned, ips) {
			return nil, &netapi.Refusal{Reason: netv1.ReasonAddressInUse, Message: fmt.Sprintf("ip %s is in use by service %s", strings.Join(ips, ","), owner.key)}
		}
		accepted := acceptedServiceListeners(o)
		if len(accepted.ports) == 0 && !intersects(ips, serviceAddresses(svc)) {
			return nil, &netapi.Refusal{Reason: netv1.ReasonConflict, Message: fmt.Sprintf("cannot share ip until the listeners of service %s are known", owner.key)}
		}
		if servicePortsOverlap(svc.Spec.Ports, accepted.ports) {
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
	// A classless Service can still have another controller's ingress. Do
	// not take it over, or withdraw a working address for a move that would
	// leave only the other controller's entries on the next reconcile.
	if len(svc.Status.LoadBalancer.Ingress) != len(serviceAddresses(svc)) {
		return nil, &netapi.Refusal{Reason: netv1.ReasonAddressInUse, Message: "service already has load balancer ingress outside its Fabric allocation"}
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
	others, err := c.otherOvnLbServices(ctx, svc)
	if err != nil {
		return nil, err
	}
	owner := serviceOwnerOf(svc)
	pool := network.Status.OVNName

	want := serviceAddresses(svc)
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

	if len(users) != 0 {
		// The first *published* Service holds the reservation. A new
		// borrower may sort first but can still fail before UpdateStatus.
		// Transfer only after it has a durable assignment of its own.
		holder := users[0]
		if len(serviceAddresses(svc)) != 0 && owner.key < holder.key {
			holder = owner
		}
		var donors []string
		for _, user := range append(users, owner) {
			if user != holder {
				donors = append(donors, user.claimKey())
			}
		}
		claim := netapi.Claim{Pool: pool, Key: holder.claimKey(), Addresses: want}
		if err = c.serviceAddressClaims.ClaimShared(donors, claim); err != nil {
			return nil, err
		}
		for _, key := range donors {
			c.serviceAddressClaims.Release(pool, key)
		}
		return want, nil
	}
	if len(want) == 0 {
		if err = c.holdServedAddresses(ctx, pool, network, others); err != nil {
			return nil, err
		}
	}
	claim, err := c.serviceAddressClaims.Claim(ctx, netapi.Claim{Pool: pool, Key: owner.claimKey(), Addresses: want})
	if err != nil {
		return nil, err
	}
	if len(want) == 0 {
		if _, err = serviceAddressUsers(svc, others, claim.Addresses); err != nil {
			c.serviceAddressClaims.Release(pool, owner.claimKey())
			return nil, err
		}
	}
	return claim.Addresses, nil
}

// reserveServiceAddresses makes sure that a Service which leaves its address can have
// the next one. It changes nothing that the Service uses now.
func (c *Controller) reserveServiceAddresses(ctx context.Context, svc *corev1.Service, network *netv1.ExternalNetwork, requested []string) error {
	others, err := c.liveServicePeers(svc)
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
	current := serviceAddresses(svc)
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

// A deletion tombstone can predate a grant, a move or a shared handoff.
// Prefer the actual reservations of the departing UID. Work on a private
// copy so a retry always starts from the original watch event.
func (rel ovnLbSvcRelease) withReservations(networks []*netv1.ExternalNetwork, held map[string][]string) *ovnLbSvcRelease {
	rel.clusterIPs = slices.Clone(rel.clusterIPs)
	rel.ports = slices.Clone(rel.ports)
	var current []string
	for _, network := range networks {
		if ips := held[network.Status.OVNName]; len(ips) != 0 {
			current = mergeServiceIPs(current, ips)
		}
	}
	if len(current) == 0 {
		current = slices.Clone(rel.addresses)
	}
	rel.addresses = current
	return &rel
}

// Reserve the surviving assignment before clearing the departing Service's
// status. A failed transfer leaves the old claim in place for a retry.
func (c *Controller) retainServiceAddresses(networks []*netv1.ExternalNetwork, rel *ovnLbSvcRelease, remaining []*corev1.Service, held map[string][]string) error {
	for _, network := range networks {
		pool := network.Status.OVNName
		if pool == "" {
			continue
		}
		current := rel.addresses
		if len(held) != 0 {
			current = held[pool]
		} else if !networkContains(network, current) {
			continue
		}
		// The first live borrower may have published more recently than the
		// current holder. Only transfer identical assignments within this pool.
		holders := []string{rel.claimKey()}
		claim := netapi.Claim{Pool: pool}
		for _, peer := range remaining {
			ips, _ := serviceAssignment(peer)
			if !intersects(current, ips) {
				continue
			}
			if claim.Key == "" {
				claim.Key, claim.Addresses = serviceOwnerOf(peer).claimKey(), ips
			} else if sameServiceIPs(ips, claim.Addresses) {
				holders = append(holders, serviceOwnerOf(peer).claimKey())
			}
		}
		if claim.Key == "" {
			continue
		}
		if err := c.serviceAddressClaims.ClaimShared(holders, claim); err != nil {
			return fmt.Errorf("keep %s claimed: %w", strings.Join(claim.Addresses, ","), err)
		}
		for _, holder := range holders[1:] {
			c.serviceAddressClaims.Release(pool, holder)
		}
	}
	return nil
}

func (c *Controller) releaseServiceAddresses(networks []*netv1.ExternalNetwork, rel *ovnLbSvcRelease, moving bool) {
	for _, network := range networks {
		pool := network.Status.OVNName
		if pool == "" {
			continue
		}
		if !moving {
			c.serviceAddressClaims.Release(pool, rel.moveKey())
		}
		c.serviceAddressClaims.Release(pool, rel.claimKey())
	}
}

func restoreServiceClaims(ctx context.Context, reader client.Reader) ([]netapi.Claim, error) {
	services := &corev1.ServiceList{}
	if err := reader.List(ctx, services); err != nil {
		return nil, fmt.Errorf("list services: %w", err)
	}
	served := slices.DeleteFunc(services.Items, func(svc corev1.Service) bool {
		if !isOvnLbSvc(&svc, true) && meta.FindStatusCondition(svc.Status.Conditions, ovnLbSvcAllocatedCondition) == nil {
			return true
		}
		ips, _ := serviceAssignment(&svc)
		return len(ips) == 0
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
		// Reserve a lost assignment until its UID's old OVN records are gone.
		// The new ingress of another controller never enters this list.
		current, _ := serviceAssignment(&svc)
		i := slices.IndexFunc(networks, func(n *netv1.ExternalNetwork) bool {
			return n.Status.OVNName != "" && networkContains(n, current)
		})
		if i < 0 {
			continue
		}
		pool := networks[i].Status.OVNName
		free := slices.DeleteFunc(current, func(ip string) bool { return taken[pool+"/"+canonicalIP(ip)] })
		if len(free) == 0 {
			continue
		}
		for _, ip := range free {
			taken[pool+"/"+canonicalIP(ip)] = true
		}
		claims = append(claims, netapi.Claim{Pool: pool, Key: serviceOwnerOf(&svc).claimKey(), Addresses: free})
	}
	return claims, nil
}
