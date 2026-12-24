package v1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// ProviderNetworkSpec is the physical network that nodes are wired to.
type ProviderNetworkSpec struct {
	// The interface of a node.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=15
	// +kubebuilder:validation:Pattern=`^[^/\s]+$`
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="defaultInterface is immutable"
	DefaultInterface string `json:"defaultInterface"`
	// Nodes with another interface.
	// +kubebuilder:validation:MaxItems=64
	// +listType=atomic
	// +optional
	CustomInterfaces []CustomInterface `json:"customInterfaces,omitempty"`
	// +optional
	NodeSelector *metav1.LabelSelector `json:"nodeSelector,omitempty"`
	// +kubebuilder:validation:MaxItems=256
	// +kubebuilder:validation:items:MaxLength=253
	// +listType=set
	// +optional
	ExcludeNodes []string `json:"excludeNodes,omitempty"`
	// +optional
	ExchangeLinkName bool `json:"exchangeLinkName,omitempty"`
	// +optional
	AutoCreateVlanSubinterfaces bool `json:"autoCreateVlanSubinterfaces,omitempty"`
	// +optional
	PreserveVlanInterfaces bool `json:"preserveVlanInterfaces,omitempty"`
	// +kubebuilder:validation:MaxItems=256
	// +kubebuilder:validation:items:MaxLength=15
	// +kubebuilder:validation:items:Pattern=`^[a-zA-Z0-9_-]+\.[0-9]{1,4}$`
	// +listType=set
	// +optional
	VlanInterfaces []string `json:"vlanInterfaces,omitempty"`
}

// CustomInterface is the interface of some nodes.
type CustomInterface struct {
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=15
	// +kubebuilder:validation:Pattern=`^[^/\s]+$`
	Interface string `json:"interface"`
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=256
	// +kubebuilder:validation:items:MaxLength=253
	// +listType=set
	Nodes []string `json:"nodes"`
}

// ProviderNetworkStatus is the observed state of a ProviderNetwork.
type ProviderNetworkStatus struct {
	Status `json:",inline"`
	// +listType=atomic
	// +optional
	ReadyNodes []string `json:"readyNodes,omitempty"`
	// +listType=atomic
	// +optional
	NotReadyNodes []string `json:"notReadyNodes,omitempty"`
	// +listType=atomic
	// +optional
	VLANs []int32 `json:"vlans,omitempty"`
}

// ProviderNetwork is the physical network that nodes are wired to.
//
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster,shortName=pnet
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Interface",type=string,JSONPath=`.spec.defaultInterface`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type ProviderNetwork struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// The wanted state.
	Spec ProviderNetworkSpec `json:"spec"`
	// The observed state.
	// +optional
	Status ProviderNetworkStatus `json:"status,omitempty"`
}

// ProviderNetworkList is a list of ProviderNetwork objects.
//
// +kubebuilder:object:root=true
type ProviderNetworkList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ProviderNetwork `json:"items"`
}
