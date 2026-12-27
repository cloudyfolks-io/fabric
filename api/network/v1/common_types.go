package v1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// Condition types of every kind with a status.
const (
	// ConditionAccepted says that the spec is valid and that its references resolve and are permitted.
	ConditionAccepted = "Accepted"
	// ConditionReady says that the object is programmed in OVN.
	ConditionReady = "Ready"
	// ConditionSharedServicesReady says on an ExternalNetwork that its shared services ranges can be used.
	ConditionSharedServicesReady = "SharedServicesReady"
)

// Condition reasons.
const (
	ReasonAccepted              = "Accepted"
	ReasonReady                 = "Ready"
	ReasonPending               = "Pending"
	ReasonInvalid               = "Invalid"
	ReasonRefNotFound           = "RefNotFound"
	ReasonNotPermitted          = "NotPermitted"
	ReasonCIDROverlap           = "CIDROverlap"
	ReasonCIDRReserved          = "CIDRReserved"
	ReasonCIDROutsideAllowed    = "CIDROutsideAllowed"
	ReasonAddressInUse          = "AddressInUse"
	ReasonAddressExhausted      = "AddressExhausted"
	ReasonAddressReserved       = "AddressReserved"
	ReasonConflict              = "Conflict"
	ReasonInUse                 = "InUse"
	ReasonUnsupported           = "Unsupported"
	ReasonInvalidRule           = "InvalidRule"
	ReasonRangeExhausted        = "RangeExhausted"
	ReasonBandwidthExceeded     = "BandwidthExceeded"
	ReasonSecurityGroupRequired = "SecurityGroupRequired"
	ReasonNoDelegation          = "NoDelegation"
	ReasonNoSharedServices      = "NoSharedServices"
	ReasonNotProgrammed         = "NotProgrammed"
)

const (
	// Finalizer holds an object until Fabric has removed what it made for it.
	Finalizer = "network.cloudyfolks.io/fabric"
	// FinalizerSharedServices holds a Network until its shared services attachment is gone.
	FinalizerSharedServices = "network.cloudyfolks.io/shared-services"

	// AnnotationRecordName makes an object adopt an existing record. Administrators set it.
	AnnotationRecordName = "network.cloudyfolks.io/record-name"

	// Labels of the records that Fabric makes for an object.
	LabelOwnerKind      = "network.cloudyfolks.io/owner-kind"
	LabelOwnerNamespace = "network.cloudyfolks.io/owner-namespace"
	LabelOwnerName      = "network.cloudyfolks.io/owner-name"
	LabelOwnerUID       = "network.cloudyfolks.io/owner-uid"
)

// Values of AllowedNamespaces.From.
const (
	NamespacesFromSame     = "Same"
	NamespacesFromSelector = "Selector"
	NamespacesFromAll      = "All"
)

// Kinds of a WorkloadRef.
const (
	WorkloadPod            = "Pod"
	WorkloadVirtualMachine = "VirtualMachine"
	WorkloadPrivateIP      = "PrivateIP"
	// WorkloadAddress is an address of a Subnet. Only an ElasticIP targets it.
	WorkloadAddress = "Address"
)

// Status is the part that every status shares.
type Status struct {
	// The generation of the spec that the status reports.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// Accepted and Ready.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// LocalRef names an object of the same namespace, or a cluster object.
type LocalRef struct {
	// The name of the object.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	Name string `json:"name"`
}

// ObjectRef names an object that may be in another namespace.
type ObjectRef struct {
	// The name of the object.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	Name string `json:"name"`
	// The namespace of the object. Empty means the namespace of the referrer.
	// +kubebuilder:validation:MaxLength=63
	// +optional
	Namespace string `json:"namespace,omitempty"`
}

// AllowedNamespaces says which namespaces may use an object.
//
// +kubebuilder:validation:XValidation:rule="(has(self.from) && self.from == 'Selector') == has(self.selector)",message="set selector with from Selector and only then"
type AllowedNamespaces struct {
	// Same, Selector or All.
	// +kubebuilder:validation:Enum=Same;Selector;All
	// +kubebuilder:default=Same
	// +optional
	From string `json:"from,omitempty"`
	// The labels of the namespaces, with from Selector.
	// +optional
	Selector *metav1.LabelSelector `json:"selector,omitempty"`
}

// WorkloadRef names what has or receives an address.
//
// +kubebuilder:validation:XValidation:rule="self.kind == 'Address' ? has(self.address) && has(self.subnetRef) && !has(self.name) : has(self.name) && !has(self.address)",message="kind Address takes subnetRef and address, every other kind takes name"
type WorkloadRef struct {
	// Pod, VirtualMachine, PrivateIP or Address.
	// +kubebuilder:validation:Enum=Pod;VirtualMachine;PrivateIP;Address
	Kind string `json:"kind"`
	// The name of the Pod, VirtualMachine or PrivateIP.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +optional
	Name string `json:"name,omitempty"`
	// The Subnet of the interface, when the workload has several. Required with kind Address.
	// +optional
	SubnetRef *LocalRef `json:"subnetRef,omitempty"`
	// An address of the Subnet, with kind Address.
	// +kubebuilder:validation:MaxLength=45
	// +kubebuilder:validation:XValidation:rule="isIP(self)",message="address must be an IP address"
	// +optional
	Address string `json:"address,omitempty"`
}

// Rates are bandwidth limits in Mbit/s. 0 means no limit.
type Rates struct {
	// Towards the port.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=1000000
	// +optional
	Ingress int32 `json:"ingress,omitempty"`
	// From the port.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=1000000
	// +optional
	Egress int32 `json:"egress,omitempty"`
}

// Bandwidth is the default and the ceiling of the ports of a Subnet.
type Bandwidth struct {
	// The limit of a port that asks for none.
	// +optional
	Default Rates `json:"defaultMbps,omitzero"`
	// The highest limit a port may ask for.
	// +optional
	Max Rates `json:"maxMbps,omitzero"`
}

// AddressUsage counts the addresses of one family.
type AddressUsage struct {
	// IPv4 or IPv6.
	Family string `json:"family"`
	// +optional
	Total int64 `json:"total,omitempty"`
	// +optional
	Used int64 `json:"used,omitempty"`
}
