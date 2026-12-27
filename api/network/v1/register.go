package v1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// GroupVersion is the group and version of the kinds of this package.
var GroupVersion = schema.GroupVersion{Group: "network.cloudyfolks.io", Version: "v1"}

var (
	SchemeBuilder = runtime.NewSchemeBuilder(addKnownTypes)
	AddToScheme   = SchemeBuilder.AddToScheme
)

func addKnownTypes(scheme *runtime.Scheme) error {
	scheme.AddKnownTypes(GroupVersion,
		&BGPConfiguration{}, &BGPConfigurationList{},
		&DNSZone{}, &DNSZoneList{},
		&EgressGateway{}, &EgressGatewayList{},
		&ElasticIP{}, &ElasticIPList{},
		&ExternalNetwork{}, &ExternalNetworkList{},
		&IPAllocation{}, &IPAllocationList{},
		&IPPool{}, &IPPoolList{},
		&InternetGateway{}, &InternetGatewayList{},
		&LoadBalancer{}, &LoadBalancerList{},
		&Network{}, &NetworkList{},
		&NetworkPeering{}, &NetworkPeeringList{},
		&PrivateIP{}, &PrivateIPList{},
		&ProviderNetwork{}, &ProviderNetworkList{},
		&SecurityGroup{}, &SecurityGroupList{},
		&Subnet{}, &SubnetList{},
	)
	metav1.AddToGroupVersion(scheme, GroupVersion)
	return nil
}
