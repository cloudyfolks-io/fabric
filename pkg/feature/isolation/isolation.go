// Package isolation closes a logical switch between its ports and to other subnets.
//
// The ACLs are on the switch, so they see each packet of the router port and of the port
// to the physical network too. Those two ports pass: a connection is judged at the port of
// the Subnet that opens it or that it goes to. Replies always pass, as OVN lets the
// packets of a connection through that one side has allowed.
//
// An open connection to a Service stays open while the exceptions have any range in to, also
// after the range that admitted it is gone. OVN has no match for the address that a
// connection was opened to.
//
// The exceptions are above the rules of SecurityGroups and of NetworkPolicies, so neither
// closes them on a port.
//
// ARP passes only between a port and its gateway, so no port can give another a false
// gateway over ARP. ACLs cannot do the same for IPv6: OVN passes neighbor discovery,
// router advertisements and MLD on every switch, between all ports.
package isolation

import (
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"

	"github.com/ovn-kubernetes/libovsdb/ovsdb"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/ovs"
	ovsclient "github.com/cloudyfolks-io/fabric/pkg/ovsdb/client"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

// parentKey is the external_ids key by which pkg/ovs finds the ACLs of a switch.
const parentKey = "parent"

// database is what *ovs.OVNNbClient has beyond ovs.NbClient and this package needs.
type database interface {
	ovs.NbClient
	GetLogicalSwitch(name string, ignoreNotFound bool) (*ovnnb.LogicalSwitch, error)
	ListAcls(direction string, externalIDs map[string]string) ([]ovnnb.ACL, error)
	CreateAclsOps(parentName, parentType string, acls ...*ovnnb.ACL) ([]ovsdb.Operation, error)
}

type rule struct {
	direction string
	priority  int
	action    string
	match     string
}

// Sync makes the ACLs of the switch those of an isolated Subnet with these exceptions.
// Input it cannot use changes nothing.
func Sync(nb ovs.NbClient, owner netapi.Owner, logicalSwitch string, gateways []netip.Addr, ex netv1.IsolationExceptions) error {
	gw4, gw6, err := splitGateways(gateways)
	if err != nil {
		return err
	}
	from4, from6, err := splitRanges(ex.From)
	if err != nil {
		return fmt.Errorf("from: %w", err)
	}
	to4, to6, err := splitRanges(ex.To)
	if err != nil {
		return fmt.Errorf("to: %w", err)
	}
	db, ls, err := lookup(nb, logicalSwitch)
	if err != nil {
		return err
	}
	if ls == nil {
		return fmt.Errorf("logical switch %s does not exist yet", logicalSwitch)
	}
	uplinks, err := uplinkPorts(db, ls)
	if err != nil {
		return err
	}

	rules := desired(uplinks, gw4, gw6, from4, from6, to4, to6)
	if err := replace(db, ls, owner, rules); err != nil {
		return err
	}
	// The switch is closed by now. The ACLs that let the gateway through need the port.
	if len(uplinks) == 0 {
		return fmt.Errorf("logical switch %s has no port to its gateway yet", logicalSwitch)
	}
	return nil
}

// Delete removes the ACLs that Sync made.
func Delete(nb ovs.NbClient, owner netapi.Owner, logicalSwitch string) error {
	db, ls, err := lookup(nb, logicalSwitch)
	if err != nil || ls == nil {
		return err
	}
	return replace(db, ls, owner, nil)
}

func lookup(nb ovs.NbClient, logicalSwitch string) (database, *ovnnb.LogicalSwitch, error) {
	db, ok := nb.(database)
	if !ok {
		return nil, nil, errors.New("the northbound client cannot write ACLs")
	}
	ls, err := db.GetLogicalSwitch(logicalSwitch, true)
	return db, ls, err
}

// uplinkPorts are the names of the ports of the switch to its router and to the physical network.
func uplinkPorts(db database, ls *ovnnb.LogicalSwitch) ([]string, error) {
	ports, err := db.ListLogicalSwitchPorts(false, nil, func(lsp *ovnnb.LogicalSwitchPort) bool {
		return (lsp.Type == "router" || lsp.Type == "localnet") && slices.Contains(ls.Ports, lsp.UUID)
	})
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(ports))
	for _, port := range ports {
		names = append(names, fmt.Sprintf("%q", port.Name))
	}
	slices.Sort(names)
	return names, nil
}

