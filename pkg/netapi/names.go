package netapi

import (
	"sigs.k8s.io/controller-runtime/pkg/client"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
)

// OVNName is the name of the OVN object and record of an object of a public kind: the one
// in its status, else the record it adopts, else the derived one.
func OVNName(obj client.Object, statusName string, derive func(namespace, name string) string) string {
	if statusName != "" {
		return statusName
	}
	if name := obj.GetAnnotations()[netv1.AnnotationRecordName]; name != "" {
		return name
	}
	return derive(obj.GetNamespace(), obj.GetName())
}
