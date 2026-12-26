package netconvert

import (
	"crypto/sha256"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strings"

	"sigs.k8s.io/controller-runtime/pkg/client"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/networkpeering"
)

// peeringName is the name of the NetworkPeering that points at the last Network.
func peeringName(networks ...*netv1.Network) string {
	var key []string
	for _, network := range networks {
		key = append(key, network.Namespace+"/"+network.Name)
	}
	return fmt.Sprintf("peer-%x", sha256.Sum256([]byte(strings.Join(key, " "))))[:17]
}

// peerings makes one NetworkPeering for two Networks of one namespace, else one for each
// side, so that each owner consents. A pair with transit gets one for each side also in one
// namespace: each object says what its own Network takes and gives.
func (c *converter) peerings() error {
	names := map[string]bool{}
	links := map[netip.Prefix][2]string{}
	fips, err := c.fips()
	if err != nil {
		return err
	}
	for _, name := range slices.Sorted(maps.Keys(c.networks)) {
		local, vpc := c.networks[name], c.vpcs[name]
		for _, peering := range vpc.Spec.VpcPeerings {
			object := ref("Vpc", name) + " peering " + peering.RemoteVpc
			remote := c.networks[peering.RemoteVpc]
			if remote == nil || c.peers(c.vpcs[peering.RemoteVpc])[name] == nil {
				c.block(object, "the other side does not peer back or is not converted")
				continue
			}
			other := c.peers(c.vpcs[peering.RemoteVpc])[name]
			link, ok := existingLink(peering.LocalConnectIP, other.LocalConnectIP)
			if !ok {
				c.block(object, "the two localConnectIP values must be the two host addresses of one IPv4 /30")
				continue
			}
			if pair, exists := links[link]; exists {
				if pair != [2]string{peering.RemoteVpc, name} {
					c.block(object, "link %s is already used by %s and %s", link, pair[0], pair[1])
					continue
				}
			} else {
				links[link] = [2]string{name, peering.RemoteVpc}
			}
			// Also for the side that gets no object of its own.
			live, transit := c.routesThrough(name, peering.RemoteVpc)
			if wanted := ipv4(remote.Spec.CIDRs); !slices.Equal(live, wanted) {
				c.block(object, "the router reaches [%s] through it and the NetworkPeering would import [%s]",
					strings.Join(live, ", "), strings.Join(wanted, ", "))
			}
			for _, cidr := range prefixes(live...) {
				if !networkpeering.MayImport(c.cfg, remote.Namespace, cidr) {
					c.block(object, "the range %s of namespace %s cannot be imported under subnet-allowed-ranges", cidr, remote.Namespace)
				}
			}
			_, given := c.routesThrough(peering.RemoteVpc, name)
			c.mayTransit(object, local, remote, transit, fips)
			if local.Namespace == remote.Namespace && len(transit) == 0 && len(given) == 0 && name > peering.RemoteVpc {
				continue
			}
			// Two Networks of one namespace may peer with a third one.
			peerName := peeringName(remote)
			if names[local.Namespace+"/"+peerName] {
				peerName = peeringName(local, remote)
			}
			names[local.Namespace+"/"+peerName] = true
			out := &netv1.NetworkPeering{ObjectMeta: publicMeta(local.Namespace, peerName, vpc), Spec: netv1.NetworkPeeringSpec{
				NetworkRef: netv1.LocalRef{Name: local.Name},
				PeerRef:    netv1.ObjectRef{Namespace: remote.Namespace, Name: remote.Name},
				Exports:    given,
			}}
			out.Status.Phase = netv1.PeeringActive
			out.Status.ConnectCIDR = link.String()
			// What is in the status counts as held: it is imported without the overlap check.
			out.Status.Routes = live
			if len(transit) != 0 {
				out.Status.Routes = slices.Sorted(slices.Values(append(slices.Clone(live), transit...)))
				out.Spec.Routes = out.Status.Routes
			}
			c.emit("NetworkPeering", out)
		}
	}
	return nil
}

// existingLink accepts only the endpoints the controller can adopt in place.
func existingLink(a, b string) (netip.Prefix, bool) {
	left, err := netip.ParsePrefix(a)
	if err != nil || !left.Addr().Is4() || left.Bits() != 30 {
		return netip.Prefix{}, false
	}
	right, err := netip.ParsePrefix(b)
	if err != nil || right.Masked() != left.Masked() {
		return netip.Prefix{}, false
	}
	lo := left.Masked().Addr().Next()
	hi := lo.Next()
	return left.Masked(), left.Addr() == lo && right.Addr() == hi || left.Addr() == hi && right.Addr() == lo
}

