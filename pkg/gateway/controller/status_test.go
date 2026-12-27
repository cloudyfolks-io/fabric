package controller

import (
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	gwv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/cloudyfolks-io/fabric/pkg/gateway"
)

// Two controllers that each move the entries of the other would write without end.
func TestParentsKeepTheirPlace(t *testing.T) {
	since := metav1.Unix(1000, 0)
	ours := func(parent string, status metav1.ConditionStatus) gwv1.RouteParentStatus {
		return gwv1.RouteParentStatus{
			ParentRef: gwv1.ParentReference{Name: gwv1.ObjectName(parent)}, ControllerName: gateway.ControllerName,
			Conditions: []metav1.Condition{{Type: "Accepted", Status: status, Reason: "Accepted", LastTransitionTime: since}},
		}
	}
	other := gwv1.RouteParentStatus{ParentRef: gwv1.ParentReference{Name: "x"}, ControllerName: "example.com/other"}

	desired := ours("a", metav1.ConditionTrue)
	desired.Conditions[0].LastTransitionTime = metav1.Time{}
	got := parents(
		[]gwv1.RouteParentStatus{ours("gone", metav1.ConditionTrue), ours("a", metav1.ConditionTrue), other},
		[]gwv1.RouteParentStatus{desired, ours("new", metav1.ConditionTrue)},
	)
	require.Equal(t, []gwv1.RouteParentStatus{ours("a", metav1.ConditionTrue), other, ours("new", metav1.ConditionTrue)}, got,
		"the time of the last transition stays too")
}
