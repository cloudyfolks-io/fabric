package framework

import (
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
)

func TestNetReady(t *testing.T) {
	status := func(ready metav1.ConditionStatus, generation int64) netv1.Status {
		return netv1.Status{Conditions: []metav1.Condition{
			{Type: netv1.ConditionReady, Status: ready, ObservedGeneration: generation},
		}}
	}
	require.True(t, netReady(2, status(metav1.ConditionTrue, 2)))
	require.False(t, netReady(2, status(metav1.ConditionTrue, 1)), "Ready of an older spec")
	require.False(t, netReady(2, status(metav1.ConditionFalse, 2)))
	require.False(t, netReady(1, netv1.Status{}))
}
