package v1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// PrivateIPSpec reserves an address of a Subnet that workloads can move between them.
//
// +kubebuilder:validation:XValidation:rule="has(self.address) == has(oldSelf.address)",message="address is immutable"
type PrivateIPSpec struct {
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="subnetRef is immutable"
	SubnetRef LocalRef `json:"subnetRef"`
	// A fixed address. Empty means one is allocated.
	// +kubebuilder:validation:MaxLength=45
	// +kubebuilder:validation:XValidation:rule="isIP(self)",message="address must be an IP address"
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="address is immutable"
	// +optional
	Address string `json:"address,omitempty"`
	// The workloads that may use the address.
	// +kubebuilder:validation:MaxItems=8
	// +kubebuilder:validation:XValidation:rule="self.all(h, h.kind in ['Pod','VirtualMachine'])",message="holders are pods and virtual machines"
	// +listType=atomic
	// +optional
	Holders []WorkloadRef `json:"holders,omitempty"`
}

// PrivateIPStatus is the observed state of a PrivateIP.
type PrivateIPStatus struct {
	Status `json:",inline"`
	// +listType=atomic
	// +optional
	Addresses []string `json:"addresses,omitempty"`
	// +optional
	MAC string `json:"mac,omitempty"`
}

// PrivateIP is a reserved address of a Subnet.
//
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced,shortName=pip
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Subnet",type=string,JSONPath=`.spec.subnetRef.name`
// +kubebuilder:printcolumn:name="Addresses",type=string,JSONPath=`.status.addresses`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:validation:XValidation:rule="size(self.metadata.name) <= 63 && self.metadata.name.matches('^[a-z0-9]([-a-z0-9]*[a-z0-9])?$')",message="the name must be a DNS label of at most 63 characters"
type PrivateIP struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// The wanted state.
	Spec PrivateIPSpec `json:"spec"`
	// The observed state.
	// +optional
	Status PrivateIPStatus `json:"status,omitempty"`
}

// PrivateIPList is a list of PrivateIP objects.
//
// +kubebuilder:object:root=true
type PrivateIPList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []PrivateIP `json:"items"`
}
