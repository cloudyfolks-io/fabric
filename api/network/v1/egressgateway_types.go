package v1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// EgressGatewaySpec is the shared way out of the Networks without a gateway of their own.
type EgressGatewaySpec struct {
	// Where the public addresses are.
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="externalNetworkRef is immutable"
	ExternalNetworkRef LocalRef `json:"externalNetworkRef"`
	// The shared services ExternalNetwork whose identities are the sources.
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="viaRef is immutable"
	ViaRef LocalRef `json:"viaRef"`
	// The pool. A block of identities leaves with one of them.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=32
	// +kubebuilder:validation:items:MaxLength=45
	// +kubebuilder:validation:XValidation:rule="self.all(x, isIP(x))",message="addresses takes IP addresses"
	// +listType=set
	Addresses []string `json:"addresses"`
	// The namespaces of the Networks served. Empty selects all. Absent selects none.
	// +optional
	NetworkSelector *metav1.LabelSelector `json:"networkSelector,omitempty"`
	// The size of one block of the identity range.
	// +kubebuilder:validation:Minimum=8
	// +kubebuilder:validation:Maximum=32
	// +kubebuilder:default=26
	// +optional
	PortBlockPrefix int32 `json:"portBlockPrefix,omitempty"`
	// Outgoing TCP ports that are dropped.
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:Minimum=1
	// +kubebuilder:validation:items:Maximum=65535
	// +kubebuilder:default={25}
	// +listType=set
	// +optional
	BlockedPorts []int32 `json:"blockedPorts,omitzero"`
}

// EgressGatewayStatus is the observed state of an EgressGateway.
type EgressGatewayStatus struct {
	Status `json:",inline"`
	// The address of the egress router on the shared network. A value in the status never changes.
	// +optional
	RouterAddress string `json:"routerAddress,omitempty"`
	// The pool addresses that the gateway holds. They are written before anything uses them,
	// and they stay while a change is refused or not programmed yet.
	// +listType=set
	// +optional
	Addresses []string `json:"addresses,omitempty"`
	// The number of Networks served.
	// +optional
	Networks int32 `json:"networks,omitempty"`
}

// EgressGateway is the shared way out to the internet.
//
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster,shortName=egw
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="External",type=string,JSONPath=`.spec.externalNetworkRef.name`
// +kubebuilder:printcolumn:name="Networks",type=integer,JSONPath=`.status.networks`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type EgressGateway struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// The wanted state.
	Spec EgressGatewaySpec `json:"spec"`
	// The observed state.
	// +optional
	Status EgressGatewayStatus `json:"status,omitempty"`
}

// EgressGatewayList is a list of EgressGateway objects.
//
// +kubebuilder:object:root=true
type EgressGatewayList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []EgressGateway `json:"items"`
}
