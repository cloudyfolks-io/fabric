package v1

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// RecordName is the name of the record of a Network or a Subnet, unless it adopts one.
// The hash keeps two tenants from building the same name.
func RecordName(namespace, name string) string {
	prefix := namespace + "." + name
	if len(prefix) > 46 {
		prefix = strings.TrimRight(prefix[:46], ".-")
	}
	return prefix + "." + nameHash(namespace, name)
}

// SecurityGroupRecordName is the name of the record of a SecurityGroup, unless it adopts one.
func SecurityGroupRecordName(namespace, name string) string {
	return "sg-" + nameHash(namespace, name)
}

func nameHash(namespace, name string) string {
	sum := sha256.Sum256([]byte(namespace + "/" + name))
	return hex.EncodeToString(sum[:8])
}
