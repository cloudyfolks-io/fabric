package netconvert

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// The kinds of the engine that are gone. Only what the conversion reads of them.

type oldVip struct {
	metav1.ObjectMeta `json:"metadata"`
	Spec              struct {
		Namespace  string   `json:"namespace"`
		Subnet     string   `json:"subnet"`
		Type       string   `json:"type"`
		V4ip       string   `json:"v4ip"`
		V6ip       string   `json:"v6ip"`
		MacAddress string   `json:"macAddress"`
		Selector   []string `json:"selector"`
	} `json:"spec"`
	Status struct {
		V4ip string `json:"v4ip"`
		V6ip string `json:"v6ip"`
		Mac  string `json:"mac"`
	} `json:"status"`
}

type oldEip struct {
	metav1.ObjectMeta `json:"metadata"`
	Spec              struct {
		ExternalSubnet string `json:"externalSubnet"`
		V4Ip           string `json:"v4Ip"`
		V6Ip           string `json:"v6Ip"`
		MacAddress     string `json:"macAddress"`
		Type           string `json:"type"`
	} `json:"spec"`
	Status struct {
		Ready bool   `json:"ready"`
		Nat   string `json:"nat"`
		V4Ip  string `json:"v4Ip"`
		V6Ip  string `json:"v6Ip"`
	} `json:"status"`
}

type oldFip struct {
	metav1.ObjectMeta `json:"metadata"`
	Spec              struct {
		OvnEip string `json:"ovnEip"`
		Vpc    string `json:"vpc"`
		V4Ip   string `json:"v4Ip"`
		V6Ip   string `json:"v6Ip"`
		IPType string `json:"ipType"`
		IPName string `json:"ipName"`
		Type   string `json:"type"`
	} `json:"spec"`
	Status struct {
		Ready bool   `json:"ready"`
		Vpc   string `json:"vpc"`
		V4Ip  string `json:"v4Ip"`
		V6Ip  string `json:"v6Ip"`
		V4Eip string `json:"v4Eip"`
		V6Eip string `json:"v6Eip"`
	} `json:"status"`
}

type oldSnat struct {
	metav1.ObjectMeta `json:"metadata"`
	Spec              struct {
		OvnEip    string `json:"ovnEip"`
		VpcSubnet string `json:"vpcSubnet"`
		IPName    string `json:"ipName"`
		Vpc       string `json:"vpc"`
		V4IpCidr  string `json:"v4IpCidr"`
		V6IpCidr  string `json:"v6IpCidr"`
	} `json:"spec"`
	Status struct {
		Ready    bool   `json:"ready"`
		Vpc      string `json:"vpc"`
		V4Eip    string `json:"v4Eip"`
		V6Eip    string `json:"v6Eip"`
		V4IpCidr string `json:"v4IpCidr"`
		V6IpCidr string `json:"v6IpCidr"`
	} `json:"status"`
}

type oldPort struct {
	Name       string `json:"name"`
	Port       int32  `json:"port"`
	TargetPort int32  `json:"targetPort"`
	Protocol   string `json:"protocol"`
}

// oldBalancer is a LoadBalancer, a SwitchLBRule or a RouterLBRule.
type oldBalancer struct {
	metav1.ObjectMeta `json:"metadata"`
	Spec              struct {
		Vpc      string `json:"vpc"`
		Frontend struct {
			Vip    string `json:"vip"`
			OvnEip string `json:"ovnEip"`
		} `json:"frontend"`
		// SwitchLBRule and RouterLBRule name their frontend directly.
		Vip             string    `json:"vip"`
		OvnEip          string    `json:"ovnEip"`
		Namespace       string    `json:"namespace"`
		Selector        []string  `json:"selector"`
		Endpoints       []string  `json:"endpoints"`
		SessionAffinity string    `json:"sessionAffinity"`
		Ports           []oldPort `json:"ports"`
	} `json:"spec"`
}
