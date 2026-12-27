package netapitest

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
)

// Each function returns an object that the API server accepts. It holds only what is
// required and what a test usually sets; a test changes the rest.

func object(namespace, name string) metav1.ObjectMeta {
	return metav1.ObjectMeta{Namespace: namespace, Name: name}
}

func Network(namespace, name string, cidrs ...string) *netv1.Network {
	return &netv1.Network{ObjectMeta: object(namespace, name), Spec: netv1.NetworkSpec{CIDRs: cidrs}}
}

// Subnet is a range of the Network of the same namespace.
func Subnet(namespace, name, network, cidr string) *netv1.Subnet {
	return &netv1.Subnet{ObjectMeta: object(namespace, name), Spec: netv1.SubnetSpec{
		NetworkRef: netv1.ObjectRef{Name: network}, CIDRs: []string{cidr},
	}}
}

// SecurityGroup allows all egress and no ingress.
func SecurityGroup(namespace, name string) *netv1.SecurityGroup {
	return &netv1.SecurityGroup{ObjectMeta: object(namespace, name), Spec: netv1.SecurityGroupSpec{
		Egress: []netv1.EgressRule{{To: netv1.Peer{CIDR: "0.0.0.0/0"}}},
	}}
}

func ElasticIP(namespace, name string) *netv1.ElasticIP {
	return &netv1.ElasticIP{ObjectMeta: object(namespace, name)}
}

// LoadBalancer is public, with one TCP listener on port 80 and no targets.
func LoadBalancer(namespace, name, elasticIP string) *netv1.LoadBalancer {
	return &netv1.LoadBalancer{ObjectMeta: object(namespace, name), Spec: netv1.LoadBalancerSpec{
		Frontend:  netv1.Frontend{ElasticIPRef: &netv1.LocalRef{Name: elasticIP}},
		Listeners: []netv1.Listener{{Port: 80, TargetPort: 8080}},
	}}
}

func InternetGateway(namespace, name, network, elasticIP string) *netv1.InternetGateway {
	return &netv1.InternetGateway{ObjectMeta: object(namespace, name), Spec: netv1.InternetGatewaySpec{
		NetworkRef: netv1.LocalRef{Name: network}, ElasticIPRef: netv1.LocalRef{Name: elasticIP},
	}}
}

// NetworkPeering asks for a peering with a Network of peerNamespace.
func NetworkPeering(namespace, name, network, peerNamespace, peer string) *netv1.NetworkPeering {
	return &netv1.NetworkPeering{ObjectMeta: object(namespace, name), Spec: netv1.NetworkPeeringSpec{
		NetworkRef: netv1.LocalRef{Name: network}, PeerRef: netv1.ObjectRef{Namespace: peerNamespace, Name: peer},
	}}
}

func DNSZone(namespace, name, zone string) *netv1.DNSZone {
	return &netv1.DNSZone{ObjectMeta: object(namespace, name), Spec: netv1.DNSZoneSpec{Zone: zone}}
}

func PrivateIP(namespace, name, subnet string) *netv1.PrivateIP {
	return &netv1.PrivateIP{ObjectMeta: object(namespace, name), Spec: netv1.PrivateIPSpec{
		SubnetRef: netv1.LocalRef{Name: subnet},
	}}
}

func IPPool(namespace, name, subnet string, ips ...string) *netv1.IPPool {
	return &netv1.IPPool{ObjectMeta: object(namespace, name), Spec: netv1.IPPoolSpec{
		SubnetRef: netv1.LocalRef{Name: subnet}, IPs: ips,
	}}
}

// IPAllocation is the address of a workload in a Subnet of its namespace.
func IPAllocation(namespace, name, subnet, address string) *netv1.IPAllocation {
	return &netv1.IPAllocation{ObjectMeta: object(namespace, name), Spec: netv1.IPAllocationSpec{
		SubnetRef: netv1.ObjectRef{Name: subnet}, OwnerKind: "Pod", OwnerName: name, Addresses: []string{address},
	}}
}

func ProviderNetwork(name string) *netv1.ProviderNetwork {
	return &netv1.ProviderNetwork{ObjectMeta: object("", name), Spec: netv1.ProviderNetworkSpec{DefaultInterface: "eth1"}}
}

// ExternalNetwork holds addresses that are announced by L2 on a ProviderNetwork.
func ExternalNetwork(name, providerNetwork, cidr, gateway string) *netv1.ExternalNetwork {
	return &netv1.ExternalNetwork{ObjectMeta: object("", name), Spec: netv1.ExternalNetworkSpec{
		ProviderNetworkRef: &netv1.LocalRef{Name: providerNetwork}, CIDRs: []string{cidr}, Gateways: []string{gateway},
	}}
}

func EgressGateway(name, externalNetwork, via, address string) *netv1.EgressGateway {
	return &netv1.EgressGateway{ObjectMeta: object("", name), Spec: netv1.EgressGatewaySpec{
		ExternalNetworkRef: netv1.LocalRef{Name: externalNetwork}, Addresses: []string{address}, ViaRef: netv1.LocalRef{Name: via},
	}}
}

func BGPConfiguration(name, peer string) *netv1.BGPConfiguration {
	return &netv1.BGPConfiguration{ObjectMeta: object("", name), Spec: netv1.BGPConfigurationSpec{
		LocalASN: 64512, Peers: []netv1.BGPPeer{{Address: peer, ASN: 64513}},
	}}
}
