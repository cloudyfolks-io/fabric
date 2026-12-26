package v1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// Values of NetworkPeeringStatus.Phase.
const (
	PeeringPendingAcceptance = "PendingAcceptance"
	PeeringActive            = "Active"
)

// NetworkPeeringSpec is one side of a connection between two Networks. It is active when both sides name each other.
type NetworkPeeringSpec struct {
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="networkRef is immutable"
	NetworkRef LocalRef `json:"networkRef"`
	// The other Network.
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="peerRef is immutable"
	PeerRef ObjectRef `json:"peerRef"`
	// Remote ranges to import. Empty means all the ranges of the peer. A range outside of
	// them is imported only when it is named here and the NetworkPeering of the peer
	// exports a range that contains it. What another peer of that Network sends here through
	// it is dropped unless a range here names its source; a default route names nobody.
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:MaxLength=43
	// +kubebuilder:validation:XValidation:rule="self.all(c, isCIDR(c) && string(cidr(c).masked()) == c)",message="routes must be canonical CIDRs"
	// +listType=set
	// +optional
	Routes []string `json:"routes,omitempty"`
	// What the peer may reach through this Network beyond its own ranges. Empty means
	// nothing. A default route makes the peer leave through this Network.
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:MaxLength=43
	// +kubebuilder:validation:XValidation:rule="self.all(c, isCIDR(c) && string(cidr(c).masked()) == c)",message="exports must be canonical CIDRs"
	// +listType=set
	// +optional
	Exports []string `json:"exports,omitempty"`
}

// NetworkPeeringStatus is the observed state of a NetworkPeering.
type NetworkPeeringStatus struct {
	Status `json:",inline"`
	// +kubebuilder:validation:Enum=PendingAcceptance;Active
	// +optional
	Phase string `json:"phase,omitempty"`
	// The addresses of the link between the two routers. A value in the status never changes.
	// +optional
	ConnectCIDR string `json:"connectCIDR,omitempty"`
	// The ranges the router reaches through the peering.
	// +listType=atomic
	// +optional
	Routes []string `json:"routes,omitempty"`
}

// NetworkPeering connects two Networks.
//
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced,shortName=peering
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Network",type=string,JSONPath=`.spec.networkRef.name`
// +kubebuilder:printcolumn:name="Peer",type=string,JSONPath=`.spec.peerRef.name`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:validation:XValidation:rule="size(self.metadata.name) <= 63 && self.metadata.name.matches('^[a-z0-9]([-a-z0-9]*[a-z0-9])?$')",message="the name must be a DNS label of at most 63 characters"
type NetworkPeering struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// The wanted state.
	Spec NetworkPeeringSpec `json:"spec"`
	// The observed state.
	// +optional
	Status NetworkPeeringStatus `json:"status,omitempty"`
}

// NetworkPeeringList is a list of NetworkPeering objects.
//
// +kubebuilder:object:root=true
type NetworkPeeringList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []NetworkPeering `json:"items"`
}
