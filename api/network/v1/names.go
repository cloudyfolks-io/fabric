package v1

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// RecordName is the name of the record of a Subnet, and of the other objects that have a
// record of their own kind, unless it adopts one. The hash keeps two tenants from building the same name.
func RecordName(namespace, name string) string {
	prefix := namespace + "." + name
	if len(prefix) > 46 {
		prefix = strings.TrimRight(prefix[:46], ".-")
	}
	return prefix + "." + nameHash(namespace, name)
}

// NetworkRecordName is the name of the record of a Network, unless it adopts one. A Network
// and its Subnet may have one name, and the engine refuses a router with the name of a
// switch.
func NetworkRecordName(namespace, name string) string {
	return "vpc-" + nameHash(namespace, name)
}

// SecurityGroupRecordName is the name of the record of a SecurityGroup, unless it adopts one.
func SecurityGroupRecordName(namespace, name string) string {
	return "sg-" + nameHash(namespace, name)
}

func nameHash(namespace, name string) string {
	sum := sha256.Sum256([]byte(namespace + "/" + name))
	return hex.EncodeToString(sum[:8])
}
