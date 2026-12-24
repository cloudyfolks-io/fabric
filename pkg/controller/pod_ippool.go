package controller

import v1 "k8s.io/api/core/v1"

// ipPoolRecordName is the IPPool record that a pod names. The name of a public IPPool
// of the namespace of the pod stands for its record.
func (c *Controller) ipPoolRecordName(_ *v1.Pod, name string) string {
	return name
}
