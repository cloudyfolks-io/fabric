package v1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// Values of NetworkSpec.InternetAccess.
const (
	InternetAccessShared  = "Shared"
	InternetAccessPrivate = "Private"
)

// Values of NetworkStatus.Egress.
const (
	EgressNone      = "None"
	EgressShared    = "Shared"
	EgressDedicated = "Dedicated"
	EgressPrivate   = "Private"
)

// NetworkSpec is a private network with its own router.
//
// +kubebuilder:validation:XValidation:rule="!has(self.staticRoutes) || self.staticRoutes.all(r, self.cidrs.exists(c, isCIDR(c) && isIP(r.nextHop) && cidr(c).containsIP(r.nextHop)))",message="nextHop of a static route must be inside cidrs"
type NetworkSpec struct {
	// The ranges of the network. They do not overlap. Ranges are added, never removed.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=8
	// +kubebuilder:validation:items:MaxLength=43
	// +kubebuilder:validation:XValidation:rule="self.all(c, isCIDR(c) && string(cidr(c).masked()) == c)",message="cidrs must be canonical CIDRs"
	// +kubebuilder:validation:XValidation:rule="self.all(a, !isCIDR(a) || self.exists_one(b, isCIDR(b) && (cidr(a).containsCIDR(b) || cidr(b).containsCIDR(a))))",message="cidrs must not overlap"
	// +kubebuilder:validation:XValidation:rule="oldSelf.all(c, c in self)",message="a CIDR cannot be removed"
	// +listType=set
	CIDRs []string `json:"cidrs"`
	// The namespaces whose Subnets may be in this Network.
	// +optional
	AllowedNamespaces AllowedNamespaces `json:"allowedNamespaces,omitzero"`
	// The ExternalNetworks the router attaches to. Empty means the default one, attached only when something needs it.
	// +kubebuilder:validation:MaxItems=8
	// +listType=atomic
	// +optional
	ExternalNetworkRefs []LocalRef `json:"externalNetworkRefs,omitempty"`
	// Shared leaves by the shared egress when no gateway of its own exists. Private has no way out.
	// +kubebuilder:validation:Enum=Shared;Private
	// +kubebuilder:default=Shared
	// +optional
	InternetAccess string `json:"internetAccess,omitempty"`
	// Routes of the router. Never a default route.
	// +kubebuilder:validation:MaxItems=64
	// +listType=map
	// +listMapKey=cidr
	// +optional
	StaticRoutes []StaticRoute `json:"staticRoutes,omitempty"`
}

// StaticRoute sends a range to a next hop inside the Network.
type StaticRoute struct {
	// The destination.
	// +kubebuilder:validation:MaxLength=43
	// +kubebuilder:validation:XValidation:rule="isCIDR(self) && string(cidr(self).masked()) == self && cidr(self).prefixLength() != 0",message="cidr must be a canonical CIDR and not a default route"
	CIDR string `json:"cidr"`
	// An address inside spec.cidrs.
	// +kubebuilder:validation:MaxLength=45
	// +kubebuilder:validation:XValidation:rule="isIP(self)",message="nextHop must be an IP address"
	NextHop string `json:"nextHop"`
}

// NetworkStatus is the observed state of a Network.
type NetworkStatus struct {
	Status `json:",inline"`
	// The name of the OVN router and of its Vpc record.
	// +optional
	OVNName string `json:"ovnName,omitempty"`
	// The last set of ranges that passed the router's range checks. A refused
	// addition must not widen the routes or translations of a running Network.
	// +kubebuilder:validation:MaxItems=8
	// +listType=set
	// +optional
	AcceptedCIDRs []string `json:"acceptedCIDRs,omitempty"`
	// The VRF of the router. A value in the status never changes.
	// +optional
	VRFID int32 `json:"vrfID,omitempty"`
	// The Subnets of the Network.
	// +listType=atomic
	// +optional
	Subnets []NetworkSubnet `json:"subnets,omitempty"`
	// The addresses of the router on ExternalNetworks.
	// +listType=atomic
	// +optional
	ExternalAddresses []ExternalAddress `json:"externalAddresses,omitempty"`
	// The identity of the Network on each shared services network. A value in the status never changes.
	// +listType=map
	// +listMapKey=externalNetwork
	// +optional
	SharedServices []SharedServicesAttachment `json:"sharedServices,omitempty"`
	// Ranges and addresses that leave with a public address of their own.
	// +listType=atomic
	// +optional
	DedicatedSources []string `json:"dedicatedSources,omitempty"`
	// How the Network reaches the internet.
	// +kubebuilder:validation:Enum=None;Shared;Dedicated;Private
	// +optional
	Egress string `json:"egress,omitempty"`
}

// NetworkSubnet is a Subnet of a Network.
type NetworkSubnet struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	// +optional
	CIDR string `json:"cidr,omitempty"`
}

// ExternalAddress is an address of a router on an ExternalNetwork.
type ExternalAddress struct {
	ExternalNetwork string `json:"externalNetwork"`
	Address         string `json:"address"`
	// +optional
	MAC string `json:"mac,omitempty"`
}

// SharedServicesAttachment is the identity of a Network on a shared services network.
type SharedServicesAttachment struct {
	ExternalNetwork string `json:"externalNetwork"`
	Identity        string `json:"identity"`
}

// Network is a private network with its own router.
//
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced,shortName=net
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="CIDRs",type=string,JSONPath=`.spec.cidrs`
// +kubebuilder:printcolumn:name="Internet",type=string,JSONPath=`.spec.internetAccess`
// +kubebuilder:printcolumn:name="Egress",type=string,JSONPath=`.status.egress`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:validation:XValidation:rule="size(self.metadata.name) <= 63 && self.metadata.name.matches('^[a-z0-9]([-a-z0-9]*[a-z0-9])?$')",message="the name must be a DNS label of at most 63 characters"
type Network struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// The wanted state.
	Spec NetworkSpec `json:"spec"`
	// The observed state.
	// +optional
	Status NetworkStatus `json:"status,omitempty"`
}

// NetworkList is a list of Network objects.
//
// +kubebuilder:object:root=true
type NetworkList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Network `json:"items"`
}
