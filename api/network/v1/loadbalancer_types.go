package v1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// Values of Listener.SessionAffinity.
const (
	SessionAffinityNone     = "None"
	SessionAffinityClientIP = "ClientIP"
)

// LoadBalancerSpec spreads connections of an address over targets.
type LoadBalancerSpec struct {
	// Where clients connect.
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="frontend is immutable"
	Frontend Frontend `json:"frontend"`
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=64
	// +listType=map
	// +listMapKey=port
	// +listMapKey=protocol
	Listeners []Listener `json:"listeners"`
}

// Frontend is the address of a LoadBalancer.
//
// +kubebuilder:validation:XValidation:rule="has(self.elasticIPRef) != has(self.internal)",message="set exactly one of elasticIPRef and internal"
type Frontend struct {
	// A public address.
	// +optional
	ElasticIPRef *LocalRef `json:"elasticIPRef,omitempty"`
	// An address of a Subnet.
	// +optional
	Internal *InternalFrontend `json:"internal,omitempty"`
}

// InternalFrontend is an address of a Subnet.
type InternalFrontend struct {
	// Another namespace is permitted only for LoadBalancers of platform namespaces.
	SubnetRef ObjectRef `json:"subnetRef"`
	// A fixed address. Empty means one is allocated.
	// +kubebuilder:validation:MaxLength=45
	// +kubebuilder:validation:XValidation:rule="isIP(self)",message="address must be an IP address"
	// +optional
	Address string `json:"address,omitempty"`
}

// Listener is one port of a LoadBalancer.
type Listener struct {
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	Port int32 `json:"port"`
	// +kubebuilder:default=TCP
	// +optional
	Protocol ForwardProtocol `json:"protocol,omitempty"`
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	TargetPort int32   `json:"targetPort"`
	Targets    Targets `json:"targets"`
	// +kubebuilder:default={}
	// +optional
	HealthCheck HealthCheck `json:"healthCheck,omitzero"`
	// +kubebuilder:validation:Enum=None;ClientIP
	// +kubebuilder:default=None
	// +optional
	SessionAffinity string `json:"sessionAffinity,omitempty"`
}

// Targets are the backends of a listener. No target at all answers nothing.
//
// +kubebuilder:validation:XValidation:rule="!(has(self.selector) && has(self.members))",message="set at most one of selector and members"
type Targets struct {
	// Pods of the namespace of the LoadBalancer.
	// +optional
	Selector *metav1.LabelSelector `json:"selector,omitempty"`
	// +kubebuilder:validation:MaxItems=256
	// +kubebuilder:validation:XValidation:rule="self.all(m, m.kind in ['Pod','VirtualMachine'])",message="members are pods and virtual machines"
	// +listType=atomic
	// +optional
	Members []WorkloadRef `json:"members,omitempty"`
}

// HealthCheck takes a target out that does not answer.
type HealthCheck struct {
	// +kubebuilder:default=true
	// +optional
	Enabled *bool `json:"enabled,omitempty"`
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:default=5
	// +optional
	IntervalSeconds int32 `json:"intervalSeconds,omitempty"`
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:default=20
	// +optional
	TimeoutSeconds int32 `json:"timeoutSeconds,omitempty"`
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:default=3
	// +optional
	SuccessThreshold int32 `json:"successThreshold,omitempty"`
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:default=3
	// +optional
	FailureThreshold int32 `json:"failureThreshold,omitempty"`
}

// LoadBalancerStatus is the observed state of a LoadBalancer.
type LoadBalancerStatus struct {
	Status `json:",inline"`
	// The address of the frontend.
	// +optional
	Address string `json:"address,omitempty"`
	// +listType=atomic
	// +optional
	Listeners []ListenerStatus `json:"listeners,omitempty"`
}

// ListenerStatus counts the targets of a listener.
type ListenerStatus struct {
	Port     int32           `json:"port"`
	Protocol ForwardProtocol `json:"protocol"`
	// +optional
	Healthy int32 `json:"healthy,omitempty"`
	// +optional
	Total int32 `json:"total,omitempty"`
}

// LoadBalancer spreads connections of an address over targets.
//
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced,shortName=lb
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Address",type=string,JSONPath=`.status.address`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:validation:XValidation:rule="size(self.metadata.name) <= 63 && self.metadata.name.matches('^[a-z0-9]([-a-z0-9]*[a-z0-9])?$')",message="the name must be a DNS label of at most 63 characters"
type LoadBalancer struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// The wanted state.
	Spec LoadBalancerSpec `json:"spec"`
	// The observed state.
	// +optional
	Status LoadBalancerStatus `json:"status,omitempty"`
}

// LoadBalancerList is a list of LoadBalancer objects.
//
// +kubebuilder:object:root=true
type LoadBalancerList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []LoadBalancer `json:"items"`
}
