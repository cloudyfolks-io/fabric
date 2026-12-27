package v1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
type BgpConfList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata"`

	Items []BgpConf `json:"items"`
}

// +genclient
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// +genclient:nonNamespaced
// +resourceName=bgp-confs
// +kubebuilder:resource:scope="Cluster",path="bgp-confs",singular="bgp-conf"
// +kubebuilder:subresource:status
// BgpConf configures the per-node FRR agent. IPv6 is not supported:
// neighbour addresses, the router id and the advertise filter must all
// be IPv4, and the agent rejects the configuration otherwise.
type BgpConf struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata"`

	Spec   BgpConfSpec   `json:"spec"`
	Status BgpConfStatus `json:"status,omitempty"`
}

// BgpConfStatus reports what every FRR agent that this configuration
// selects did with it.
type BgpConfStatus struct {
	// +optional
	// +listType=map
	// +listMapKey=node
	Nodes []BgpNodeStatus `json:"nodes,omitempty"`
}

const (
	BgpNodeStateApplied = "Applied"
	BgpNodeStatePending = "Pending"
	BgpNodeStateFailed  = "Failed"
)

type BgpNodeStatus struct {
	// +kubebuilder:validation:Required
	Node string `json:"node"`
	// Serial of the configuration the agent last rendered.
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

type BgpConfSpec struct {
	// +kubebuilder:validation:Format=int64
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=4294967295
	LocalASN uint32 `json:"localASN"`
	// +kubebuilder:validation:Format=int64
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=4294967295
	PeerASN uint32 `json:"peerASN"`
	// RouterID is the BGP router id of the node that owns this address.
	// Every BGP speaker needs its own router id, so the agent of any other
	// node ignores it, reports that in its node status and uses the IPv4
	// InternalIP of its node. The annotation
	// fabric.cloudyfolks.io/bgp_router_id on a Node sets the id of that
	// node and wins over this field.
	// +optional
	RouterID   string   `json:"routerId,omitempty"`
	Neighbours []string `json:"neighbours"`
	Password   string   `json:"password,omitempty"` //nolint:gosec // BGP password is runtime configuration, not a hardcoded secret.
	// PasswordSecretRef names the Secret with the session password. The agent
	// reads it, so the password is not in the configuration. It wins over
	// password.
	// +optional
	PasswordSecretRef *BgpSecretKeyRef `json:"passwordSecretRef,omitempty"`
	HoldTime          metav1.Duration  `json:"holdTime,omitempty"`
	KeepaliveTime     metav1.Duration  `json:"keepaliveTime,omitempty"`
	ConnectTime       metav1.Duration  `json:"connectTime,omitempty"`
	EbgpMultiHop      bool             `json:"ebgpMultiHop,omitempty"`

	GracefulRestart bool `json:"gracefulRestart,omitempty"`

	// BFD sets the BFD timers of every peer with bfd: true. Without it, or
	// for a field left out, FRR uses its defaults: detect multiplier 3,
	// receive and transmit intervals 300 ms.
	// +optional
	BFD *BgpBFD `json:"bfd,omitempty"`

	NodeSelector    map[string]string `json:"nodeSelector,omitempty"`
	Peers           []BgpPeer         `json:"peers,omitempty"`
	AdvertiseFilter []string          `json:"advertiseFilter,omitempty"`

	// +optional
	// +kubebuilder:validation:items:Minimum=1
	// +kubebuilder:validation:items:Maximum=65535
	RedistributeTables []uint32 `json:"redistributeTables,omitempty"`
}

// BgpSecretKeyRef names one key of a Secret.
type BgpSecretKeyRef struct {
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	Namespace string `json:"namespace"`
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`
	// Key is "password" when empty.
	// +optional
	Key string `json:"key,omitempty"`
}

// BgpBFD holds the BFD timers that the agent renders into one FRR BFD
// profile used by every peer with bfd: true.
type BgpBFD struct {
	// DetectMultiplier is the number of control packets that may be missed
	// before the session goes down.
	// +kubebuilder:validation:Minimum=2
	// +kubebuilder:validation:Maximum=255
	// +optional
	DetectMultiplier uint32 `json:"detectMultiplier,omitempty"`
	// ReceiveIntervalMs is the shortest interval, in milliseconds, at which
	// this node wants to receive control packets.
	// +kubebuilder:validation:Minimum=10
	// +kubebuilder:validation:Maximum=60000
	// +optional
	ReceiveIntervalMs uint32 `json:"receiveIntervalMs,omitempty"`
	// TransmitIntervalMs is the shortest interval, in milliseconds, at which
	// this node sends control packets.
	// +kubebuilder:validation:Minimum=10
	// +kubebuilder:validation:Maximum=60000
	// +optional
	TransmitIntervalMs uint32 `json:"transmitIntervalMs,omitempty"`
}

type BgpPeer struct {
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	Address string `json:"address"`
	// +kubebuilder:validation:Format=int64
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=4294967295
	ASN uint32 `json:"asn,omitempty"`
	BFD bool   `json:"bfd,omitempty"`
}
