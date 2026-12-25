package netconvert

import (
	"crypto/sha256"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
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
// side, so that each owner consents.
func (c *converter) peerings() error {
	names := map[string]bool{}
	for _, name := range slices.Sorted(maps.Keys(c.networks)) {
		local, vpc := c.networks[name], c.vpcs[name]
		for _, peering := range vpc.Spec.VpcPeerings {
			object := ref("Vpc", name) + " peering " + peering.RemoteVpc
			remote := c.networks[peering.RemoteVpc]
			if remote == nil || c.peers(c.vpcs[peering.RemoteVpc])[name] == nil {
				c.block(object, "the other side does not peer back or is not converted")
				continue
			}
			// Also for the side that gets no object of its own.
			live := c.routesThrough(vpc, peering)
			if wanted := ipv4(remote.Spec.CIDRs); !slices.Equal(live, wanted) {
				c.block(object, "the router reaches [%s] through it and the NetworkPeering would import [%s]",
					strings.Join(live, ", "), strings.Join(wanted, ", "))
			}
			if local.Namespace == remote.Namespace && name > peering.RemoteVpc {
				continue
			}
			link, err := netip.ParsePrefix(peering.LocalConnectIP)
			if err != nil {
				c.block(object, "localConnectIP is not an address with a length")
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
			}}
			out.Status.Phase = netv1.PeeringActive
			out.Status.ConnectCIDR = link.Masked().String()
			// What is in the status counts as held: it is imported without the overlap check.
			out.Status.Routes = live
			c.emit("NetworkPeering", out)
		}
	}
	return nil
}

// routesThrough are the ranges of the peer that the router reaches through the link today.
// A route through it to another range is blocked as a static route.
func (c *converter) routesThrough(vpc *fabricv1.Vpc, peering *fabricv1.VpcPeering) []string {
	var out []string
	for _, route := range vpc.Spec.StaticRoutes {
		hop, err := netip.ParseAddr(route.NextHopIP)
		if err != nil || !slices.ContainsFunc(prefixes(peering.LocalConnectIP), func(p netip.Prefix) bool { return p.Contains(hop) }) {
			continue
		}
		if _, toPeer := c.peerRoute(vpc, route); toPeer {
			to, _ := destination(route.CIDR)
			out = append(out, to.String())
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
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
	for _, vip := range c.dump.list(group, "Vip") {
		subnet, _, _ := unstructured.NestedString(vip.Object, "spec", "subnet")
		address, _, _ := unstructured.NestedString(vip.Object, "spec", "v4ip")
		if address == "" {
			address, _, _ = unstructured.NestedString(vip.Object, "status", "v4ip")
		}
		if record := c.subnets[subnet]; record == nil || !c.balanced[record.Spec.Vpc+"/"+address] {
			c.block(ref("Vip", vip.GetName()), "no public object keeps its address %s reserved; cleanup removes the Vip and frees it", address)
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
