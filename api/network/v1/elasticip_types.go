package v1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// ForwardProtocol is the protocol of a port forward or of a listener.
//
// +kubebuilder:validation:Enum=TCP;UDP;SCTP
type ForwardProtocol string

const (
	ProtocolTCP  ForwardProtocol = "TCP"
	ProtocolUDP  ForwardProtocol = "UDP"
	ProtocolSCTP ForwardProtocol = "SCTP"
)

// ElasticIPSpec is a public address.
//
// +kubebuilder:validation:XValidation:rule="!(has(self.target) && has(self.portForwards))",message="set at most one of target and portForwards"
// +kubebuilder:validation:XValidation:rule="has(self.externalNetworkRef) == has(oldSelf.externalNetworkRef)",message="externalNetworkRef is immutable"
// +kubebuilder:validation:XValidation:rule="has(self.address) == has(oldSelf.address)",message="address is immutable"
type ElasticIPSpec struct {
	// Where the address comes from. Empty means the default ExternalNetwork.
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="externalNetworkRef is immutable"
	// +optional
	ExternalNetworkRef *LocalRef `json:"externalNetworkRef,omitempty"`
	// A fixed address. Empty means one is allocated.
	// +kubebuilder:validation:MaxLength=45
	// +kubebuilder:validation:XValidation:rule="isIP(self)",message="address must be an IP address"
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="address is immutable"
	// +optional
	Address string `json:"address,omitempty"`
	// The workload that gets all traffic of the address and leaves with it.
	// +optional
	Target *WorkloadRef `json:"target,omitempty"`
	// Single ports of the address that go to workloads.
	// +kubebuilder:validation:MaxItems=64
	// +listType=map
	// +listMapKey=protocol
	// +listMapKey=port
	// +optional
	PortForwards []PortForward `json:"portForwards,omitempty"`
}

// PortForward sends one port of an ElasticIP to a workload.
type PortForward struct {
	// +kubebuilder:default=TCP
	// +optional
	Protocol ForwardProtocol `json:"protocol,omitempty"`
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	Port int32 `json:"port"`
	// Default is port.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	// +optional
	TargetPort int32       `json:"targetPort,omitempty"`
	Target     WorkloadRef `json:"target"`
}

// ElasticIPStatus is the observed state of an ElasticIP.
type ElasticIPStatus struct {
	Status `json:",inline"`
	// The claim on the address. A value in the status never changes.
	// +listType=atomic
	// +optional
	Addresses []string `json:"addresses,omitempty"`
	// +optional
	ExternalNetwork string `json:"externalNetwork,omitempty"`
	// The gateways and balancers that use the address.
	// +listType=atomic
	// +optional
	UsedBy []KindName `json:"usedBy,omitempty"`
	// The floating IP to adopt or retire on the first live reconciliation.
	// Only the converter records this tuple, before the old controller stops owning it.
	// +optional
	LegacyFIP *LegacyFIP `json:"legacyFIP,omitempty"`
}

// LegacyFIP identifies one unowned dnat_and_snat row on the original router.
type LegacyFIP struct {
	Router     string `json:"router"`
	ExternalIP string `json:"externalIP"`
	LogicalIP  string `json:"logicalIP"`
}

// KindName names an object by kind and name.
type KindName struct {
	Kind string `json:"kind"`
	Name string `json:"name"`
}

// ElasticIP is a public address of a project.
//
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced,shortName=eip
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Addresses",type=string,JSONPath=`.status.addresses`
// +kubebuilder:printcolumn:name="Target",type=string,JSONPath=`.spec.target.name`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:validation:XValidation:rule="size(self.metadata.name) <= 63 && self.metadata.name.matches('^[a-z0-9]([-a-z0-9]*[a-z0-9])?$')",message="the name must be a DNS label of at most 63 characters"
type ElasticIP struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// The wanted state.
	Spec ElasticIPSpec `json:"spec"`
	// The observed state.
	// +optional
	Status ElasticIPStatus `json:"status,omitempty"`
}

// ElasticIPList is a list of ElasticIP objects.
//
// +kubebuilder:object:root=true
type ElasticIPList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ElasticIP `json:"items"`
}
