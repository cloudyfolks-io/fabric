package controller

import (
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/event"
)

func TestPodChanged(t *testing.T) {
	running := &corev1.Pod{Status: corev1.PodStatus{Phase: corev1.PodRunning, PodIPs: []corev1.PodIP{{IP: "10.16.0.5"}}}}
	for name, tc := range map[string]struct {
		change func(*corev1.Pod)
		want   bool
	}{
		"labels":   {func(p *corev1.Pod) { p.Labels = map[string]string{"a": "b"} }, false},
		"address":  {func(p *corev1.Pod) { p.Status.PodIPs = nil }, true},
		"finished": {func(p *corev1.Pod) { p.Status.Phase = corev1.PodSucceeded }, true},
		"deleted":  {func(p *corev1.Pod) { p.DeletionTimestamp = new(metav1.Now()) }, true},
	} {
		current := running.DeepCopy()
		tc.change(current)
		require.Equal(t, tc.want, podChanged.Update(event.UpdateEvent{ObjectOld: running, ObjectNew: current}), name)
	}
}
