// Package secgroup compiles a SecurityGroup into the ACLs of a port group.
package secgroup

import (
	"errors"
	"fmt"
	"maps"
	"regexp"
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

const (
	// The key and the type of pkg/ovs for the ACLs of a port group.
	parentKey     = "parent"
	portGroupType = "pg"
)

// OVN reads a name with another character as something else, and it ignores an ACL that it
// cannot parse.
var portGroupName = regexp.MustCompile(`^[a-zA-Z_.][a-zA-Z_.0-9]*$`)

// MissingGroupsError says that rules name SecurityGroups that have no port group.
type MissingGroupsError struct {
	Groups []string
	// Applied is true when the other rules are programmed. It is false when a deny rule
	// names a missing group: the old ACLs then stay.
	Applied bool
}

func (e *MissingGroupsError) Error() string {
	result := "the other rules are programmed"
	if !e.Applied {
		result = "a deny rule needs it, so nothing is changed"
	}
	return fmt.Sprintf("security group %s not found: %s", strings.Join(e.Groups, ", "), result)
}

// AddressSetNames are the address sets that hold the members of a port group, the ones a
// rule with a group peer matches.
func AddressSetNames(portGroup string) (v4, v6 string) {
	return portGroup + ".associated.v4", portGroup + ".associated.v6"
}

// Remote finds the port group of another SecurityGroup of the same namespace.
type Remote func(groupName string) (portGroup string, found bool)

// store is what the client of pkg/ovs has beyond ovs.NbClient.
type store interface {
	ovs.NbClient
	ListAcls(direction string, externalIDs map[string]string) ([]ovnnb.ACL, error)
	CreateAclsOps(parentName, parentType string, acls ...*ovnnb.ACL) ([]ovsdb.Operation, error)
	GetAddressSet(name string, ignoreNotFound bool) (*ovnnb.AddressSet, error)
	UpdateAddressSet(as *ovnnb.AddressSet, fields ...any) error
}

func storeOf(nb ovs.NbClient) (store, error) {
	s, ok := nb.(store)
	if !ok {
		return nil, fmt.Errorf("northbound client %T cannot program security groups", nb)
	}
	return s, nil
}

// Sync creates the port group and the address sets and replaces the ACLs. The caller owns
// the members of the port group and of the address sets.
//
// A rule that is not valid is ErrInvalidRule and the old ACLs stay. A rule that names a
// missing group is a MissingGroupsError. A group that has no ACLs yet and cannot get its
// rules drops everything, so its ports are never open.
func Sync(nb ovs.NbClient, owner netapi.Owner, portGroup string, spec netv1.SecurityGroupSpec, remote Remote) error {
	if !portGroupName.MatchString(portGroup) {
		return fmt.Errorf("port group name %q must match %s", portGroup, portGroupName)
	}
	s, err := storeOf(nb)
	if err != nil {
		return err
	}
	current, err := s.ListAcls("", map[string]string{parentKey: portGroup})
	if err != nil {
		return err
	}
	current = slices.DeleteFunc(current, func(acl ovnnb.ACL) bool { return !managed(acl) })

	compiled, refused := compile(portGroup, spec, remote)
	var missing *MissingGroupsError
	if refused != nil && (!errors.As(refused, &missing) || !missing.Applied) {
		if len(current) != 0 {
			return refused
		}
		compiled.acls = defaults(portGroup)
	}

	if err := ensureGroup(s, owner, portGroup, compiled.remotes); err != nil {
		return errors.Join(refused, err)
	}
	if err := replace(s, owner, portGroup, current, compiled.acls); err != nil {
		return errors.Join(refused, err)
	}
	return refused
}

// Delete removes the port group, the address sets and the ACLs.
func Delete(nb ovs.NbClient, portGroup string) error {
	s, err := storeOf(nb)
	if err != nil {
		return err
	}
	exists, err := s.PortGroupExists(portGroup)
	if err != nil {
		return err
	}
	if exists {
		current, err := s.ListAcls("", map[string]string{parentKey: portGroup})
		if err != nil {
			return err
		}
		ops, err := removal(s, portGroup, slices.DeleteFunc(current, func(acl ovnnb.ACL) bool { return !managed(acl) }))
		if err != nil {
			return err
		}
		if err := s.Transact("sg-acls-del", ops); err != nil {
			return fmt.Errorf("delete acls of port group %s: %w", portGroup, err)
		}
		if err := s.DeletePortGroup(portGroup); err != nil {
			return err
		}
	}
	v4, v6 := AddressSetNames(portGroup)
	return s.DeleteAddressSet(v4, v6)
}

// managed says whether an ACL of the port group is one that Sync replaces: its own, or one
// without an owner, which an earlier release wrote.
func managed(acl ovnnb.ACL) bool {
	value, owned := acl.ExternalIDs[netapi.OwnerKey]
	if !owned {
		return true
	}
	writer, _, err := netapi.ParseOwner(value)
	return err == nil && writer == netapi.WriterSecurityGroup
}

func ensureGroup(s store, owner netapi.Owner, portGroup string, remotes []string) error {
	ids := map[string]string{"type": "security_group"}
	current, err := s.GetPortGroup(portGroup, true)
	if err != nil {
		return err
	}
	if current != nil {
		maps.Copy(ids, current.ExternalIDs)
	}
	maps.Copy(ids, owner.ExternalIDs(netapi.WriterSecurityGroup))
	if err := s.CreatePortGroup(portGroup, ids); err != nil {
		return err
	}

	v4, v6 := AddressSetNames(portGroup)
	for _, name := range []string{v4, v6} {
		if err := ensureAddressSet(s, owner, name); err != nil {
			return err
		}
	}
	// A rule that names an address set which does not exist is ignored by OVN.
	for _, remote := range remotes {
		v4, v6 := AddressSetNames(remote)
		for _, name := range []string{v4, v6} {
			if err := s.CreateAddressSet(name, nil); err != nil {
				return err
			}
		}
	}
	return nil
}

func ensureAddressSet(s store, owner netapi.Owner, name string) error {
	ids := owner.ExternalIDs(netapi.WriterSecurityGroup)
	current, err := s.GetAddressSet(name, true)
	if err != nil {
		return err
	}
	if current == nil {
		return s.CreateAddressSet(name, ids)
	}
	if current.ExternalIDs[netapi.OwnerKey] == ids[netapi.OwnerKey] {
		return nil
	}
	merged := maps.Clone(current.ExternalIDs)
	if merged == nil {
		merged = map[string]string{}
	}
	maps.Copy(merged, ids)
	current.ExternalIDs = merged
	return s.UpdateAddressSet(current, &current.ExternalIDs)
}

// replace swaps the ACLs in one transaction, so that a port never misses one.
func replace(s store, owner netapi.Owner, portGroup string, current []ovnnb.ACL, wanted []aclSpec) error {
	value := owner.Value(netapi.WriterSecurityGroup)
	if upToDate(current, wanted, value) {
		return nil
	}
	ops, err := removal(s, portGroup, current)
	if err != nil {
		return err
	}
	rows := make([]*ovnnb.ACL, 0, len(wanted))
	for _, w := range wanted {
		rows = append(rows, &ovnnb.ACL{
			UUID:        ovsclient.NamedUUID(),
			Direction:   w.direction,
			Priority:    w.priority,
			Match:       w.match,
			Action:      w.action,
			Tier:        util.NetpolACLTier,
			ExternalIDs: map[string]string{parentKey: portGroup, "vendor": util.VendorTag, netapi.OwnerKey: value},
		})
	}
	create, err := s.CreateAclsOps(portGroup, portGroupType, rows...)
	if err != nil {
		return err
	}
	if err := s.Transact("sg-acls-replace", append(ops, create...)); err != nil {
		return fmt.Errorf("replace acls of port group %s: %w", portGroup, err)
	}
	return nil
}

func upToDate(current []ovnnb.ACL, wanted []aclSpec, owner string) bool {
	if len(current) != len(wanted) {
		return false
	}
	have := make(map[aclSpec]bool, len(current))
	for _, acl := range current {
		if acl.Tier != util.NetpolACLTier || acl.ExternalIDs[netapi.OwnerKey] != owner {
			return false
		}
		have[aclSpec{acl.Direction, acl.Priority, acl.Match, acl.Action}] = true
	}
	return !slices.ContainsFunc(wanted, func(w aclSpec) bool { return !have[w] })
}

// removal takes the managed ACLs off the port group. Without an owner it takes the rows
// that no public object owns, else the rows of that owner.
func removal(s store, portGroup string, current []ovnnb.ACL) ([]ovsdb.Operation, error) {
	owners := map[string]bool{}
	for _, acl := range current {
		owners[acl.ExternalIDs[netapi.OwnerKey]] = true
	}
	var ops []ovsdb.Operation
	for _, owner := range slices.Sorted(maps.Keys(owners)) {
		var filter map[string]string
		if owner != "" {
			filter = map[string]string{netapi.OwnerKey: owner}
		}
		remove, err := s.DeleteAclsOps(portGroup, portGroupType, "", filter)
		if err != nil {
			return nil, err
		}
		ops = append(ops, remove...)
	}
	return ops, nil
}
