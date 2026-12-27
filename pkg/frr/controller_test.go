package frr

import (
	"context"
	"slices"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

func dynamicRoutingVpc(name string, vrfID uint32, extraExternalSubnets ...string) *fabricv1.Vpc {
	return &fabricv1.Vpc{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: fabricv1.VpcSpec{
			EnableExternal:       true,
			ExtraExternalSubnets: extraExternalSubnets,
			DynamicRouting: &fabricv1.VpcDynamicRouting{
				Enabled:      true,
				VrfID:        vrfID,
				Redistribute: []fabricv1.RedistributeType{fabricv1.RedistributeNAT},
			},
		},
	}
}

// withPort returns the VPC with the address of its router port on the subnet.
func withPort(vpc *fabricv1.Vpc, subnet, ip string) *fabricv1.Vpc {
	vpc.Status.ExternalPorts = append(vpc.Status.ExternalPorts, fabricv1.VpcExternalPort{Subnet: subnet, IP: ip, MAC: "00:00:00:00:00:31"})
	return vpc
}

func TestVpcAdvertisementsNeedNoVrfDevice(t *testing.T) {
	vpcs := []*fabricv1.Vpc{
		withPort(dynamicRoutingVpc("vpc-a", 1001), "external", "10.0.0.21"),
		withPort(dynamicRoutingVpc("vpc-no-id", 0), "external", "10.0.0.22"),
		dynamicRoutingVpc("vpc-no-lrp", 1003),
		withPort(&fabricv1.Vpc{ObjectMeta: metav1.ObjectMeta{Name: "vpc-static"}, Spec: fabricv1.VpcSpec{EnableExternal: true}}, "external", "10.0.0.24"),
	}

	noDevice := func(string) bool { return false }
	got := vpcAdvertisements(vpcs, noDevice)

	want := []VpcAdvertisement{{VpcName: "vpc-a", TableID: 1001, LrpIP: "10.0.0.21"}}
	if len(got) != len(want) || got[0] != want[0] {
		t.Errorf("expected only the vpc with a dynamic routing spec, a vrf id and a ready lrp, got %+v", got)
	}
}

func TestVpcAdvertisementsSkipTablesOwnedByAVrfDevice(t *testing.T) {
	named := dynamicRoutingVpc("vpc-named", 1001)
	named.Spec.DynamicRouting.VrfName = "tenant-a"
	vpcs := []*fabricv1.Vpc{
		withPort(named, "external", "10.0.0.21"),
		withPort(dynamicRoutingVpc("vpc-default-name", 1002), "external", "10.0.0.22"),
		withPort(dynamicRoutingVpc("vpc-plain", 1003), "external", "10.0.0.23"),
	}
	devices := map[string]bool{"tenant-a": true, "ovnvrf1002": true}

	got := vpcAdvertisements(vpcs, func(name string) bool { return devices[name] })

	want := []VpcAdvertisement{{VpcName: "vpc-plain", TableID: 1003, LrpIP: "10.0.0.23"}}
	if len(got) != len(want) || got[0] != want[0] {
		t.Errorf("expected only the vpc whose table no vrf device owns, got %+v", got)
	}
}

func TestHostRouteEntriesAreIPv4HostPrefixes(t *testing.T) {
	got := hostRouteEntries([]string{"203.0.113.0/24,fd00::/64", "198.51.100.0/24"})

	want := []string{"198.51.100.0/24 ge 32 le 32", "203.0.113.0/24 ge 32 le 32"}
	if !slices.Equal(got, want) {
		t.Errorf("expected sorted ipv4 host route entries, got %v", got)
	}
}

func TestLrpAddressFollowsTheSingleExternalSubnet(t *testing.T) {
	two := func(vpc *fabricv1.Vpc) *fabricv1.Vpc {
		return withPort(withPort(vpc, "external", "10.0.0.21"), "transit", "10.1.0.21")
	}

	got, err := lrpAddress(two(dynamicRoutingVpc("vpc-a", 1001, "transit")))
	if err != nil || got != "10.1.0.21" {
		t.Errorf("expected the lrp of the extra external subnet, got %q %v", got, err)
	}

	got, err = lrpAddress(withPort(dynamicRoutingVpc("vpc-b", 1002), "external", "10.0.0.22,fd00::22"))
	if err != nil || got != "10.0.0.22" {
		t.Errorf("expected the IPv4 address of the only lrp of the vpc, got %q %v", got, err)
	}

	if _, err = lrpAddress(two(dynamicRoutingVpc("vpc-a", 1001))); err == nil {
		t.Error("expected two gateway lrps without an explicit external subnet to be rejected")
	}

	if _, err = lrpAddress(dynamicRoutingVpc("vpc-c", 1003)); err == nil {
		t.Error("expected a vpc without a ready lrp to be rejected")
	}
}

func TestLrpAddressFollowsTheNamedExternalSubnet(t *testing.T) {
	named := func(subnet string, extra ...string) *fabricv1.Vpc {
		vpc := withPort(withPort(dynamicRoutingVpc("vpc-a", 1001, extra...), "transit", "10.1.0.21"), "services", "10.2.0.21")
		vpc.Spec.DynamicRouting.ExternalSubnet = subnet
		return vpc
	}

	got, err := lrpAddress(named("transit", "services", "transit"))
	if err != nil || got != "10.1.0.21" {
		t.Errorf("expected the lrp of the named external subnet, got %q %v", got, err)
	}

	got, err = lrpAddress(named("services", "services", "transit"))
	if err != nil || got != "10.2.0.21" {
		t.Errorf("expected the lrp of the other named external subnet, got %q %v", got, err)
	}

	_, err = lrpAddress(named("missing", "services", "transit"))
	if err == nil || !strings.Contains(err.Error(), "missing") {
		t.Errorf("expected the missing named subnet to be reported, got %v", err)
	}

	if _, err = lrpAddress(named("", "services", "transit")); err == nil {
		t.Error("expected two gateway lrps without a named external subnet to be rejected")
	}
}

// The agent may start before the controller has stored the router ports: it must not
// withdraw the routes of a router that has an OvnEip of an earlier release.
func TestOldOvnEipsCountUntilTheStatusHasThePort(t *testing.T) {
	eip := func(vpc, subnet, ip string) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": fabricv1.SchemeGroupVersion.String(), "kind": "OvnEip",
			"metadata": map[string]any{"name": vpc + "-" + subnet},
			"spec":     map[string]any{"type": util.OvnEipTypeLRP, "externalSubnet": subnet},
			"status":   map[string]any{"v4Ip": ip},
		}}
	}
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{ovnEipResource: "OvnEipList"})
	for _, o := range []*unstructured.Unstructured{eip("vpc-a", "transit", "10.0.0.32"), eip("vpc-b", "transit", "10.0.0.33")} {
		if _, err := client.Resource(ovnEipResource).Create(context.Background(), o, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	c := &Controller{dynamicClient: client}
	stored := withPort(dynamicRoutingVpc("vpc-b", 1002, "transit"), "transit", "10.0.0.41")
	vpcs := []*fabricv1.Vpc{dynamicRoutingVpc("vpc-a", 1001, "transit"), stored}

	got, err := c.withOldExternalPorts(vpcs)
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range []string{"10.0.0.32", "10.0.0.41"} {
		if address, err := lrpAddress(got[i]); err != nil || address != want {
			t.Errorf("vpc %s: got %q %v, want %s", got[i].Name, address, err, want)
		}
	}
	if len(vpcs[0].Status.ExternalPorts) != 0 {
		t.Error("the object of the informer changed")
	}
}

func TestBgpExternalNetworkCIDRs(t *testing.T) {
	network := func(announce string, cidrs ...string) netv1.ExternalNetwork {
		return netv1.ExternalNetwork{Spec: netv1.ExternalNetworkSpec{Announce: announce, CIDRs: cidrs}}
	}

	got := bgpExternalNetworkCIDRs([]netv1.ExternalNetwork{
		network(netv1.AnnounceBGP, "198.51.100.0/24", "fd00::/64"),
		network(netv1.AnnounceL2, "192.0.2.0/24"),
		network("", "203.0.113.0/24"),
	})

	want := []string{"198.51.100.0/24", "fd00::/64"}
	if !slices.Equal(got, want) {
		t.Errorf("expected the cidrs of the bgp networks, got %v", got)
	}
}
