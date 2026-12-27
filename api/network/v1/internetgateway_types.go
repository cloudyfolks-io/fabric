package v1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// InternetGatewaySpec lets a Network, or some of its Subnets, leave with one public address.
type InternetGatewaySpec struct {
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="networkRef is immutable"
	NetworkRef   LocalRef `json:"networkRef"`
	ElasticIPRef LocalRef `json:"elasticIPRef"`
	// Empty means the whole Network.
	// +kubebuilder:validation:MaxItems=64
	// +listType=atomic
	// +optional
	SubnetRefs []LocalRef `json:"subnetRefs,omitempty"`
}

// InternetGatewayStatus is the observed state of an InternetGateway.
type InternetGatewayStatus struct {
	Status `json:",inline"`
	// The public address in use.
	// +optional
	Address string `json:"address,omitempty"`
	// The old SNAT rules for status.address. Only the converter sets this.
	// Cleared when OVN has adopted or replaced the rules.
	// +optional
	LegacySNAT *LegacySNAT `json:"legacySNAT,omitempty"`
}

// LegacySNAT identifies the exact sources of a converted gateway on its original router.
type LegacySNAT struct {
	Router string `json:"router"`
	// +listType=set
	Sources []string `json:"sources"`
}

// InternetGateway is the way out of a Network with a public address of its own.
//
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced,shortName=igw
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Network",type=string,JSONPath=`.spec.networkRef.name`
// +kubebuilder:printcolumn:name="ElasticIP",type=string,JSONPath=`.spec.elasticIPRef.name`
// +kubebuilder:printcolumn:name="Address",type=string,JSONPath=`.status.address`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:validation:XValidation:rule="size(self.metadata.name) <= 63 && self.metadata.name.matches('^[a-z0-9]([-a-z0-9]*[a-z0-9])?$')",message="the name must be a DNS label of at most 63 characters"
type InternetGateway struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// The wanted state.
	Spec InternetGatewaySpec `json:"spec"`
	// The observed state.
	// +optional
	Status InternetGatewayStatus `json:"status,omitempty"`
}

// InternetGatewayList is a list of InternetGateway objects.
//
// +kubebuilder:object:root=true
type InternetGatewayList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []InternetGateway `json:"items"`
}