// mayTransit blocks what the NetworkPeering controller would take away again.
func (c *converter) mayTransit(object string, local, remote *netv1.Network, transit []string, fips map[string][]oldFip) {
	if len(transit) == 0 {
		return
	}
	for _, cidr := range prefixes(transit...) {
		if !networkpeering.MayExport(c.cfg, remote.Namespace, local.Namespace, cidr) {
			c.block(object, "namespace %s cannot export %s to %s under platform-namespaces and subnet-allowed-ranges",
				remote.Namespace, cidr, local.Namespace)
		}
	}
	if !slices.Contains(transit, "0.0.0.0/0") {
		return
	}
	// Two spokes may have reached each other using only their default routes.
	// The hub will drop that traffic unless each explicitly accepts the other.
	vpc, hub := local.Status.OVNName, remote.Status.OVNName
	for _, peer := range slices.Sorted(maps.Keys(c.peers(c.vpcs[hub]))) {
		if peer != vpc && c.defaultThrough(peer, hub) && !c.routesBack(peer, hub, vpc) {
			c.block(object, "the default route also reaches %s through %s, but %s does not explicitly route back to %s", peer, hub, peer, vpc)
		}
	}
	floating := false
	for _, list := range fips {
		floating = floating || slices.ContainsFunc(list, func(fip oldFip) bool { return fip.Spec.Vpc == local.Status.OVNName })
	}
	if floating || len(local.Spec.ExternalNetworkRefs) != 0 || slices.ContainsFunc(c.objects, func(o client.Object) bool {
		gateway, ok := o.(*netv1.InternetGateway)
		return ok && gateway.Namespace == local.Namespace && gateway.Spec.NetworkRef.Name == local.Name
	}) {
		c.block(object, "its default route goes through the peering, and the Network also has a way out of its own")
	}
}

// routesThrough are the ranges that the router reaches through its link to the peer today:
// those of the peer, and those beyond it that the peer passes on. A route to another range
// is blocked as a static route.
func (c *converter) routesThrough(name, peer string) (own, transit []string) {
	vpc := c.vpcs[name]
	for _, route := range vpc.Spec.StaticRoutes {
		if via, link := c.linkPeer(vpc, route); !link || via != peer {
			continue
		}
		to, ok := destination(route.CIDR)
		if !ok {
			continue
		}
		if _, toPeer := c.peerRoute(vpc, route); toPeer {
			own = append(own, to.String())
		} else if c.passes(name, peer, to) {
			transit = append(transit, to.String())
		}
	}
	slices.Sort(own)
	slices.Sort(transit)
	return slices.Compact(own), slices.Compact(transit)
}

// ipv4 returns the ranges that a peering can route, in the order of routesThrough.
func ipv4(ranges []string) []string {
	var out []string
	for _, p := range prefixes(ranges...) {
		if p.Addr().Is4() {
			out = append(out, p.String())
		}
	}
	slices.Sort(out)
	return out
}

// leftovers lists what stays as it is and what a person should know about it.
func (c *converter) leftovers() error {
	group := fabricv1.SchemeGroupVersion.Group
	for _, o := range c.dump.deleted {
		if o.GroupVersionKind().Group == group && o.GetKind() != "IP" {
			c.skip(ref(o.GetKind(), o.GetName()), "it is being deleted and is not converted")
		}
	}
	for _, rule := range c.dump.list(group, "OvnDnatRule") {
		c.block(ref("OvnDnatRule", rule.GetName()), "it is not converted and its kind is gone")
	}
	for _, zone := range c.dump.list(group, "DNSZone") {
		c.block(ref("DNSZone", zone.GetName()), "it stays a record; the plan makes no public DNSZone and its Subnets name none")
	}
	for _, pool := range c.dump.list(group, "LoadBalancerPool") {
		c.skip(ref("LoadBalancerPool", pool.GetName()), "it is not converted; its kind is gone, so the Services that name it need an ExternalNetwork or keep their rows by hand")
	}
	for _, service := range c.dump.list("", "Service") {
		if pool := service.GetAnnotations()["lb.fabric.cloudyfolks.io/address-pool"]; pool != "" {
			c.skip("core/Service "+describe(service), "it takes its address from the pool %s", pool)
		}
	}
	return nil
}
