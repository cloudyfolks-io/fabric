package v1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// Values of ExternalNetworkSpec.Purpose.
const (
	PurposeAddresses      = "Addresses"
	PurposeTransit        = "Transit"
	PurposeSharedServices = "SharedServices"
)

// Values of ExternalNetworkSpec.Announce.
const (
	AnnounceL2  = "L2"
	AnnounceBGP = "BGP"
)

// ExternalNetworkSpec is a network outside of the overlay.
//
// +kubebuilder:validation:XValidation:rule="has(self.providerNetworkRef) || self.announce == 'BGP'",message="providerNetworkRef is required without announce BGP"
// +kubebuilder:validation:XValidation:rule="has(self.providerNetworkRef) == has(oldSelf.providerNetworkRef)",message="providerNetworkRef is immutable"
// +kubebuilder:validation:XValidation:rule="(has(self.vlanId) ? self.vlanId : 0) == (has(oldSelf.vlanId) ? oldSelf.vlanId : 0)",message="vlanId is immutable"
// +kubebuilder:validation:XValidation:rule="has(self.gateways) || self.announce == 'BGP'",message="gateways is required without announce BGP"
// +kubebuilder:validation:XValidation:rule="!has(self.gateways) || self.gateways.all(g, !isIP(g) || self.cidrs.exists(c, isCIDR(c) && cidr(c).containsIP(g)))",message="gateways must be inside cidrs"
// +kubebuilder:validation:XValidation:rule="self.announce != 'BGP' || has(self.bgpTransitRef)",message="announce BGP needs bgpTransitRef"
// +kubebuilder:validation:XValidation:rule="(self.purpose == 'SharedServices') == has(self.sharedServices)",message="set sharedServices with purpose SharedServices and only then"
// +kubebuilder:validation:XValidation:rule="!has(self.sharedServices) || !isCIDR(self.sharedServices.identityRange) || self.cidrs.exists(c, isCIDR(c) && cidr(c).containsCIDR(self.sharedServices.identityRange))",message="identityRange must be inside cidrs"
type ExternalNetworkSpec struct {
	// The ProviderNetwork that carries the network.
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="providerNetworkRef is immutable"
	// +optional
	ProviderNetworkRef *LocalRef `json:"providerNetworkRef,omitempty"`
	// 0 means untagged.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=4094
	// +optional
	VlanID int32 `json:"vlanId,omitempty"`
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=8
	// +kubebuilder:validation:items:MaxLength=43
	// +kubebuilder:validation:XValidation:rule="self.all(c, isCIDR(c) && string(cidr(c).masked()) == c)",message="cidrs must be canonical CIDRs"
	// +listType=set
	CIDRs []string `json:"cidrs"`
	// One gateway per address family.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=2
	// +kubebuilder:validation:items:MaxLength=45
	// +kubebuilder:validation:XValidation:rule="self.all(g, isIP(g))",message="gateways takes IP addresses"
	// +kubebuilder:validation:XValidation:rule="self.size() < 2 || !isIP(self[0]) || !isIP(self[1]) || ip(self[0]).family() != ip(self[1]).family()",message="gateways has one address per family"
	// +listType=atomic
	// +optional
	Gateways []string `json:"gateways,omitempty"`
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:MaxLength=92
	// +kubebuilder:validation:XValidation:rule="self.all(x, x.split('..').size() <= 2 && x.split('..').all(p, isIP(p)))",message="excludeIPs takes addresses and ranges a..b"
	// +listType=atomic
	// +optional
	ExcludeIPs []string `json:"excludeIPs,omitempty"`
	// What the network is for.
	// +kubebuilder:validation:Enum=Addresses;Transit;SharedServices
	// +kubebuilder:default=Addresses
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="purpose is immutable"
	// +optional
	Purpose string `json:"purpose,omitempty"`
	// How addresses are announced.
	// +kubebuilder:validation:Enum=L2;BGP
	// +kubebuilder:default=L2
	// +optional
	Announce string `json:"announce,omitempty"`
	// The ExternalNetwork that carries the router ports, with announce BGP.
	// +optional
	BGPTransitRef *LocalRef `json:"bgpTransitRef,omitempty"`
	// The network that is used when none is named. One per purpose Addresses.
	// +optional
	Default bool `json:"default,omitempty"`
	// The namespaces that may use the network. Default is all.
	// +kubebuilder:default={from: All}
	// +optional
	AllowedNamespaces AllowedNamespaces `json:"allowedNamespaces,omitzero"`
	// The Services of type LoadBalancer that take addresses here.
	// +optional
	ServiceSelector *metav1.LabelSelector `json:"serviceSelector,omitempty"`
	// +optional
	SharedServices *SharedServices `json:"sharedServices,omitempty"`
	// Public IPv6 that Subnets get.
	// +optional
	IPv6Delegation *IPv6Delegation `json:"ipv6Delegation,omitempty"`
}

