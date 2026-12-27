package netapi

import (
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/types"

	"github.com/cloudyfolks-io/fabric/pkg/util"
)

// OwnerKey is the external_ids key of every OVN row that a public object causes. Cleanup
// and sweeps of the engine skip each row that has it. Each writer sweeps only its own rows.
const OwnerKey = util.NetworkOwnerKey

// Writers of owned rows.
const (
	WriterProgram        = "program"
	WriterSecurityGroup  = "secgroup"
	WriterPortForward    = "portforward"
	WriterIsolation      = "isolation"
	WriterSharedServices = "sharedservices"
	WriterEgress         = "egress"
	WriterRouterPorts    = "routerports"
	WriterPrivateIP      = "privateip"
	WriterGateway        = "gateway"
)

// Owner is the public object that causes a row. Namespace is empty for cluster objects.
type Owner struct {
	Kind      string
	Namespace string
	Name      string
	UID       types.UID
}

// Value is the value of OwnerKey: "<writer>/<Kind>/<namespace>/<name>/<uid>".
func (o Owner) Value(writer string) string {
	return strings.Join([]string{writer, o.Kind, o.Namespace, o.Name, string(o.UID)}, "/")
}

// ExternalIDs is what a writer puts on a row.
func (o Owner) ExternalIDs(writer string) map[string]string {
	return map[string]string{OwnerKey: o.Value(writer)}
}

// ParseOwner reads a value of OwnerKey.
func ParseOwner(value string) (string, Owner, error) {
	parts := strings.Split(value, "/")
	if len(parts) != 5 || parts[0] == "" || parts[1] == "" || parts[3] == "" {
		return "", Owner{}, fmt.Errorf("invalid owner %q, want <writer>/<Kind>/<namespace>/<name>/<uid>", value)
	}
	return parts[0], Owner{Kind: parts[1], Namespace: parts[2], Name: parts[3], UID: types.UID(parts[4])}, nil
}

// Owned says whether a row belongs to a writer of the public API.
func Owned(externalIDs map[string]string) bool {
	_, ok := externalIDs[OwnerKey]
	return ok
}
