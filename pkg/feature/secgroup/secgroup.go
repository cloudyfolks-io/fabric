// Package secgroup compiles a SecurityGroup into the ACLs of a port group.
package secgroup

import (
	"fmt"
	"strings"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/ovs"
)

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

// Sync creates the port group and the address sets and replaces the ACLs. The caller owns
// the members of the port group and of the address sets.
func Sync(ovs.NbClient, netapi.Owner, string, netv1.SecurityGroupSpec, Remote) error {
	return netapi.NotBuilt("secgroup.Sync")
}

// Delete removes the port group, the address sets and the ACLs.
func Delete(ovs.NbClient, string) error {
	return netapi.NotBuilt("secgroup.Delete")
}

// LegacyGroup is a security group record of an earlier release.
type LegacyGroup struct {
	Name string
	Spec fabricv1.SecurityGroupSpec
}

// LegacyProblem is what a legacy group says that a SecurityGroup cannot.
type LegacyProblem struct {
	Group   string
	Message string
}

// ConvertLegacy returns the specs of the groups, by the name of the legacy group.
func ConvertLegacy([]LegacyGroup) (map[string]netv1.SecurityGroupSpec, []LegacyProblem, error) {
	return nil, nil, netapi.NotBuilt("secgroup.ConvertLegacy")
}
