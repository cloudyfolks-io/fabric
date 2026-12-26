package v1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// SubnetSpec is a range of a Network that pods attach to.
//
// +kubebuilder:validation:XValidation:rule="(has(self.publicIPv6) && self.publicIPv6) == (has(oldSelf.publicIPv6) && oldSelf.publicIPv6)",message="publicIPv6 is immutable"
// +kubebuilder:validation:XValidation:rule="!has(self.publicIPv6) || !self.publicIPv6 || self.cidrs.all(c, isCIDR(c) && cidr(c).ip().family() == 4)",message="with publicIPv6 cidrs has no IPv6 range"
// +kubebuilder:validation:XValidation:rule="!has(self.gateway) || !isIP(self.gateway) || self.cidrs.exists(c, isCIDR(c) && cidr(c).containsIP(self.gateway))",message="gateway must be inside cidrs"
// +kubebuilder:validation:XValidation:rule="!has(self.isolationExceptions) || (has(self.isolated) && self.isolated)",message="isolationExceptions needs isolated"
type SubnetSpec struct {
	// The Network of the Subnet.
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="networkRef is immutable"
	NetworkRef ObjectRef `json:"networkRef"`
	// One range per address family, inside the ranges of the Network.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=2
	// +kubebuilder:validation:items:MaxLength=43
	// +kubebuilder:validation:XValidation:rule="self.all(c, isCIDR(c) && string(cidr(c).masked()) == c)",message="cidrs must be canonical CIDRs"
	// +kubebuilder:validation:XValidation:rule="self.size() < 2 || !isCIDR(self[0]) || !isCIDR(self[1]) || cidr(self[0]).ip().family() != cidr(self[1]).ip().family()",message="cidrs has one range per address family"
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="cidrs is immutable"
	// +listType=atomic
	CIDRs []string `json:"cidrs"`
	// The gateway address. Default is the first address of the range.
	// +kubebuilder:validation:MaxLength=45
	// +kubebuilder:validation:XValidation:rule="isIP(self)",message="gateway must be an IP address"
	// +optional
	Gateway string `json:"gateway,omitempty"`
	// Pods of the namespace of the Subnet that name no Subnet attach to it. A namespace
	// has one: the oldest, a younger one is refused.
	// +optional
	Default bool `json:"default,omitempty"`
	// Addresses that are never allocated: "a" or "a..b".
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:MaxLength=92
	// +kubebuilder:validation:XValidation:rule="self.all(x, x.split('..').size() <= 2 && x.split('..').all(p, isIP(p)))",message="excludeIPs takes addresses and ranges a..b"
	// +listType=atomic
	// +optional
	ExcludeIPs []string `json:"excludeIPs,omitempty"`
	// DHCP of the Subnet.
	// +optional
	DHCP *DHCP `json:"dhcp,omitempty"`
	// The DNSZones of the namespace that ports of the Subnet resolve.
	// +kubebuilder:validation:MaxItems=8
	// +listType=atomic
	// +optional
	DNSZoneRefs []LocalRef `json:"dnsZoneRefs,omitempty"`
	// No traffic between ports and none to other Subnets.
	// +optional
	Isolated bool `json:"isolated,omitempty"`
	// What an isolated Subnet still allows.
	// +optional
	IsolationExceptions *IsolationExceptions `json:"isolationExceptions,omitempty"`
	// The default and the highest bandwidth of a port.
	// +optional
	Bandwidth *Bandwidth `json:"bandwidth,omitempty"`
	// Gives the Subnet a public IPv6 range.
	// +optional
	PublicIPv6 bool `json:"publicIPv6,omitempty"`
	// The namespaces whose pods may attach.
	// +optional
	AllowedNamespaces AllowedNamespaces `json:"allowedNamespaces,omitzero"`
}

// DHCP configures the DHCP server of a Subnet.
type DHCP struct {
	Enabled bool `json:"enabled"`
	// +kubebuilder:validation:MaxItems=4
	// +kubebuilder:validation:items:MaxLength=45
	// +kubebuilder:validation:XValidation:rule="self.all(x, isIP(x))",message="dnsServers takes IP addresses"
	// +listType=atomic
	// +optional
	DNSServers []string `json:"dnsServers,omitempty"`
	// +kubebuilder:validation:Minimum=576
	// +kubebuilder:validation:Maximum=9000
	// +optional
	MTU int32 `json:"mtu,omitempty"`
}

// IsolationExceptions is what an isolated Subnet still allows. Replies always pass.
type IsolationExceptions struct {
	// Ranges that may open connections to ports of the Subnet.
	// +kubebuilder:validation:MaxItems=32
	// +kubebuilder:validation:items:MaxLength=43
	// +kubebuilder:validation:XValidation:rule="self.all(c, isCIDR(c))",message="from takes CIDRs"
	// +listType=atomic
	// +optional
	From []string `json:"from,omitempty"`
	// Ranges that ports of the Subnet may open connections to. Removing a range does not close
	// the open connections to Services that it allowed. They close when no range is left.
	// +kubebuilder:validation:MaxItems=32
	// +kubebuilder:validation:items:MaxLength=43
	// +kubebuilder:validation:XValidation:rule="self.all(c, isCIDR(c))",message="to takes CIDRs"
	// +listType=atomic
	// +optional
	To []string `json:"to,omitempty"`
}

// SubnetStatus is the observed state of a Subnet.
type SubnetStatus struct {
	Status `json:",inline"`
	// The name of the OVN switch and of its Subnet record. It is the value of the logical_switch annotation.
	// +optional
	OVNName string `json:"ovnName,omitempty"`
	// +listType=atomic
	// +optional
	Addresses []AddressUsage `json:"addresses,omitempty"`
	// The NetworkAttachmentDefinition of the Subnet, when Multus is installed.
	// +optional
	Attachment string `json:"attachment,omitempty"`
	// The delegated public IPv6 range. A value in the status never changes.
	// +optional
	PublicCIDR string `json:"publicCIDR,omitempty"`
	// +optional
	PublicGateway string `json:"publicGateway,omitempty"`
}

// Subnet is a range of a Network that pods attach to.
//
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced,shortName=snet
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Network",type=string,JSONPath=`.spec.networkRef.name`
// +kubebuilder:printcolumn:name="CIDRs",type=string,JSONPath=`.spec.cidrs`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:validation:XValidation:rule="size(self.metadata.name) <= 63 && self.metadata.name.matches('^[a-z0-9]([-a-z0-9]*[a-z0-9])?$')",message="the name must be a DNS label of at most 63 characters"
type Subnet struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// The wanted state.
	Spec SubnetSpec `json:"spec"`
	// The observed state.
	// +optional
	Status SubnetStatus `json:"status,omitempty"`
}

// SubnetList is a list of Subnet objects.
//
// +kubebuilder:object:root=true
type SubnetList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Subnet `json:"items"`
}