// SharedServices is a network that many Networks attach to. Each gets one identity address.
type SharedServices struct {
	// The addresses that become identities.
	// +kubebuilder:validation:MaxLength=43
	// +kubebuilder:validation:XValidation:rule="isCIDR(self)",message="identityRange must be a CIDR"
	IdentityRange string `json:"identityRange"`
	// The ranges that every member reaches. All other addresses of the network cannot reach each other.
	// +kubebuilder:validation:MaxItems=16
	// +kubebuilder:validation:items:MaxLength=43
	// +kubebuilder:validation:XValidation:rule="self.all(c, isCIDR(c))",message="reachableCIDRs takes CIDRs"
	// +listType=atomic
	// +optional
	ReachableCIDRs []string `json:"reachableCIDRs,omitempty"`
	// The router of the cluster attaches too, so that platform pods can serve here.
	// +optional
	AttachClusterRouter bool `json:"attachClusterRouter,omitempty"`
}

// IPv6Delegation is a public prefix that Subnets get ranges of.
type IPv6Delegation struct {
	// +kubebuilder:validation:MaxLength=49
	// +kubebuilder:validation:XValidation:rule="isCIDR(self) && cidr(self).ip().family() == 6 && cidr(self).prefixLength() <= 64",message="prefix must be an IPv6 prefix of /64 or shorter"
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="prefix is immutable"
	Prefix string `json:"prefix"`
	// +kubebuilder:validation:Minimum=56
	// +kubebuilder:validation:Maximum=64
	// +kubebuilder:default=64
	// +optional
	SubnetPrefixLength int32 `json:"subnetPrefixLength,omitempty"`
}

// ExternalNetworkStatus is the observed state of an ExternalNetwork.
type ExternalNetworkStatus struct {
	Status `json:",inline"`
	// +optional
	OVNName string `json:"ovnName,omitempty"`
	// +optional
	Available int64 `json:"available,omitempty"`
	// +optional
	InUse int64 `json:"inUse,omitempty"`
}

// ExternalNetwork is a network outside of the overlay that addresses come from.
//
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster,shortName=extnet
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="CIDRs",type=string,JSONPath=`.spec.cidrs`
// +kubebuilder:printcolumn:name="VLAN",type=integer,JSONPath=`.spec.vlanId`
// +kubebuilder:printcolumn:name="Purpose",type=string,JSONPath=`.spec.purpose`
// +kubebuilder:printcolumn:name="Announce",type=string,JSONPath=`.spec.announce`
// +kubebuilder:printcolumn:name="Default",type=boolean,JSONPath=`.spec.default`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type ExternalNetwork struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// The wanted state.
	Spec ExternalNetworkSpec `json:"spec"`
	// The observed state.
	// +optional
	Status ExternalNetworkStatus `json:"status,omitempty"`
}

// ExternalNetworkList is a list of ExternalNetwork objects.
//
// +kubebuilder:object:root=true
type ExternalNetworkList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ExternalNetwork `json:"items"`
}
