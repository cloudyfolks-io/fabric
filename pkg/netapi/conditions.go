package netapi

import (
	"context"

	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
)

func setCondition(s *netv1.Status, generation int64, conditionType string, status metav1.ConditionStatus, reason, message string) {
	s.ObservedGeneration = generation
	meta.SetStatusCondition(&s.Conditions, metav1.Condition{
		Type:               conditionType,
		Status:             status,
		ObservedGeneration: generation,
		Reason:             reason,
		Message:            message,
	})
}

// Accept says that the spec of this generation is valid and permitted.
func Accept(s *netv1.Status, generation int64) {
	setCondition(s, generation, netv1.ConditionAccepted, metav1.ConditionTrue, netv1.ReasonAccepted, "")
}

// Refuse says that the spec is not accepted. The object is then not Ready either.
func Refuse(s *netv1.Status, generation int64, reason, message string) {
	setCondition(s, generation, netv1.ConditionAccepted, metav1.ConditionFalse, reason, message)
	NotReady(s, generation, reason, message)
}

// Ready says that the object of this generation is programmed.
func Ready(s *netv1.Status, generation int64) {
	setCondition(s, generation, netv1.ConditionReady, metav1.ConditionTrue, netv1.ReasonReady, "")
}

// NotReady says why the object is not programmed.
func NotReady(s *netv1.Status, generation int64, reason, message string) {
	setCondition(s, generation, netv1.ConditionReady, metav1.ConditionFalse, reason, message)
}

// Publish writes the status of obj when it differs from before.
func Publish(ctx context.Context, c client.Client, obj, before client.Object) error {
	if equality.Semantic.DeepEqual(obj, before) {
		return nil
	}
	return c.Status().Patch(ctx, obj, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
}

// Older says which of two objects wins a conflict: the older one, then the smaller UID.
func Older(a, b metav1.Object) bool {
	at, bt := a.GetCreationTimestamp(), b.GetCreationTimestamp()
	if !at.Equal(&bt) {
		return at.Before(&bt)
	}
	return a.GetUID() < b.GetUID()
}
