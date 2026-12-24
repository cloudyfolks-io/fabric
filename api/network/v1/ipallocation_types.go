package v1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// IPAllocationSpec is the addresses of one interface of a workload. Fabric writes it.
type IPAllocationSpec struct {
	SubnetRef ObjectRef `json:"subnetRef"`
	// +kubebuilder:validation:MaxLength=63
	OwnerKind string `json:"ownerKind"`
	// +kubebuilder:validation:MaxLength=253
	OwnerName string `json:"ownerName"`
	// The pod that has the interface now.
	// +kubebuilder:validation:MaxLength=253
	// +optional
	PodName string `json:"podName,omitempty"`
	// +kubebuilder:validation:MaxItems=2
	// +kubebuilder:validation:items:MaxLength=45
	// +listType=atomic
	Addresses []string `json:"addresses"`
	// +kubebuilder:validation:MaxLength=17
	// +optional
	MAC string `json:"mac,omitempty"`
	// +kubebuilder:validation:MaxLength=253
	// +optional
	NodeName string `json:"nodeName,omitempty"`
}

// IPAllocation shows the addresses of a workload. It is in the namespace of the workload.
//
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced,shortName=ipa
// +kubebuilder:printcolumn:name="Owner",type=string,JSONPath=`.spec.ownerName`
// +kubebuilder:printcolumn:name="Addresses",type=string,JSONPath=`.spec.addresses`
// +kubebuilder:printcolumn:name="Subnet",type=string,JSONPath=`.spec.subnetRef.name`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type IPAllocation struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// The wanted state.
	Spec IPAllocationSpec `json:"spec"`
}

// IPAllocationList is a list of IPAllocation objects.
//
// +kubebuilder:object:root=true
type IPAllocationList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []IPAllocation `json:"items"`
}
