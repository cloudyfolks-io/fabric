package controller

import (
	"context"
	"net"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
)

// ipPoolRecordName is the IPPool record that a pod names. The name of a public IPPool
// of the namespace of the pod stands for its record. The record of a pool of another
// namespace is not reachable by its own name, unless that record lists the namespace.
func (c *Controller) ipPoolRecordName(pod *corev1.Pod, name string) string {
	// The allocator trims the name, so it is checked as trimmed.
	name = strings.TrimSpace(name)
	// The annotation also takes a list of addresses.
	if c.publicAPI.reader == nil || strings.ContainsAny(name, ",;") || net.ParseIP(name) != nil {
		return name
	}
	pool := &netv1.IPPool{}
	err := c.publicAPI.reader.Get(context.Background(), client.ObjectKey{Namespace: pod.Namespace, Name: name}, pool)
	switch {
	case err == nil:
		return netapi.OVNName(pool, "", netv1.RecordName)
	case k8serrors.IsNotFound(err) || meta.IsNoMatchError(err):
		record, err := c.ippoolLister.Get(name)
		if err != nil {
			return name
		}
		owner := record.Labels[netv1.LabelOwnerNamespace]
		if owner == "" || owner == pod.Namespace || slices.Contains(record.Spec.Namespaces, pod.Namespace) {
			return name
		}
		// No record has this name, so the allocation fails.
		return netv1.RecordName(pod.Namespace, name)
	default:
		// The name must not reach the engine pool of another owner. The derived name is of
		// this namespace only, and the pod is tried again.
		klog.Errorf("failed to get the IPPool %s/%s: %v", pod.Namespace, name, err)
		return netv1.RecordName(pod.Namespace, name)
	}
}
