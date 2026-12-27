package netconvert

import (
	"maps"
	"net/netip"
	"slices"
	"strings"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

func (c *converter) providerNetworks() error {
	records, err := decode[fabricv1.ProviderNetwork](c.dump, fabricv1.SchemeGroupVersion.Group, "ProviderNetwork")
	if err != nil {
		return err
	}
	for _, record := range records {
		if !c.named(ref("ProviderNetwork", record.Name), record.Name) {
			continue
		}
		in := record.Spec
		spec := netv1.ProviderNetworkSpec{
			DefaultInterface: in.DefaultInterface, NodeSelector: in.NodeSelector, ExcludeNodes: in.ExcludeNodes,
			ExchangeLinkName: in.ExchangeLinkName, AutoCreateVlanSubinterfaces: in.AutoCreateVlanSubinterfaces,
			PreserveVlanInterfaces: in.PreserveVlanInterfaces, VlanInterfaces: in.VlanInterfaces,
		}
		for _, custom := range in.CustomInterfaces {
			spec.CustomInterfaces = append(spec.CustomInterfaces, netv1.CustomInterface{Interface: custom.Interface, Nodes: custom.Nodes})
		}
		out := &netv1.ProviderNetwork{ObjectMeta: publicMeta("", record.Name, &record), Spec: spec}
		adopts(&out.ObjectMeta, record.Name)
		c.emit("ProviderNetwork", out)
	}
	return nil
}

func (c *converter) bgpConfigurations() error {
	records, err := decode[fabricv1.BgpConf](c.dump, fabricv1.SchemeGroupVersion.Group, "BgpConf")
	if err != nil {
		return err
	}
	for _, record := range records {
		object := ref("BgpConf", record.Name)
		in := record.Spec
		if !c.named(object, record.Name) {
			continue
		}
		if in.Password != "" {
			c.block(object, "spec.password is in the record; put it into a Secret and set spec.passwordRef by hand")
			continue
		}
		spec := netv1.BGPConfigurationSpec{
			LocalASN: int64(in.LocalASN), NodeSelector: in.NodeSelector, EBGPMultiHop: in.EbgpMultiHop,
			GracefulRestart: in.GracefulRestart, AdvertiseFilter: in.AdvertiseFilter,
		}
		for _, peer := range in.Peers {
			asn := peer.ASN
			if asn == 0 {
				asn = in.PeerASN
			}
			spec.Peers = append(spec.Peers, netv1.BGPPeer{Address: peer.Address, ASN: int64(asn), BFD: peer.BFD})
		}
		for _, neighbour := range in.Neighbours {
			spec.Peers = append(spec.Peers, netv1.BGPPeer{Address: neighbour, ASN: int64(in.PeerASN)})
		}
		for _, table := range in.RedistributeTables {
			spec.RedistributeTables = append(spec.RedistributeTables, int64(table))
		}
		if in.HoldTime.Duration != 0 {
			spec.HoldTime = &in.HoldTime
		}
		if in.KeepaliveTime.Duration != 0 {
			spec.KeepaliveTime = &in.KeepaliveTime
		}
		if in.ConnectTime.Duration != 0 {
			spec.ConnectTime = &in.ConnectTime
		}
		if in.BFD != nil {
			spec.BFD = &netv1.BFDTimers{
				DetectMultiplier: int32(in.BFD.DetectMultiplier), ReceiveIntervalMs: int32(in.BFD.ReceiveIntervalMs), // #nosec G115 -- the CRD bounds them
				TransmitIntervalMs: int32(in.BFD.TransmitIntervalMs), // #nosec G115 -- the CRD bounds it
			}
		}
		if in.RouterID != "" {
			c.skip(object, "spec.routerId has no public field; the record keeps it")
		}
		out := &netv1.BGPConfiguration{ObjectMeta: publicMeta("", record.Name, &record), Spec: spec}
		adopts(&out.ObjectMeta, record.Name)
		c.emit("BGPConfiguration", out)
	}
	return nil
}

// transits are the Subnets by which routers announce their addresses with BGP.
func (c *converter) transits() map[string]bool {
	out := map[string]bool{}
	for _, vpc := range c.vpcs {
		if d := vpc.Spec.DynamicRouting; d != nil && d.Enabled {
			out[d.ExternalSubnet] = true
		}
	}
	return out
}

// sharedRanges reads the rule that closes a shared services network between its members.
// reachable are the ranges that every member reaches.
func sharedRanges(s *fabricv1.Subnet) (reachable []string, ok bool) {
	if len(s.Spec.Acls) != 1 || s.Spec.Acls[0].Action != "drop" || s.Spec.Acls[0].Direction != "to-lport" {
		return nil, false
	}
	pool := s.Spec.CIDRBlock
	sides := map[string][]string{}
	whole := map[string]bool{}
	for clause := range strings.SplitSeq(s.Spec.Acls[0].Match, " && ") {
		fields := strings.Fields(clause)
		switch {
		case len(fields) != 3:
			return nil, false
		case fields[1] == "==" && fields[2] == pool:
			whole[fields[0]] = true
		case fields[1] == "!=":
			sides[fields[0]] = append(sides[fields[0]], fields[2])
		default:
			return nil, false
		}
	}
	if !whole["ip4.src"] || !whole["ip4.dst"] || !slices.Equal(sides["ip4.src"], sides["ip4.dst"]) {
		return nil, false
	}
	return sides["ip4.src"], true
}

func (c *converter) externalNetworks() error {
	transits := c.transits()
	var filters []netip.Prefix
	confs, err := decode[fabricv1.BgpConf](c.dump, fabricv1.SchemeGroupVersion.Group, "BgpConf")
	if err != nil {
		return err
	}
	for _, conf := range confs {
		for _, entry := range conf.Spec.AdvertiseFilter {
			if fields := strings.Fields(entry); len(fields) != 0 {
				filters = append(filters, prefixes(fields[0])...)
			}
		}
	}

	// The Subnets that addresses of tenants come from.
	nat := map[string]bool{}
	for _, eip := range c.eips {
		if eip.Spec.Type == util.OvnEipTypeNAT {
			nat[eip.Spec.ExternalSubnet] = true
		}
	}

	for _, name := range slices.Sorted(maps.Keys(c.subnets)) {
		record := c.subnets[name]
		announced := slices.ContainsFunc(prefixes(record.Spec.CIDRBlock), func(p netip.Prefix) bool {
			return slices.ContainsFunc(filters, p.Overlaps)
		})
		// Without a VLAN a Subnet of the cluster router is a public pool only when BGP
		// announces it or addresses of tenants come from it.
		overlay := record.Spec.Vlan == ""
		if !clusterVpc(record.Spec.Vpc) || overlay && !announced && !nat[name] {
			continue
		}
		object := ref("Subnet", name)
		var vlan *fabricv1.Vlan
		if !overlay {
			if vlan = c.vlans[record.Spec.Vlan]; vlan == nil {
				c.block(object, "the Vlan %s is not in the dump", record.Spec.Vlan)
				continue
			}
		}
		if !c.named(object, name) {
			continue
		}
		spec := netv1.ExternalNetworkSpec{
			CIDRs:             cidrsOf(record),
			Gateways:          strings.Split(record.Spec.Gateway, ","),
			Purpose:           netv1.PurposeAddresses,
			Announce:          netv1.AnnounceL2,
			Default:           name == c.mapping.DefaultExternalNetwork,
			AllowedNamespaces: netv1.AllowedNamespaces{From: netv1.NamespacesFromAll},
		}
		for _, reserved := range prefixes(c.cfg.ReservedCIDRs...) {
			if slices.ContainsFunc(prefixes(spec.CIDRs...), reserved.Overlaps) {
				c.block(object, "the ExternalNetwork overlaps the reserved range %s", reserved)
			}
		}
		if vlan != nil {
			spec.ProviderNetworkRef = &netv1.LocalRef{Name: vlan.Spec.Provider}
			spec.VlanID = int32(vlan.Spec.ID) // #nosec G115 -- a VLAN id
		}
		for _, entry := range record.Spec.ExcludeIps {
			if !slices.Contains(spec.Gateways, entry) {
				spec.ExcludeIPs = append(spec.ExcludeIPs, entry)
			}
		}
		reachable, shared := sharedRanges(record)
		switch {
		case shared:
			spec.Purpose = netv1.PurposeSharedServices
		case len(record.Spec.Acls) != 0:
			c.block(object, "spec.acls cannot be expressed")
			continue
		case transits[name]:
			spec.Purpose = netv1.PurposeTransit
		case announced || overlay:
			if len(transits) != 1 {
				c.block(object, "the range is announced with BGP and there are %d transit networks, not one", len(transits))
				continue
			}
			spec.Announce = netv1.AnnounceBGP
			spec.BGPTransitRef = &netv1.LocalRef{Name: slices.Collect(maps.Keys(transits))[0]}
		}
		if shared {
			identity, ok := c.identityRange(name, record)
			if !ok {
				c.block(object, "no excludeIps entry holds the identities of the Networks")
				continue
			}
			spec.SharedServices = &netv1.SharedServices{IdentityRange: identity, ReachableCIDRs: reachable}
			router := "ovn-cluster-" + name
			if eip := c.eips[router]; eip != nil && eip.Spec.Type == "lrp" {
				spec.SharedServices.AttachClusterRouter = true
			}
		}
		out := &netv1.ExternalNetwork{ObjectMeta: publicMeta("", name, record), Spec: spec}
		adopts(&out.ObjectMeta, name)
		out.Status.OVNName = name
		c.external[name] = out
		c.emit("ExternalNetwork", out)
	}
	return nil
}

// identityAddresses are the addresses of the Vpcs on a shared services Subnet: those of
// the OvnEips that a SNAT rule of a private range uses.
func (c *converter) identityAddresses(subnet string) []netip.Addr {
	rules, err := decode[oldSnat](c.dump, fabricv1.SchemeGroupVersion.Group, "OvnSnatRule")
	if err != nil {
		return nil
	}
	var out []netip.Addr
	for _, rule := range rules {
		eip := c.eips[rule.Spec.OvnEip]
		if eip == nil || eip.hasServiceLabel() || eip.Spec.ExternalSubnet != subnet {
			continue
		}
		if address, err := netip.ParseAddr(eip.Spec.V4Ip); err == nil && !slices.Contains(out, address) {
			out = append(out, address)
		}
	}
	return out
}

// identityRange is the widest range that one excludeIps entry holds, but for its first and
// last address, and that holds every identity.
func (c *converter) identityRange(name string, record *fabricv1.Subnet) (string, bool) {
	identities := c.identityAddresses(name)
	for _, entry := range record.Spec.ExcludeIps {
		from, to, found := strings.Cut(entry, "..")
		low, lowErr := netip.ParseAddr(from)
		high, highErr := netip.ParseAddr(to)
		if !found || lowErr != nil || highErr != nil || !low.Is4() {
			continue
		}
		first := low
		if len(identities) != 0 {
			first = identities[0]
		}
		for bits := 1; bits <= 30; bits++ {
			p := netip.PrefixFrom(first, bits).Masked()
			if p.Addr().Next().Compare(low) < 0 || broadcast(p).Prev().Compare(high) > 0 {
				continue
			}
			if slices.ContainsFunc(identities, func(a netip.Addr) bool { return !p.Contains(a) }) {
				continue
			}
			return p.String(), true
		}
	}
	return "", false
}

func broadcast(p netip.Prefix) netip.Addr {
	b := p.Masked().Addr().As4()
	for i := p.Bits(); i < 32; i++ {
		b[i/8] |= 1 << (7 - i%8)
	}
	return netip.AddrFrom4(b)
}