func desired(uplinks, gw4, gw6, from4, from6, to4, to6 []string) []rule {
	const (
		out = ovnnb.ACLDirectionFromLport // sent by a port
		in  = ovnnb.ACLDirectionToLport   // delivered to a port
	)
	var rules []rule
	add := func(direction string, priority int, action, match string) {
		rules = append(rules, rule{direction, priority, action, match})
	}
	base := func(direction, match string) {
		add(direction, netapi.ACLPriorityIsolationBase, ovnnb.ACLActionAllowRelated, match)
	}

	if len(uplinks) > 0 {
		add(out, netapi.ACLPriorityIsolationBase, ovnnb.ACLActionAllow, "inport == "+set(uplinks))
		add(in, netapi.ACLPriorityIsolationBase, ovnnb.ACLActionAllow, "outport == "+set(uplinks))
	}
	if len(gw4) > 0 {
		// A port asks for its gateway only, and only the gateway speaks as the gateway.
		base(out, fmt.Sprintf("arp && arp.tpa == %[1]s && arp.spa != %[1]s", set(gw4)))
		base(in, "arp && arp.spa == "+set(gw4))
		base(out, "ip4.dst == "+set(gw4))
		base(in, "ip4.src == "+set(gw4))
		// No rule for the answers: OVN passes those of its own DHCP server, and a relayed one comes from the gateway.
		base(out, "udp.src == 68 && udp.dst == 67 && ip4.dst == 255.255.255.255")
	}
	if len(gw6) > 0 {
		base(out, "ip6.dst == "+set(gw6))
		base(in, "ip6.src == "+set(gw6))
		base(out, "udp.src == 546 && udp.dst == 547 && ip6.dst == ff02::1:2")
	}
	for _, exception := range []struct {
		direction, field string
		ranges           []string
	}{
		{in, "ip4.src", from4},
		{in, "ip6.src", from6},
		{out, "ip4.dst", to4},
		{out, "ip6.dst", to6},
	} {
		if len(exception.ranges) > 0 {
			add(exception.direction, netapi.ACLPriorityIsolationAllow, ovnnb.ACLActionAllowRelated, exception.field+" == "+set(exception.ranges))
		}
	}
	// The rules above see a connection to a service before its load balancer, and its
	// later packets after it, with the address of a backend. The first one has passed.
	if len(to4)+len(to6) > 0 {
		add(out, netapi.ACLPriorityIsolationAllow, ovnnb.ACLActionAllowRelated, "ct.est && ct.dnat && !ct.rpl")
	}
	add(out, netapi.ACLPriorityIsolationDrop, ovnnb.ACLActionDrop, "ip || arp")
	add(in, netapi.ACLPriorityIsolationDrop, ovnnb.ACLActionDrop, "ip || arp")
	return rules
}

func set(values []string) string {
	return "{" + strings.Join(values, ", ") + "}"
}

// replace makes the isolation rows that the Subnet of owner has on the switch exactly these,
// in one transaction, and writes nothing when they are.
func replace(db database, ls *ovnnb.LogicalSwitch, owner netapi.Owner, rules []rule) error {
	owned, err := db.ListAcls("", map[string]string{netapi.OwnerKey: ""})
	if err != nil {
		return err
	}
	value := owner.Value(netapi.WriterIsolation)
	tier := util.ConvertSGTierToOvnTier(util.SecurityGroupAPITierMinimum)

	want := make(map[rule]bool, len(rules))
	for _, r := range rules {
		want[r] = true
	}
	// The owner is compared by name: an object restored from a backup has another UID.
	stale := map[string]bool{}
	found, same := 0, true
	for _, acl := range owned {
		writer, o, err := netapi.ParseOwner(acl.ExternalIDs[netapi.OwnerKey])
		if err != nil || writer != netapi.WriterIsolation || !slices.Contains(ls.ACLs, acl.UUID) ||
			o.Kind != owner.Kind || o.Namespace != owner.Namespace || o.Name != owner.Name {
			continue
		}
		found++
		stale[acl.ExternalIDs[netapi.OwnerKey]] = true
		r := rule{acl.Direction, acl.Priority, acl.Action, acl.Match}
		same = same && acl.ExternalIDs[netapi.OwnerKey] == value && acl.Tier == tier && want[r]
		delete(want, r)
	}
	if same && found == len(rules) {
		return nil
	}

	var ops []ovsdb.Operation
	for v := range stale {
		del, err := db.DeleteAclsOps(ls.Name, ovs.LogicalSwitchKey, "", map[string]string{netapi.OwnerKey: v})
		if err != nil {
			return err
		}
		ops = append(ops, del...)
	}
	acls := make([]*ovnnb.ACL, 0, len(rules))
	for _, r := range rules {
		acls = append(acls, &ovnnb.ACL{
			UUID:        ovsclient.NamedUUID(),
			Direction:   r.direction,
			Priority:    r.priority,
			Action:      r.action,
			Match:       r.match,
			Tier:        tier,
			ExternalIDs: map[string]string{netapi.OwnerKey: value, parentKey: ls.Name, "vendor": util.VendorTag},
		})
	}
	add, err := db.CreateAclsOps(ls.Name, ovs.LogicalSwitchKey, acls...)
	if err != nil {
		return err
	}
	if err := db.Transact("isolation-acls", append(ops, add...)); err != nil {
		return fmt.Errorf("write the isolation ACLs of logical switch %s: %w", ls.Name, err)
	}
	return nil
}

func splitGateways(gateways []netip.Addr) (v4, v6 []string, err error) {
	if len(gateways) == 0 {
		return nil, nil, errors.New("an isolated subnet needs its gateway")
	}
	for _, gateway := range gateways {
		if !gateway.IsValid() || gateway.IsUnspecified() || gateway.Zone() != "" {
			return nil, nil, fmt.Errorf("invalid gateway %q", gateway)
		}
		if gateway = gateway.Unmap(); gateway.Is4() {
			v4 = append(v4, gateway.String())
		} else {
			v6 = append(v6, gateway.String())
		}
	}
	return sorted(v4), sorted(v6), nil
}

// splitRanges writes each range in its masked form: OVN ignores an ACL it cannot parse.
func splitRanges(ranges []string) (v4, v6 []string, err error) {
	for _, r := range ranges {
		prefix, err := netip.ParsePrefix(r)
		if err != nil {
			return nil, nil, fmt.Errorf("invalid range %q: %w", r, err)
		}
		if prefix = prefix.Masked(); prefix.Addr().Is4() {
			v4 = append(v4, prefix.String())
		} else {
			v6 = append(v6, prefix.String())
		}
	}
	return sorted(v4), sorted(v6), nil
}

func sorted(values []string) []string {
	slices.Sort(values)
	return slices.Compact(values)
}
