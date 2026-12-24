package v1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// RuleAction says what a rule does with a packet it matches.
//
// +kubebuilder:validation:Enum=Allow;Deny
type RuleAction string

const (
	RuleAllow RuleAction = "Allow"
	RuleDeny  RuleAction = "Deny"
)

// RuleProtocol is the protocol that a rule matches.
//
// +kubebuilder:validation:Enum=All;TCP;UDP;SCTP;ICMP
type RuleProtocol string

const (
	RuleProtocolAll  RuleProtocol = "All"
	RuleProtocolTCP  RuleProtocol = "TCP"
	RuleProtocolUDP  RuleProtocol = "UDP"
	RuleProtocolSCTP RuleProtocol = "SCTP"
	RuleProtocolICMP RuleProtocol = "ICMP"
)

// SecurityGroupSpec filters the ports that name the group. What no rule allows is dropped.
type SecurityGroupSpec struct {
	// Rules for traffic towards a port.
	// +kubebuilder:validation:MaxItems=100
	// +listType=atomic
	// +optional
	Ingress []IngressRule `json:"ingress,omitempty"`
	// Rules for traffic from a port.
	// +kubebuilder:validation:MaxItems=100
	// +listType=atomic
	// +optional
	Egress []EgressRule `json:"egress,omitempty"`
}

// RuleMatch is what ingress and egress rules share.
//
// +kubebuilder:validation:XValidation:rule="!has(self.ports) || self.protocol in ['TCP','UDP','SCTP']",message="ports needs protocol TCP, UDP or SCTP"
type RuleMatch struct {
	// +kubebuilder:default=Allow
	// +optional
	Action RuleAction `json:"action,omitempty"`
	// Lower is evaluated first. At equal priority Deny wins.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=1000
	// +kubebuilder:default=500
	// +optional
	Priority int32 `json:"priority,omitempty"`
	// +kubebuilder:default=All
	// +optional
	Protocol RuleProtocol `json:"protocol,omitempty"`
	// One port "22" or one range "80-443". Empty means every port.
	// +kubebuilder:validation:MaxLength=11
	// +kubebuilder:validation:Pattern=`^[0-9]{1,5}(-[0-9]{1,5})?$`
	// +kubebuilder:validation:XValidation:rule="!self.matches('^[0-9]{1,5}(-[0-9]{1,5})?$') || (self.split('-').all(p, int(p) >= 1 && int(p) <= 65535) && int(self.split('-')[0]) <= int(self.split('-')[self.split('-').size() - 1]))",message="ports are 1 to 65535, the lower one first"
	// +optional
	Ports string `json:"ports,omitempty"`
}

// Peer is the other end of a rule.
//
// +kubebuilder:validation:XValidation:rule="has(self.cidr) != has(self.securityGroupRef)",message="set exactly one of cidr and securityGroupRef"
type Peer struct {
	// +kubebuilder:validation:MaxLength=43
	// +kubebuilder:validation:XValidation:rule="isCIDR(self)",message="cidr must be a CIDR"
	// +optional
	CIDR string `json:"cidr,omitempty"`
	// A SecurityGroup of the same namespace.
	// +optional
	SecurityGroupRef *LocalRef `json:"securityGroupRef,omitempty"`
}

// IngressRule matches traffic towards a port.
type IngressRule struct {
	RuleMatch `json:",inline"`
	From      Peer `json:"from"`
}

// EgressRule matches traffic from a port.
type EgressRule struct {
	RuleMatch `json:",inline"`
	To        Peer `json:"to"`
}

// SecurityGroupStatus is the observed state of a SecurityGroup.
type SecurityGroupStatus struct {
	Status `json:",inline"`
	// The name of the group in OVN. It is the value of the security_groups annotation.
	// +optional
	OVNName string `json:"ovnName,omitempty"`
}

// SecurityGroup filters the ports that name it.
//
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced,shortName=secgroup
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:validation:XValidation:rule="size(self.metadata.name) <= 63 && self.metadata.name.matches('^[a-z0-9]([-a-z0-9]*[a-z0-9])?$')",message="the name must be a DNS label of at most 63 characters"
type SecurityGroup struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// The wanted state.
	Spec SecurityGroupSpec `json:"spec"`
	// The observed state.
	// +optional
	Status SecurityGroupStatus `json:"status,omitempty"`
}

// SecurityGroupList is a list of SecurityGroup objects.
//
// +kubebuilder:object:root=true
type SecurityGroupList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []SecurityGroup `json:"items"`
}
