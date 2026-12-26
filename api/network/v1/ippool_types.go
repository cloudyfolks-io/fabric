package v1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// IPPoolSpec is a set of addresses of a Subnet that pods can allocate from.
type IPPoolSpec struct {
	SubnetRef LocalRef `json:"subnetRef"`
	// Addresses, ranges a..b and CIDRs.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=256
	// +kubebuilder:validation:items:MaxLength=92
	// +kubebuilder:validation:XValidation:rule="self.all(x, isCIDR(x) || (x.split('..').size() <= 2 && x.split('..').all(p, isIP(p))))",message="ips takes addresses, ranges a..b and CIDRs"
	// +listType=set
	IPs []string `json:"ips"`
}

// IPPoolStatus is the observed state of an IPPool.
type IPPoolStatus struct {
	Status `json:",inline"`
	// +listType=atomic
	// +optional
	Addresses []AddressUsage `json:"addresses,omitempty"`
}

// IPPool is a set of addresses of a Subnet.
//
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced,shortName=pool
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Subnet",type=string,JSONPath=`.spec.subnetRef.name`
// +kubebuilder:printcolumn:name="IPs",type=string,JSONPath=`.spec.ips`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:validation:XValidation:rule="size(self.metadata.name) <= 63 && self.metadata.name.matches('^[a-z0-9]([-a-z0-9]*[a-z0-9])?$')",message="the name must be a DNS label of at most 63 characters"
type IPPool struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// The wanted state.
	Spec IPPoolSpec `json:"spec"`
	// The observed state.
	// +optional
	Status IPPoolStatus `json:"status,omitempty"`
}

// IPPoolList is a list of IPPool objects.
//
// +kubebuilder:object:root=true
type IPPoolList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []IPPool `json:"items"`
}
