package v1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// Values of BGPNodeStatus.State.
const (
	BGPNodeApplied = "Applied"
	BGPNodePending = "Pending"
	BGPNodeFailed  = "Failed"
)

// BGPConfigurationSpec configures the BGP speakers of the nodes. BGP sessions are IPv4.
type BGPConfigurationSpec struct {
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=4294967295
	LocalASN int64 `json:"localASN"`
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=64
	// +listType=map
	// +listMapKey=address
	Peers []BGPPeer `json:"peers"`
	// The Secret with the session password.
	// +optional
	PasswordRef *SecretKeyRef `json:"passwordRef,omitempty"`
	// +kubebuilder:validation:MaxProperties=16
	// +optional
	NodeSelector map[string]string `json:"nodeSelector,omitempty"`
	// +optional
	HoldTime *metav1.Duration `json:"holdTime,omitempty"`
	// +optional
	KeepaliveTime *metav1.Duration `json:"keepaliveTime,omitempty"`
	// +optional
	ConnectTime *metav1.Duration `json:"connectTime,omitempty"`
	// +optional
	EBGPMultiHop bool `json:"ebgpMultiHop,omitempty"`
	// +optional
	GracefulRestart bool `json:"gracefulRestart,omitempty"`
	// The BFD timers of the peers with bfd.
	// +optional
	BFD *BFDTimers `json:"bfd,omitempty"`
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:MaxLength=43
	// +listType=atomic
	// +optional
	AdvertiseFilter []string `json:"advertiseFilter,omitempty"`
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:Minimum=1
	// +kubebuilder:validation:items:Maximum=65535
	// +listType=set
	// +optional
	RedistributeTables []int64 `json:"redistributeTables,omitempty"`
}

// BGPPeer is one BGP neighbour.
type BGPPeer struct {
	// +kubebuilder:validation:MaxLength=45
	// +kubebuilder:validation:XValidation:rule="isIP(self) && ip(self).family() == 4",message="address must be an IPv4 address"
	Address string `json:"address"`
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=4294967295
	ASN int64 `json:"asn"`
	// +optional
	BFD bool `json:"bfd,omitempty"`
}

// BFDTimers are the BFD timers. A field left out takes the default of the speaker.
type BFDTimers struct {
	// +kubebuilder:validation:Minimum=2
	// +kubebuilder:validation:Maximum=255
	// +optional
	DetectMultiplier int32 `json:"detectMultiplier,omitempty"`
	// +kubebuilder:validation:Minimum=10
	// +kubebuilder:validation:Maximum=60000
	// +optional
	ReceiveIntervalMs int32 `json:"receiveIntervalMs,omitempty"`
	// +kubebuilder:validation:Minimum=10
	// +kubebuilder:validation:Maximum=60000
	// +optional
	TransmitIntervalMs int32 `json:"transmitIntervalMs,omitempty"`
}

// SecretKeyRef names one key of a Secret.
type SecretKeyRef struct {
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	Namespace string `json:"namespace"`
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:default=password
	// +optional
	Key string `json:"key,omitempty"`
}

// BGPConfigurationStatus is what the speakers did with the configuration.
type BGPConfigurationStatus struct {
	Status `json:",inline"`
	// +listType=map
	// +listMapKey=node
	// +optional
	Nodes []BGPNodeStatus `json:"nodes,omitempty"`
}

// BGPNodeStatus is the state of the speaker of one node.
type BGPNodeStatus struct {
	Node string `json:"node"`
	// The serial of the configuration the speaker last rendered.
	// +optional
	Serial string `json:"serial,omitempty"`
	// +kubebuilder:validation:Enum=Applied;Pending;Failed
	// +optional
	State string `json:"state,omitempty"`
	// +optional
	Message string `json:"message,omitempty"`
	// +optional
	LastUpdateTime metav1.Time `json:"lastUpdateTime,omitempty"`
}

// BGPConfiguration configures BGP of the nodes.
//
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster,shortName=bgpconf
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="LocalASN",type=integer,JSONPath=`.spec.localASN`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type BGPConfiguration struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// The wanted state.
	Spec BGPConfigurationSpec `json:"spec"`
	// The observed state.
	// +optional
	Status BGPConfigurationStatus `json:"status,omitempty"`
}

// BGPConfigurationList is a list of BGPConfiguration objects.
//
// +kubebuilder:object:root=true
type BGPConfigurationList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []BGPConfiguration `json:"items"`
}
