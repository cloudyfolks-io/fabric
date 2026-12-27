package v1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	gwv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// RoutePolicy adds what the Gateway API has no field for to HTTPRoutes. Of two policies with
// the same target the older one counts. A policy that names a rule replaces the policy of
// the route for that rule as a whole: the rule keeps no limit, source list or denied path of
// it. A rule answers 500 when the policy that counts for it is invalid. All rules of a route
// answer 500 when a policy names a rule that the route does not have.
//
// +kubebuilder:object:root=true
// +kubebuilder:resource:shortName=rpol
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Accepted",type=string,JSONPath=`.status.ancestors[*].conditions[?(@.type=="Accepted")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type RoutePolicy struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// The wanted state.
	Spec RoutePolicySpec `json:"spec"`
	// The observed state.
	// +optional
	Status gwv1.PolicyStatus `json:"status,omitzero"`
}

// RoutePolicySpec is the wanted state of a RoutePolicy.
type RoutePolicySpec struct {
	// HTTPRoutes of the namespace of the policy. sectionName names a rule.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=8
	// +kubebuilder:validation:XValidation:rule="self.all(t, t.group == 'gateway.networking.k8s.io' && t.kind == 'HTTPRoute')",message="targetRefs takes HTTPRoutes"
	// +listType=atomic
	TargetRefs []gwv1.LocalPolicyTargetReferenceWithSectionName `json:"targetRefs"`

	// Limit per source address, counted on each Envoy by itself.
	// +optional
	RateLimit *RateLimit `json:"rateLimit,omitempty"`

	// Only these source networks may use the route. Others get 403.
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:MaxLength=43
	// +kubebuilder:validation:XValidation:rule="self.all(c, isCIDR(c))",message="allowedSourceCIDRs takes CIDRs"
	// +listType=atomic
	// +optional
	AllowedSourceCIDRs []string `json:"allowedSourceCIDRs,omitempty"`

	// RE2 expressions on the raw request path. A match gets 403. Envoy matches bytes: \p, \P
	// and escapes above \xFF make the policy invalid.
	// +kubebuilder:validation:MaxItems=8
	// +kubebuilder:validation:items:MaxLength=256
	// +listType=atomic
	// +optional
	DeniedPathRegexes []string `json:"deniedPathRegexes,omitempty"`
}

// RateLimit is a token bucket.
type RateLimit struct {
	// +kubebuilder:validation:Minimum=1
	RequestsPerSecond int32 `json:"requestsPerSecond"`
	// +kubebuilder:validation:Minimum=1
	Burst int32 `json:"burst"`
}

// RoutePolicyList is a list of RoutePolicy objects.
//
// +kubebuilder:object:root=true
type RoutePolicyList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []RoutePolicy `json:"items"`
}
