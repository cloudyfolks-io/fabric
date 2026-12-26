package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	listerscorev1 "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/utils/keymutex"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	kubevirtv1 "kubevirt.io/api/core/v1"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	fabriclister "github.com/cloudyfolks-io/fabric/pkg/client/listers/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/addresses"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/all"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/netapitest"
	"github.com/cloudyfolks-io/fabric/pkg/netconvert"
	"github.com/cloudyfolks-io/fabric/pkg/ovs"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
	ovnsb "github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnsb"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

// The adoption of a region: the records and the rows that Fabric 1.2.10 makes, converted by
// netconvert and taken over by every controller of the network API.

type obj = map[string]any

const (
	adoptChassis = "adopt-chassis"
	tenantOne    = "adopt-one"
	tenantTwo    = "adopt-two"
	tenantThree  = "adopt-three"
	platform     = "adopt-platform"
	webSubnet    = "adopt-web"
)

func engineRecord(kind, name string, spec obj) obj {
	return obj{"apiVersion": "fabric.cloudyfolks.io/v1", "kind": kind, "metadata": obj{"name": name}, "spec": spec}
}

func switchRecord(name, vpc, cidr, gateway string, more obj) obj {
	spec := obj{
		"vpc": vpc, "cidrBlock": cidr, "gateway": gateway, "protocol": "IPv4", "excludeIps": []any{gateway},
		"gatewayType": "distributed", "provider": util.OvnProvider, "default": false, "natOutgoing": false,
	}
	maps.Copy(spec, more)
	return engineRecord("Subnet", name, spec)
}

func eipRecord(name, external, ip, mac, kind string) obj {
	return engineRecord("OvnEip", name, obj{"externalSubnet": external, "v4Ip": ip, "v6Ip": "", "macAddress": mac, "type": kind})
}

func snatRecord(name, eip, vpc, cidr string) obj {
	return engineRecord("OvnSnatRule", name, obj{"ovnEip": eip, "vpc": vpc, "v4IpCidr": cidr, "v6IpCidr": "", "vpcSubnet": "", "ipName": ""})
}

var privateRanges = []string{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16"}

// adoptionRegion is the old objects of the region. Every value is made up.
func adoptionRegion() []obj {
	namespace := func(name string) obj {
		return obj{"apiVersion": "v1", "kind": "Namespace", "metadata": obj{"name": name}}
	}
	out := []obj{
		namespace(tenantOne), namespace(tenantTwo), namespace(tenantThree), namespace("kube-system"),
		engineRecord("ProviderNetwork", "adopt-pn", obj{"defaultInterface": "eth1"}),
		engineRecord("Vlan", "adopt-vlan-bgp", obj{"provider": "adopt-pn", "id": 0}),
		engineRecord("Vlan", "adopt-vlan-arp", obj{"provider": "adopt-pn", "id": 40}),
		engineRecord("Vlan", "adopt-vlan-services", obj{"provider": "adopt-pn", "id": 20}),
		engineRecord("Vlan", "adopt-vlan-transit", obj{"provider": "adopt-pn", "id": 30}),
		engineRecord("BgpConf", "adopt-bgp", obj{
			"localASN": 64512, "peers": []any{obj{"address": "192.0.2.1", "bfd": true}}, "peerASN": 64513,
			"advertiseFilter": []any{"203.0.113.0/24 le 32"}, "nodeSelector": obj{"gateway": "true"},
		}),
		switchRecord("adopt-public", "ovn-cluster", "203.0.113.0/24", "203.0.113.1", obj{"vlan": "adopt-vlan-bgp"}),
		switchRecord("adopt-arp", "ovn-cluster", "198.51.100.0/24", "198.51.100.1", obj{"vlan": "adopt-vlan-arp"}),
		switchRecord("adopt-transit", "ovn-cluster", "192.168.77.0/24", "192.168.77.1", obj{"vlan": "adopt-vlan-transit"}),
		switchRecord("adopt-services", "ovn-cluster", "10.240.0.0/15", "10.240.0.1", obj{
			"vlan": "adopt-vlan-services", "excludeIps": []any{"10.240.0.1", "10.241.0.0..10.241.255.255"},
			"acls": []any{obj{"direction": "to-lport", "priority": 2000, "action": "drop", "match": servicesClosed}},
		}),
		eipRecord("ovn-cluster-adopt-services", "adopt-services", "10.240.0.2", "02:00:00:00:00:02", "lrp"),
	}

	for i, tenant := range []string{tenantOne, tenantTwo, tenantThree} {
		vpc := tenant + "-main"
		// The third tenant leaves by the pool that answers ARP, the others by the BGP one.
		external := []any{"adopt-transit", "adopt-services"}
		hop := "192.168.77.1"
		spec := obj{"namespaces": []any{tenant}, "enableExternal": true, "enableBfd": true}
		if tenant == tenantThree {
			external, hop = []any{"adopt-services", "adopt-arp"}, "198.51.100.1"
			out = append(out, eipRecord(vpc+"-adopt-arp", "adopt-arp", "198.51.100.10", "02:00:00:00:03:0a", "lrp"))
		} else {
			spec["dynamicRouting"] = obj{"enabled": true, "externalSubnet": "adopt-transit", "localOnly": true, "redistribute": []any{"nat", "lb"}, "vrfId": 1001 + i, "vrfName": fmt.Sprintf("vrf%d", 1001+i)}
			out = append(out, eipRecord(vpc+"-adopt-transit", "adopt-transit", fmt.Sprintf("192.168.77.1%d", i), fmt.Sprintf("02:00:00:00:01:1%d", i), "lrp"))
		}
		spec["extraExternalSubnets"] = external
		routes := []any{obj{"cidr": "0.0.0.0/0", "nextHopIP": hop, "policy": "policyDst", "ecmpMode": "", "bfdId": "", "routeTable": ""}}
		route := func(cidr, via string) obj {
			return obj{"cidr": cidr, "nextHopIP": via, "policy": "policyDst", "ecmpMode": "", "bfdId": "", "routeTable": ""}
		}
		// The first two tenants peer.
		switch tenant {
		case tenantOne:
			spec["vpcPeerings"] = []any{obj{"remoteVpc": tenantTwo + "-main", "localConnectIP": "169.254.0.1/30"}}
			routes = append(routes, route("10.2.0.0/24", "169.254.0.2"))
		case tenantTwo:
			spec["vpcPeerings"] = []any{obj{"remoteVpc": tenantOne + "-main", "localConnectIP": "169.254.0.2/30"}}
			routes = append(routes, route("10.1.0.0/24", "169.254.0.1"))
			// A workload of a Subnet of this tenant alone forwards.
			routes = append(routes, route("192.168.5.0/24", "10.2.0.30"))
		}
		spec["staticRoutes"] = routes
		out = append(out,
			engineRecord("Vpc", vpc, spec),
			eipRecord(vpc+"-adopt-services", "adopt-services", fmt.Sprintf("10.241.1.1%d", i), fmt.Sprintf("02:00:00:00:02:1%d", i), "lrp"),
			eipRecord(vpc+"-services-snat", "adopt-services", fmt.Sprintf("10.241.0.1%d", i), fmt.Sprintf("02:00:00:00:04:1%d", i), "nat"),
		)
		for j, private := range privateRanges {
			out = append(out, snatRecord(fmt.Sprintf("%s-services-%d", vpc, j), vpc+"-services-snat", vpc, private))
		}
	}

	out = append(out, namespace(platform))
	out = append(out, adoptionHub()...)

	namespacesOfWeb := []any{tenantOne, tenantTwo}
	out = append(out,
		// Two namespaces share this Subnet.
		switchRecord(webSubnet, tenantOne+"-main", "10.1.0.0/24", "10.1.0.1", obj{"namespaces": namespacesOfWeb, "enableDHCP": true, "dhcpV4Options": "router=10.1.0.1,mtu=1400", "mtu": 1400}),
		switchRecord("adopt-back", tenantTwo+"-main", "10.2.0.0/24", "10.2.0.1", obj{"namespaces": []any{tenantTwo}}),
		switchRecord("adopt-solo", tenantThree+"-main", "10.3.0.0/24", "10.3.0.1", obj{"namespaces": []any{tenantThree}}),
		engineRecord("Vip", webSubnet, obj{"subnet": webSubnet, "v4ip": "10.1.0.250", "macAddress": "02:00:00:00:05:01"}),
		// An address that the virtual machine may move, as an allowed address pair.
		engineRecord("Vip", pairVip, obj{"subnet": webSubnet, "namespace": tenantOne, "v4ip": pairAddress, "macAddress": "02:00:00:00:05:02"}),
		// The pod that a migration of the virtual machine left.
		obj{"apiVersion": "v1", "kind": "Pod", "metadata": obj{
			"name": "virt-launcher-db-0", "namespace": tenantOne,
			"annotations":     obj{util.LogicalSwitchAnnotation: webSubnet, util.AAPsAnnotation: pairVip},
			"ownerReferences": []any{obj{"apiVersion": "kubevirt.io/v1", "kind": "VirtualMachineInstance", "name": "db", "uid": "u"}},
		}, "status": obj{"phase": "Succeeded"}},

		engineRecord("SecurityGroup", "adopt-sg-web", obj{"ingressRules": []any{
			obj{"ipVersion": "ipv4", "protocol": "tcp", "priority": 100, "remoteType": "address", "remoteAddress": "0.0.0.0/0", "portRangeMin": 80, "portRangeMax": 80, "policy": "allow"},
		}, "egressRules": []any{}}),
		engineRecord("SecurityGroup", "adopt-sg-db", obj{"ingressRules": []any{
			obj{"ipVersion": "ipv4", "protocol": "tcp", "priority": 100, "remoteType": "securityGroup", "remoteSecurityGroup": "adopt-sg-web", "portRangeMin": 5432, "portRangeMax": 5432, "policy": "allow"},
		}, "egressRules": []any{}}),

		// An elastic IP on a pod and one on a VM.
		eipRecord("adopt-pod-ip", "adopt-public", "203.0.113.20", "02:00:00:00:06:01", "nat"),
		engineRecord("OvnFip", "adopt-pod-fip", obj{"ovnEip": "adopt-pod-ip", "vpc": tenantOne + "-main", "v4Ip": "10.1.0.20", "type": "centralized", "ipType": "", "ipName": ""}),
		eipRecord("adopt-vm-ip", "adopt-public", "203.0.113.21", "02:00:00:00:06:02", "nat"),
		engineRecord("OvnFip", "adopt-vm-fip", obj{"ovnEip": "adopt-vm-ip", "vpc": tenantOne + "-main", "v4Ip": "10.1.0.21", "type": "centralized", "ipType": "", "ipName": ""}),
		// The SNAT gateways of the first tenant (BGP) and of the third (ARP).
		eipRecord("adopt-out-one", "adopt-public", "203.0.113.22", "02:00:00:00:06:03", "nat"),
		snatRecord("adopt-out-one", "adopt-out-one", tenantOne+"-main", "10.1.0.0/24"),
		eipRecord("adopt-out-three", "adopt-arp", "198.51.100.22", "02:00:00:00:06:04", "nat"),
		snatRecord("adopt-out-three", "adopt-out-three", tenantThree+"-main", "10.3.0.0/24"),
		// A floating IP that names the IP record of a pod, on the router without dynamic routing.
		eipRecord("adopt-solo-ip", "adopt-arp", "198.51.100.30", "02:00:00:00:06:06", "nat"),
		engineRecord("OvnFip", "adopt-solo-fip", obj{"ovnEip": "adopt-solo-ip", "vpc": tenantThree + "-main", "v4Ip": "10.3.0.20", "type": "centralized", "ipType": "", "ipName": ovs.PodNameToPortName("solo-0", tenantThree, util.OvnProvider)}),
		eipRecord("adopt-lb-ip", "adopt-public", "203.0.113.23", "02:00:00:00:06:05", "nat"),

		engineRecord("LoadBalancer", "adopt-public-lb", obj{
			"vpc": tenantOne + "-main", "namespace": tenantOne, "frontend": obj{"ovnEip": "adopt-lb-ip"},
			"selector": []any{"app:web"}, "ports": []any{obj{"name": "http", "port": 80, "targetPort": 8080, "protocol": "TCP"}},
		}),
		engineRecord("LoadBalancer", "adopt-internal-lb", obj{
			"vpc": tenantOne + "-main", "namespace": tenantOne, "frontend": obj{"vip": "10.1.0.100"},
			"selector": []any{"app:web"}, "ports": []any{obj{"name": "http", "port": 80, "targetPort": 8080, "protocol": "TCP"}},
		}),
	)
	for _, w := range adoptionWorkloads() {
		annotations := obj{
			"fabric.cloudyfolks.io/logical_switch": w.subnet, "fabric.cloudyfolks.io/logical_router": w.router,
			"fabric.cloudyfolks.io/ip_address": w.ip, "fabric.cloudyfolks.io/mac_address": w.mac, "fabric.cloudyfolks.io/allocated": "true",
		}
		if w.groups != "" {
			annotations["fabric.cloudyfolks.io/security_groups"] = w.groups
		}
		metadata := obj{"name": w.pod, "namespace": w.namespace, "annotations": annotations}
		if w.pair != "" {
			annotations[util.AAPsAnnotation] = pairVip
			metadata["ownerReferences"] = []any{obj{"apiVersion": "kubevirt.io/v1", "kind": "VirtualMachineInstance", "name": w.vm, "uid": "u"}}
		}
		out = append(out,
			obj{"apiVersion": "v1", "kind": "Pod", "metadata": metadata},
			engineRecord("IP", ovs.PodNameToPortName(w.owner(), w.namespace, util.OvnProvider), obj{
				"podName": w.owner(), "namespace": w.namespace, "subnet": w.subnet, "nodeName": "gw",
				"ipAddress": w.ip, "v4IpAddress": w.ip, "v6IpAddress": "", "macAddress": w.mac, "containerID": "",
			}),
		)
	}
	return out
}

// The hub of the platform and its spokes. The first two leave by themselves and reach the
// third through the hub. The third leaves through the hub, which translates its range.
var hubNetworks = []struct {
	vpc, cidr, gateway, public string
	peers, routes              [][2]string // remote and own address, range and next hop
}{
	{
		vpc: "adopt-hub", cidr: "10.50.0.0/24", gateway: "10.50.0.1", public: "203.0.113.30",
		peers:  [][2]string{{"adopt-spoke-a", "169.254.1.1/30"}, {"adopt-spoke-b", "169.254.2.1/30"}, {"adopt-spoke-c", "169.254.3.1/30"}},
		routes: [][2]string{{"10.51.0.0/24", "169.254.1.2"}, {"10.52.0.0/24", "169.254.2.2"}, {"10.53.0.0/24", "169.254.3.2"}},
	},
	{
		vpc: "adopt-spoke-a", cidr: "10.51.0.0/24", gateway: "10.51.0.1", public: "203.0.113.31",
		peers:  [][2]string{{"adopt-hub", "169.254.1.2/30"}},
		routes: [][2]string{{"10.50.0.0/24", "169.254.1.1"}, {"10.53.0.0/24", "169.254.1.1"}},
	},
	{
		vpc: "adopt-spoke-b", cidr: "10.52.0.0/24", gateway: "10.52.0.1", public: "203.0.113.32",
		peers:  [][2]string{{"adopt-hub", "169.254.2.2/30"}},
		routes: [][2]string{{"10.50.0.0/24", "169.254.2.1"}, {"10.53.0.0/24", "169.254.2.1"}},
	},
	{
		vpc: "adopt-spoke-c", cidr: "10.53.0.0/24", gateway: "10.53.0.1",
		peers:  [][2]string{{"adopt-hub", "169.254.3.2/30"}},
		routes: [][2]string{{"0.0.0.0/0", "169.254.3.1"}, {"10.50.0.0/24", "169.254.3.1"}, {"10.51.0.0/24", "169.254.3.1"}, {"10.52.0.0/24", "169.254.3.1"}},
	},
}

func adoptionHub() []obj {
	var out []obj
	for i, n := range hubNetworks {
		var peers, routes []any
		for _, p := range n.peers {
			peers = append(peers, obj{"remoteVpc": p[0], "localConnectIP": p[1]})
		}
		if n.public != "" {
			routes = append(routes, obj{"cidr": "0.0.0.0/0", "nextHopIP": "192.168.77.1", "policy": "policyDst"})
		}
		for _, r := range n.routes {
			routes = append(routes, obj{"cidr": r[0], "nextHopIP": r[1], "policy": "policyDst"})
		}
		identity := fmt.Sprintf("%s-services-snat", n.vpc)
		out = append(out,
			engineRecord("Vpc", n.vpc, obj{
				"namespaces": []any{platform}, "enableExternal": true, "enableBfd": true, "vpcPeerings": peers, "staticRoutes": routes,
				"extraExternalSubnets": []any{"adopt-transit", "adopt-services"},
				"dynamicRouting":       obj{"enabled": true, "externalSubnet": "adopt-transit", "localOnly": true, "redistribute": []any{"nat", "lb"}, "vrfId": 1101 + i, "vrfName": fmt.Sprintf("vrf%d", 1101+i)},
			}),
			switchRecord(n.vpc+"-net", n.vpc, n.cidr, n.gateway, obj{"namespaces": []any{platform}}),
			eipRecord(n.vpc+"-adopt-transit", "adopt-transit", fmt.Sprintf("192.168.77.5%d", i), fmt.Sprintf("02:00:00:00:01:5%d", i), "lrp"),
			eipRecord(n.vpc+"-adopt-services", "adopt-services", fmt.Sprintf("10.241.1.5%d", i), fmt.Sprintf("02:00:00:00:02:5%d", i), "lrp"),
			eipRecord(identity, "adopt-services", fmt.Sprintf("10.241.0.5%d", i), fmt.Sprintf("02:00:00:00:04:5%d", i), "nat"),
		)
		for j, private := range privateRanges {
			out = append(out, snatRecord(fmt.Sprintf("%s-services-%d", n.vpc, j), identity, n.vpc, private))
		}
		if n.public != "" {
			out = append(out,
				eipRecord(n.vpc+"-out", "adopt-public", n.public, fmt.Sprintf("02:00:00:00:06:5%d", i), "nat"),
				snatRecord(n.vpc+"-out", n.vpc+"-out", n.vpc, n.cidr),
			)
		}
	}
	// The rule of the hub for the range of the spoke that leaves through it.
	return append(out, snatRecord("adopt-hub-spoke", "adopt-hub-out", "adopt-hub", "10.53.0.0/24"))
}

const (
	servicesClosed = "ip4.src == 10.240.0.0/15 && ip4.dst == 10.240.0.0/15"
	pairVip        = "adopt-pair"
	pairAddress    = "10.1.0.240"
)

type workload struct {
	pod, namespace, vm, subnet, router, ip, mac, groups, pair string
}

func (w workload) owner() string {
	if w.vm != "" {
		return w.vm
	}
	return w.pod
}

func adoptionWorkloads() []workload {
	return []workload{
		{pod: "web-0", namespace: tenantOne, subnet: webSubnet, router: tenantOne + "-main", ip: "10.1.0.20", mac: "02:00:00:00:07:01", groups: "adopt-sg-web"},
		{pod: "virt-launcher-db-1", vm: "db", namespace: tenantOne, subnet: webSubnet, router: tenantOne + "-main", ip: "10.1.0.21", mac: "02:00:00:00:07:02", groups: "adopt-sg-db", pair: pairAddress},
		{pod: "guest-0", namespace: tenantTwo, subnet: webSubnet, router: tenantOne + "-main", ip: "10.1.0.22", mac: "02:00:00:00:07:03"},
		{pod: "solo-0", namespace: tenantThree, subnet: "adopt-solo", router: tenantThree + "-main", ip: "10.3.0.20", mac: "02:00:00:00:07:09"},
	}
}

// adoptEip is what the engine of the earlier release holds of an OvnEip.
type adoptEip struct {
	name, subnet, ip, mac string
}

// adoption is a region under test.
type adoption struct {
	eips   []adoptEip
	t      *testing.T
	api    *netapitest.API
	c      *Controller
	nb     *ovs.OVNNbClient
	public []client.Object
	dry    bool
}

func newAdoption(t *testing.T) *adoption {
	t.Helper()
	api := netapitest.Start(t)
	ctx := context.Background()
	region := adoptionRegion()

	dir := t.TempDir()
	var lines []string
	for _, o := range region {
		data, err := json.Marshal(o)
		require.NoError(t, err)
		lines = append(lines, "---", string(data))
	}
	require.NoError(t, os.WriteFile(filepath.Join(dir, "region.yaml"), []byte(strings.Join(lines, "\n")+"\n"), 0o600))
	dump, err := netconvert.ReadDump(dir)
	require.NoError(t, err)
	plan, err := netconvert.Convert(dump, netconvert.Options{})
	require.NoError(t, err)
	require.Empty(t, plan.Report.Blocked, "the region converts")
	planDir := filepath.Join(t.TempDir(), "plan")
	require.NoError(t, plan.Write(planDir))
	files, err := netconvert.ReadPlan(planDir)
	require.NoError(t, err)

	// The records, in the API server for the network API and in the lister of the engine.
	opts := &FakeControllerOptions{}
	var vips []*testVip
	var sgs []*fabricv1.SecurityGroup
	var eips []adoptEip
	for _, o := range region {
		u := &unstructured.Unstructured{Object: runtime.DeepCopyJSONValue(jsonValue(t, o)).(map[string]any)}
		switch u.GetKind() {
		case "Pod", "IP", "Vip", "OvnFip", "OvnSnatRule", "LoadBalancer":
			if u.GetKind() == "Vip" {
				vip := &testVip{}
				require.NoError(t, runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, vip))
				address, _, _ := unstructured.NestedString(u.Object, "spec", "v4ip")
				mac, _, _ := unstructured.NestedString(u.Object, "spec", "macAddress")
				vip.Status = testVipStatus{V4ip: address, Mac: mac}
				vips = append(vips, vip)
			}
			if u.GetKind() != "Vip" {
				continue
			}
		}
		create := u.DeepCopy()
		require.NoError(t, client.IgnoreAlreadyExists(api.Client.Create(ctx, create)), "%s %s", u.GetKind(), u.GetName())
		if u.GetKind() == "Vip" {
			address, _, _ := unstructured.NestedString(u.Object, "spec", "v4ip")
			require.NoError(t, unstructured.SetNestedField(create.Object, address, "status", "v4ip"))
			require.NoError(t, api.Client.Update(ctx, create))
		}
		if u.GetKind() != "Namespace" {
			t.Cleanup(func() {
				_ = api.Client.Patch(ctx, create.DeepCopy(), client.RawPatch("application/merge-patch+json", []byte(`{"metadata":{"finalizers":null}}`)))
				_ = api.Client.Delete(ctx, create.DeepCopy())
			})
		}
		into := func(x any) {
			require.NoError(t, runtime.DefaultUnstructuredConverter.FromUnstructured(create.Object, x))
		}
		switch u.GetKind() {
		case "Vpc":
			vpc := &fabricv1.Vpc{}
			into(vpc)
			vpc.Status = fabricv1.VpcStatus{Standby: true, Router: vpc.Name, EnableExternal: vpc.Spec.EnableExternal, ExtraExternalSubnets: vpc.Spec.ExtraExternalSubnets}
			opts.Vpcs = append(opts.Vpcs, vpc)
		case "Subnet":
			subnet := &fabricv1.Subnet{}
			into(subnet)
			opts.Subnets = append(opts.Subnets, subnet)
		case "Vlan":
			vlan := &fabricv1.Vlan{}
			into(vlan)
			opts.Vlans = append(opts.Vlans, vlan)
		case "OvnEip":
			field := func(name string) string {
				value, _, _ := unstructured.NestedString(create.Object, "spec", name)
				return value
			}
			eips = append(eips, adoptEip{name: create.GetName(), subnet: field("externalSubnet"), ip: field("v4Ip"), mac: field("macAddress")})
		case "SecurityGroup":
			sg := &fabricv1.SecurityGroup{}
			into(sg)
			sgs = append(sgs, sg)
		}
	}
	// An engine router of the cluster has a record too.
	cluster := &fabricv1.Vpc{ObjectMeta: metav1.ObjectMeta{Name: util.DefaultVpc}, Status: fabricv1.VpcStatus{Standby: true, Default: true, Router: util.DefaultVpc}}
	opts.Vpcs = append(opts.Vpcs, cluster)
	opts.Nodes = []*corev1.Node{{ObjectMeta: metav1.ObjectMeta{
		Name: "gw", Labels: map[string]string{util.ExGatewayLabel: "true", "gateway": "true"},
		Annotations: map[string]string{util.ChassisAnnotation: adoptChassis},
	}}}

	fake, err := newFakeControllerWithOptions(t, opts)
	require.NoError(t, err)
	c := fake.fakeController
	c.OVNNbClient = netapitest.NewNB(t)
	fake.mockOvnSbClient.EXPECT().GetChassis(gomock.Any(), gomock.Any()).Return(&ovnsb.Chassis{Name: adoptChassis}, nil).AnyTimes()
	c.config.KubeRestConfig = api.Config
	c.config.ExternalGatewaySwitch = "external"
	sgIndex := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	for _, sg := range sgs {
		require.NoError(t, sgIndex.Add(sg))
	}
	c.sgsLister = fabriclister.NewSecurityGroupLister(sgIndex)
	c.sgKeyMutex = keymutex.NewHashed(0)
	c.vpcKeyMutex = keymutex.NewHashed(0)
	c.syncSgPortsQueue = newTypedRateLimitingQueue[string]("SyncSgPorts", nil)

	a := &adoption{t: t, api: api, c: c, nb: c.OVNNbClient.(*ovs.OVNNbClient), eips: eips}
	a.addresses(opts, vips)
	a.rows(opts, sgs)
	a.pods()

	// The converter writes the public objects while no controller runs.
	_, err = netconvert.Apply(ctx, api.Client, files, netconvert.ApplyOptions{})
	require.NoError(t, err)
	for _, o := range files.Objects {
		a.public = append(a.public, o.DeepCopy())
	}
	t.Cleanup(func() {
		for _, o := range a.public {
			_ = api.Client.Patch(ctx, o.DeepCopyObject().(client.Object), client.RawPatch("application/merge-patch+json", []byte(`{"metadata":{"finalizers":null}}`)))
			_ = api.Client.Delete(ctx, o.DeepCopyObject().(client.Object))
		}
	})
	a.engine()
	return a
}

func jsonValue(t *testing.T, o obj) any {
	t.Helper()
	data, err := json.Marshal(o)
	require.NoError(t, err)
	u := &unstructured.Unstructured{}
	require.NoError(t, u.UnmarshalJSON(data))
	return u.Object
}

// addresses takes into IPAM what the engine holds before the network API starts.
func (a *adoption) addresses(opts *FakeControllerOptions, vips []*testVip) {
	t, ipam := a.t, a.c.ipam
	for _, s := range opts.Subnets {
		require.NoError(t, ipam.AddOrUpdateSubnet(s.Name, s.Spec.CIDRBlock, s.Spec.Gateway, s.Spec.ExcludeIps))
	}
	// The engine of the new release holds only the addresses of the router ports.
	for _, eip := range a.eips {
		if !strings.HasSuffix(eip.name, "-"+eip.subnet) {
			continue
		}
		mac := eip.mac
		_, _, _, err := ipam.GetStaticAddress(eip.name, eip.name, eip.ip, &mac, eip.subnet, false)
		require.NoError(t, err)
	}
	for _, vip := range vips {
		u := vipObject(t, vip)
		_, err := a.c.config.DynamicClient.Resource(vipResource).Create(context.Background(), u, metav1.CreateOptions{})
		require.NoError(t, err)
		a.c.holdVip(toVipRecord(u))
	}
	for _, w := range adoptionWorkloads() {
		mac := w.mac
		_, _, _, err := ipam.GetStaticAddress(w.namespace+"/"+w.owner(), ovs.PodNameToPortName(w.owner(), w.namespace, util.OvnProvider), w.ip, &mac, w.subnet, true)
		require.NoError(t, err)
	}
}

// rows builds what the engine of 1.2.10 keeps in the northbound database for the region.
func (a *adoption) rows(opts *FakeControllerOptions, sgs []*fabricv1.SecurityGroup) {
	t, nb, c := a.t, a.nb, a.c
	ok := func(err error) { require.NoError(t, err) }
	eips := map[string]adoptEip{}
	for _, eip := range a.eips {
		eips[eip.name] = eip
	}
	subnets := map[string]*fabricv1.Subnet{}
	for _, s := range opts.Subnets {
		subnets[s.Name] = s
	}
	ok(nb.CreateLogicalRouter(util.DefaultVpc))
	for _, s := range opts.Subnets {
		if s.Spec.Vlan != "" {
			ok(nb.CreateBareLogicalSwitch(s.Name))
			ok(nb.CreateLocalnetLogicalSwitchPort(s.Name, "localnet."+s.Name, "adopt-pn", s.Spec.CIDRBlock, 0))
		}
	}
	ok(nb.UpdateLogicalSwitchACL("adopt-services", subnets["adopt-services"].Spec.CIDRBlock, subnets["adopt-services"].Spec.Acls, false))
	connect := func(router, external string) {
		eip := eips[router+"-"+external]
		ok(nb.CreateLogicalPatchPort(external, router, external+"-"+router, router+"-"+external,
			eip.ip+"/"+strings.Split(subnets[external].Spec.CIDRBlock, "/")[1], eip.mac, adoptChassis))
	}
	connect(util.DefaultVpc, "adopt-services")

	for _, vpc := range opts.Vpcs {
		if vpc.Name == util.DefaultVpc {
			continue
		}
		ok(nb.CreateLogicalRouter(vpc.Name))
		for _, external := range vpc.Spec.ExtraExternalSubnets {
			connect(vpc.Name, external)
			if !vpc.Spec.DynamicRouting.IsEnabled() {
				ok(nb.SetGatewayLogicalSwitchPortGarp(external+"-"+vpc.Name, true))
			}
		}
		if vpc.Spec.DynamicRouting.IsEnabled() {
			lr, err := nb.GetLogicalRouter(vpc.Name, false)
			ok(err)
			lr.Options = map[string]string{"dynamic-routing": "true"}
			ok(nb.UpdateLogicalRouter(lr, &lr.Options))
		}
		for _, s := range opts.Subnets {
			if s.Spec.Vpc == vpc.Name {
				ok(nb.CreateBareLogicalSwitch(s.Name))
				ok(nb.CreateLogicalPatchPort(s.Name, vpc.Name, s.Name+"-"+vpc.Name, vpc.Name+"-"+s.Name, s.Spec.Gateway+"/24", ""))
			}
		}
		for _, peering := range vpc.Spec.VpcPeerings {
			ok(nb.CreatePeerRouterPort(vpc.Name, peering.RemoteVpc, peering.LocalConnectIP))
		}
		for _, route := range vpc.Spec.StaticRoutes {
			ok(nb.AddLogicalRouterStaticRoute(vpc.Name, route.RouteTable, ovnnb.LogicalRouterStaticRoutePolicyDstIP, route.CIDR, nil, nil, route.NextHopIP))
		}
	}

	nat := func(vpc, kind, external, logical, subnet string) {
		port, err := c.natGatewayPort(vpc, subnet)
		ok(err)
		ok(nb.AddNat(vpc, kind, external, logical, "", "", port, nil))
	}
	for i, tenant := range []string{tenantOne, tenantTwo, tenantThree} {
		for _, private := range privateRanges {
			nat(tenant+"-main", ovnnb.NATTypeSNAT, fmt.Sprintf("10.241.0.1%d", i), private, "adopt-services")
		}
	}
	solo, err := c.natGatewayPort(tenantThree+"-main", "adopt-arp")
	ok(err)
	ok(nb.AddNat(tenantThree+"-main", ovnnb.NATTypeDNATAndSNAT, "198.51.100.30", "10.3.0.20", "02:00:00:00:07:09",
		ovs.PodNameToPortName("solo-0", tenantThree, util.OvnProvider), solo, nil))
	nat(tenantOne+"-main", ovnnb.NATTypeDNATAndSNAT, "203.0.113.20", "10.1.0.20", "adopt-public")
	nat(tenantOne+"-main", ovnnb.NATTypeDNATAndSNAT, "203.0.113.21", "10.1.0.21", "adopt-public")
	nat(tenantOne+"-main", ovnnb.NATTypeSNAT, "203.0.113.22", "10.1.0.0/24", "adopt-public")
	nat(tenantThree+"-main", ovnnb.NATTypeSNAT, "198.51.100.22", "10.3.0.0/24", "adopt-arp")
	for i, n := range hubNetworks {
		for _, private := range privateRanges {
			nat(n.vpc, ovnnb.NATTypeSNAT, fmt.Sprintf("10.241.0.5%d", i), private, "adopt-services")
		}
		if n.public != "" {
			nat(n.vpc, ovnnb.NATTypeSNAT, n.public, n.cidr, "adopt-public")
		}
	}
	nat("adopt-hub", ovnnb.NATTypeSNAT, hubNetworks[0].public, "10.53.0.0/24", "adopt-public")

	// The ports of the workloads.
	for _, w := range adoptionWorkloads() {
		name := ovs.PodNameToPortName(w.owner(), w.namespace, util.OvnProvider)
		ok(nb.CreateLogicalSwitchPort(w.subnet, name, w.ip, w.mac, w.owner(), w.namespace, true, w.groups, w.pair, false, nil, w.router))
	}
	// The engine listed a virtual machine once for each of its pods.
	parent := ovs.PodNameToPortName("db", tenantOne, util.OvnProvider)
	ok(nb.CreateVirtualLogicalSwitchPort(pairVip, webSubnet, pairAddress))
	ok(nb.SetVirtualLogicalSwitchPortVirtualParents(pairVip, parent+","+parent))
	// The groups, by the handler of the engine itself.
	for _, sg := range sgs {
		_, err := c.config.FabricClient.FabricV1().SecurityGroups().Create(context.Background(), sg.DeepCopy(), metav1.CreateOptions{})
		ok(err)
	}
	for _, sg := range sgs {
		ok(c.handleAddOrUpdateSg(sg.Name, false))
	}
	for _, w := range adoptionWorkloads() {
		if w.groups != "" {
			ok(nb.PortGroupAddPorts(ovs.GetSgPortGroupName(w.groups), ovs.PodNameToPortName(w.owner(), w.namespace, util.OvnProvider)))
		}
	}

	// The balancers of the Vpc, on its router and switch, with the health check of the public one.
	lb := "vpc-" + tenantOne + "-main-tcp-load"
	ok(nb.CreateLoadBalancer(lb, ovnnb.LoadBalancerProtocolTCP))
	for _, vip := range []string{"203.0.113.23:80", "10.1.0.100:80"} {
		ok(nb.LoadBalancerAddVip(lb, vip, "10.1.0.20:8080", "10.1.0.21:8080"))
		ok(nb.AddLoadBalancerHealthCheck(lb, vip, map[string]string{util.SwitchLBRuleSubnet: webSubnet}))
	}
	ok(nb.LoadBalancerAddIPPortMapping(lb, "203.0.113.23:80", map[string]string{
		"10.1.0.20": "web-0." + tenantOne + ":10.1.0.250", "10.1.0.21": "db." + tenantOne + ":10.1.0.250",
	}))
	ok(nb.LogicalRouterUpdateLoadBalancers(tenantOne+"-main", "insert", lb))
	ok(nb.LogicalSwitchUpdateLoadBalancers(webSubnet, "insert", lb))
}

// pods are the running workloads and their IP records.
func (a *adoption) pods() {
	t, ctx := a.t, context.Background()
	for _, w := range adoptionWorkloads() {
		annotations := map[string]string{
			util.LogicalSwitchAnnotation: w.subnet, util.LogicalRouterAnnotation: w.router,
			util.IPAddressAnnotation: w.ip, util.MacAddressAnnotation: w.mac, util.AllocatedAnnotation: "true",
		}
		labels := map[string]string{}
		if w.vm != "" {
			labels["vm.kubevirt.io/name"] = w.vm
			annotations[fmt.Sprintf(util.VMAnnotationTemplate, util.OvnProvider)] = w.vm
		} else if w.namespace == tenantOne {
			labels["app"] = "web"
		}
		if w.vm != "" {
			labels["app"] = "web"
		}
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Namespace: w.namespace, Name: w.pod, Labels: labels, Annotations: annotations},
			Spec:       corev1.PodSpec{NodeName: "gw", Containers: []corev1.Container{{Name: "c", Image: "i"}}},
		}
		require.NoError(t, a.api.Client.Create(ctx, pod))
		pod.Status = corev1.PodStatus{Phase: corev1.PodRunning, PodIPs: []corev1.PodIP{{IP: w.ip}}}
		require.NoError(t, a.api.Client.Status().Update(ctx, pod))
		ip := &fabricv1.IP{
			ObjectMeta: metav1.ObjectMeta{Name: ovs.PodNameToPortName(w.owner(), w.namespace, util.OvnProvider)},
			Spec: fabricv1.IPSpec{
				Namespace: w.namespace, PodName: w.owner(), Subnet: w.subnet, NodeName: "gw",
				IPAddress: w.ip, V4IPAddress: w.ip, MacAddress: w.mac,
			},
		}
		require.NoError(t, a.api.Client.Create(ctx, ip))
		t.Cleanup(func() {
			_ = a.api.Client.Delete(ctx, ip)
			_ = a.api.Client.Delete(ctx, pod, client.GracePeriodSeconds(0))
		})
	}
}

// engineStarts runs the cleanups of the engine of the new release over what the old one
// left, with the old objects still there.
func (a *adoption) engineStarts() {
	t := a.t
	a.c.config.EnableLb, a.c.config.ClusterTCPLoadBalancer = true, "cluster-tcp-loadbalancer"
	// the row of an OvnDnatRule, and the port of an OvnEip that has one
	require.NoError(t, a.nb.CreateLoadBalancer("adopt-dnat", ovnnb.LoadBalancerProtocolTCP))
	require.NoError(t, a.nb.CreateBareLogicalSwitchPort("adopt-public", "adopt-bfd", "203.0.113.9", "02:00:00:00:08:01"))
	_, err := a.c.config.DynamicClient.Resource(ovnEipResource).Create(context.Background(), oldEipObject("adopt-bfd", "adopt-public", util.OvnEipTypeLSP), metav1.CreateOptions{})
	require.NoError(t, err)

	// The informer of the engine has the pods of the region.
	var pods corev1.PodList
	require.NoError(t, a.api.Client.List(context.Background(), &pods))
	index := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	for i := range pods.Items {
		pod := &pods.Items[i]
		if vm := pod.Labels["vm.kubevirt.io/name"]; vm != "" {
			pod.OwnerReferences = []metav1.OwnerReference{{
				APIVersion: kubevirtv1.SchemeGroupVersion.String(), Kind: util.KindVirtualMachineInstance, Name: vm, UID: "vmi",
			}}
		}
		require.NoError(t, index.Add(pod))
	}
	a.c.config.EnableKeepVMIP = true
	a.c.podsLister = listerscorev1.NewPodLister(index)

	before := a.rowsOfOVN(true)
	require.NoError(t, a.c.gcLoadBalancer())
	lastNoPodLSP.Clear()
	// a port goes on the second run that finds it without a workload
	for range 2 {
		a.c.config.KubevirtClient = mockKubevirtList(t, nil, k8serrors.NewNotFound(schema.GroupResource{}, ""))
		require.NoError(t, a.c.markAndCleanLSP())
	}
	require.Empty(t, kept(t, before, a.rowsOfOVN(true)), "the engine writes no row")
}

// engine reports every record ready, as the engine does once it has written its rows.
func (a *adoption) engine() {
	t, ctx := a.t, context.Background()
	// A controller writes a record between the read and the write now and then.
	update := func(o client.Object) {
		if err := a.api.Client.Status().Update(ctx, o); !k8serrors.IsConflict(err) {
			require.NoError(t, err)
		}
	}

	var vpcs fabricv1.VpcList
	require.NoError(t, a.api.Client.List(ctx, &vpcs))
	for _, vpc := range vpcs.Items {
		if !strings.HasPrefix(vpc.Name, "adopt-") {
			continue
		}
		vpc.Status.Standby, vpc.Status.Router = true, vpc.Name
		vpc.Status.EnableExternal, vpc.Status.ExtraExternalSubnets = vpc.Spec.EnableExternal, vpc.Spec.ExtraExternalSubnets
		vpc.Status.ExternalPorts = nil
		for _, external := range vpc.Spec.ExtraExternalSubnets {
			lrp, err := a.nb.GetLogicalRouterPort(vpc.Name+"-"+external, false)
			require.NoError(t, err)
			vpc.Status.ExternalPorts = append(vpc.Status.ExternalPorts, fabricv1.VpcExternalPort{Subnet: external, IP: strings.Split(lrp.Networks[0], "/")[0], MAC: lrp.MAC})
		}
		vpc.Status.VpcPeerings = nil
		for _, peering := range vpc.Spec.VpcPeerings {
			vpc.Status.VpcPeerings = append(vpc.Status.VpcPeerings, peering.RemoteVpc)
		}
		update(&vpc)
	}
	var subnets fabricv1.SubnetList
	require.NoError(t, a.api.Client.List(ctx, &subnets))
	for _, s := range subnets.Items {
		if !strings.HasPrefix(s.Name, "adopt-") {
			continue
		}
		s.Status.Ready("Ready", "")
		update(&s)
	}
	var groups fabricv1.SecurityGroupList
	require.NoError(t, a.api.Client.List(ctx, &groups))
	for _, g := range groups.Items {
		g.Status.PortGroup, g.Status.ObservedGeneration = ovs.GetSgPortGroupName(g.Name), g.Generation
		g.Status.IngressLastSyncSuccess, g.Status.EgressLastSyncSuccess = true, true
		update(&g)
	}
}

// routesOfRecords are the routes that the records of the hub and its spokes state.
func (a *adoption) routesOfRecords() map[string][]string {
	out := map[string][]string{}
	for _, n := range hubNetworks {
		vpc := &fabricv1.Vpc{}
		require.NoError(a.t, a.api.Client.Get(context.Background(), client.ObjectKey{Name: n.vpc}, vpc))
		for _, r := range vpc.Spec.StaticRoutes {
			out[n.vpc] = append(out[n.vpc], r.CIDR+" "+r.NextHopIP)
		}
		for _, r := range vpc.Spec.PolicyRoutes {
			out[n.vpc] = append(out[n.vpc], r.Match+" "+string(r.Action))
		}
		slices.Sort(out[n.vpc])
	}
	return out
}

// ofEarlierRelease is what the records hold that the engine of the earlier release reads
// and no public object says: the rules of the groups and the routing of the routers.
func (a *adoption) ofEarlierRelease() map[string]any {
	t, ctx := a.t, context.Background()
	out := map[string]any{}
	var groups fabricv1.SecurityGroupList
	require.NoError(t, a.api.Client.List(ctx, &groups))
	for _, g := range groups.Items {
		if strings.HasPrefix(g.Name, "adopt-") {
			out["SecurityGroup "+g.Name] = g.Spec
		}
	}
	var vpcs fabricv1.VpcList
	require.NoError(t, a.api.Client.List(ctx, &vpcs))
	for _, v := range vpcs.Items {
		if strings.HasPrefix(v.Name, "adopt-") {
			out["Vpc "+v.Name] = v.Spec.DynamicRouting
		}
	}
	return out
}

// run starts every controller, with the libraries that fabric-controller gives them, and
// returns how to stop it.
func (a *adoption) run() (stop func()) {
	t := a.t
	ctx, cancel := context.WithCancel(context.Background())
	skip := true
	mgr, err := ctrl.NewManager(a.api.Config, ctrl.Options{
		Scheme: a.api.Scheme, Metrics: metricsserver.Options{BindAddress: "0"},
		Controller: config.Controller{SkipNameValidation: &skip},
	})
	require.NoError(t, err)
	cfg := netapi.DefaultConfig()
	cfg.DryRun = a.dry
	current := func() netapi.Config { return cfg }
	a.c.publicAPI = publicAPI{reader: a.api.Client, config: current}
	require.NoError(t, addresses.Restore(ctx, a.api.Client, a.c.networkAddresses(a.api.Client), netapi.Restorers()))
	added, err := all.Setup(mgr, a.c.networkDeps(a.api.Client, current))
	require.NoError(t, err)
	require.Positive(t, added)
	stopped := make(chan error, 1)
	go func() { stopped <- mgr.Start(ctx) }()
	stop = func() {
		cancel()
		if stopped != nil {
			require.NoError(t, <-stopped)
			stopped = nil
		}
	}
	t.Cleanup(stop)
	return stop
}

// rowsOfOVN are the rows of the northbound database by table and UUID.
func (a *adoption) rowsOfOVN(withExternalIDs bool) map[string]string {
	t := a.t
	out := map[string]string{}
	add := func(rows any) {
		require.NoError(t, a.nb.List(context.Background(), rows))
		data, err := json.Marshal(rows)
		require.NoError(t, err)
		var list []map[string]any
		require.NoError(t, json.Unmarshal(data, &list))
		for _, row := range list {
			if !withExternalIDs {
				delete(row, "ExternalIDs")
			}
			sortSets(row)
			text, err := json.Marshal(row)
			require.NoError(t, err)
			out[fmt.Sprintf("%T %v", rows, row["UUID"])] = string(text)
		}
	}
	for _, rows := range []any{
		&[]ovnnb.LogicalRouter{}, &[]ovnnb.LogicalRouterPort{}, &[]ovnnb.LogicalRouterStaticRoute{}, &[]ovnnb.LogicalRouterPolicy{},
		&[]ovnnb.NAT{}, &[]ovnnb.LogicalSwitch{}, &[]ovnnb.LogicalSwitchPort{}, &[]ovnnb.ACL{}, &[]ovnnb.PortGroup{},
		&[]ovnnb.AddressSet{}, &[]ovnnb.LoadBalancer{}, &[]ovnnb.LoadBalancerHealthCheck{}, &[]ovnnb.GatewayChassis{},
	} {
		add(rows)
	}
	return out
}

func sortSets(row map[string]any) {
	for _, value := range row {
		if set, ok := value.([]any); ok {
			sort.Slice(set, func(i, j int) bool { return fmt.Sprint(set[i]) < fmt.Sprint(set[j]) })
		}
	}
}

// versions are the resource versions of the records and public objects.
func (a *adoption) versions(records bool) map[string]string {
	t, ctx := a.t, context.Background()
	out := map[string]string{}
	kinds := []string{"Vpc", "Subnet", "Vlan", "SecurityGroup", "ProviderNetwork", "BgpConf", "DNSZone", "IPPool"}
	if records {
		for _, kind := range kinds {
			list := &unstructured.UnstructuredList{}
			list.SetGroupVersionKind(fabricv1.SchemeGroupVersion.WithKind(kind + "List"))
			require.NoError(t, a.api.Client.List(ctx, list))
			for _, item := range list.Items {
				out[kind+" "+item.GetName()] = item.GetResourceVersion()
			}
		}
		return out
	}
	for _, o := range a.public {
		u := o.DeepCopyObject().(*unstructured.Unstructured)
		require.NoError(t, a.api.Client.Get(ctx, client.ObjectKeyFromObject(o), u))
		out[u.GetKind()+" "+u.GetNamespace()+"/"+u.GetName()] = u.GetResourceVersion()
	}
	return out
}

// quiet waits until neither a row nor an object changes for a while.
func (a *adoption) quiet() {
	last, since, deadline := "", time.Now(), time.Now().Add(90*time.Second)
	var previous map[string]string
	for time.Since(since) < 6*time.Second {
		require.True(a.t, time.Now().Before(deadline), "the controllers never came to rest")
		a.engine()
		state := a.rowsOfOVN(true)
		maps.Copy(state, a.versions(false))
		maps.Copy(state, a.versions(true))
		now := fmt.Sprint(state)
		if now != last {
			// The last seconds say what never comes to rest.
			if last != "" && time.Until(deadline) < 15*time.Second {
				for key, value := range state {
					if previous[key] != value {
						a.t.Log("still changing: ", key, " ", value)
					}
				}
			}
			last, previous, since = now, state, time.Now()
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// notReady says which objects are not Ready, and why.
func (a *adoption) notReady() []string {
	var out []string
	for _, o := range a.public {
		u := o.DeepCopyObject().(*unstructured.Unstructured)
		require.NoError(a.t, a.api.Client.Get(context.Background(), client.ObjectKeyFromObject(o), u))
		conditions, _, _ := unstructured.NestedSlice(u.Object, "status", "conditions")
		ready := false
		var why []string
		for _, c := range conditions {
			condition := c.(map[string]any)
			if condition["type"] == "Ready" && condition["status"] == "True" {
				ready = true
			}
			if condition["status"] != "True" {
				why = append(why, fmt.Sprintf("%v %v %v", condition["type"], condition["reason"], condition["message"]))
			}
		}
		if !ready {
			out = append(out, fmt.Sprintf("%s %s/%s: %s", u.GetKind(), u.GetNamespace(), u.GetName(), strings.Join(why, "; ")))
		}
	}
	slices.Sort(out)
	return out
}

// groupRules are the rules of the port groups, without what says their order.
func (a *adoption) groupRules() []string {
	acls, err := a.nb.ListAcls("", nil)
	require.NoError(a.t, err)
	var out []string
	for _, acl := range acls {
		if strings.Contains(acl.Match, "@ovn.sg.") {
			out = append(out, fmt.Sprintf("%s %s %s", acl.Direction, acl.Match, acl.Action))
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// withoutGroupRules leaves out what the compiler of the security groups writes anew: the
// ACLs of the port groups and the lists of them.
func (a *adoption) withoutGroupRules(rows map[string]string) map[string]string {
	out := map[string]string{}
	for key, row := range rows {
		switch {
		case strings.Contains(key, "ovnnb.ACL ") && strings.Contains(row, "@ovn.sg."):
		case strings.Contains(key, "ovnnb.PortGroup "):
			var group map[string]any
			require.NoError(a.t, json.Unmarshal([]byte(row), &group))
			delete(group, "ACLs")
			text, err := json.Marshal(group)
			require.NoError(a.t, err)
			out[key] = string(text)
		default:
			out[key] = row
		}
	}
	return out
}

// kept fails for every row that is gone or differs, and returns the new ones by the key
// of kept. A new row may join the lists of an old one.
func kept(t *testing.T, before, after map[string]string) (added []string) {
	t.Helper()
	var uuids []string
	for key, row := range after {
		if _, there := before[key]; !there {
			added = append(added, key+" "+row)
			uuids = append(uuids, fmt.Sprintf(`"%s",`, key[strings.LastIndex(key, " ")+1:]))
		}
	}
	without := func(row string) string {
		for _, uuid := range uuids {
			row = strings.ReplaceAll(row, uuid, "")
			row = strings.ReplaceAll(row, ","+strings.TrimSuffix(uuid, ",")+"]", "]")
		}
		return row
	}
	for key, row := range before {
		now, there := after[key]
		if assert.True(t, there, "deleted: %s %s", key, row) {
			assert.Equal(t, row, without(now), "changed: %s", key)
		}
	}
	slices.Sort(added)
	return added
}

func TestAdoptionOfARegion(t *testing.T) {
	a := newAdoption(t)
	a.engineStarts()
	before, records := a.rowsOfOVN(true), a.versions(true)
	earlier := a.ofEarlierRelease()
	traffic, rules := a.rowsOfOVN(false), a.groupRules()
	routes := a.routesOfRecords()

	a.dry = true
	stop := a.run()
	a.quiet()
	require.Empty(t, kept(t, before, a.rowsOfOVN(true)), "a dry run writes no row")
	require.Equal(t, records, a.versions(true), "a dry run writes no record")
	require.True(t, k8serrors.IsNotFound(a.api.Client.Get(context.Background(), netapi.ClusterNetwork, &netv1.Network{})), "a dry run makes no cluster Network")
	stop()

	a.dry = false
	stop = a.run()
	a.quiet()
	for _, line := range a.notReady() {
		t.Log("not ready: ", line)
		assert.NotContains(t, line, "PrivateIP ")
		// The peerings with transit and the gateway of the hub hold what the region has.
		assert.False(t, strings.HasPrefix(line, "NetworkPeering "+platform) || strings.HasPrefix(line, "InternetGateway "+platform), line)
	}
	// The compiler writes the rules of a group anew, in one transaction: every old one
	// stays in what it says. New are the drop of each group, which the engine keeps on a
	// port group of its own, and the other family of a group peer.
	compiled := a.groupRules()
	assert.Subset(t, compiled, rules)
	for _, rule := range compiled {
		if !slices.Contains(rules, rule) {
			// A group peer covers both families; the set of the other one is empty here.
			assert.True(t, strings.HasSuffix(rule, "&& ip drop") || strings.Contains(rule, ".associated.v6 "), "new rule: %s", rule)
		}
	}
	// A new balancer has rows of its own beside those of the engine, which go with the
	// old kinds. They say the same.
	added := kept(t, a.withoutGroupRules(traffic), a.withoutGroupRules(a.rowsOfOVN(false)))
	for _, row := range added {
		assert.True(t, strings.Contains(row, "ovnnb.LoadBalancerHealthCheck ") || strings.Contains(row, `"Name":"netapi/LoadBalancer/`), "added: %s", row)
		if strings.Contains(row, "IPPortMappings") {
			assert.Contains(t, row, `"10.1.0.20":"web-0.adopt-one:10.1.0.250"`, "the health checks come from the same address")
		}
	}
	after := a.rowsOfOVN(true)
	cluster := &netv1.Network{}
	require.NoError(t, a.api.Client.Get(context.Background(), netapi.ClusterNetwork, cluster))
	assert.Equal(t, util.DefaultVpc, cluster.Status.OVNName)
	record := &fabricv1.Vpc{}
	require.NoError(t, a.api.Client.Get(context.Background(), types.NamespacedName{Name: tenantTwo + "-main"}, record))
	assert.True(t, slices.ContainsFunc(record.Spec.StaticRoutes, func(r *fabricv1.StaticRoute) bool { return r.NextHopIP == "10.2.0.30" }), "the route to a forwarding workload stays")
	var networks netv1.NetworkList
	require.NoError(t, a.api.Client.List(context.Background(), &networks, client.InNamespace(tenantTwo)))
	require.Len(t, networks.Items, 1)
	assert.True(t, meta.IsStatusConditionTrue(networks.Items[0].Status.Conditions, netv1.ConditionAccepted), "%v", networks.Items[0].Status.Conditions)
	// Spokes a and b have no transit agreement. The other paths must
	// reject any source outside the agreed return range.
	for _, from := range hubNetworks[1:] {
		for _, to := range hubNetworks[1:] {
			if from.vpc == to.vpc {
				continue
			}
			source := ""
			if from.vpc == "adopt-spoke-c" || to.vpc == "adopt-spoke-c" {
				source = ".src != " + from.cidr
			}
			routes["adopt-hub"] = append(routes["adopt-hub"], fmt.Sprintf(`inport == "adopt-hub-%s" && outport == "adopt-hub-%s" && ip4%s drop`, from.vpc, to.vpc, source))
		}
	}
	slices.Sort(routes["adopt-hub"])
	assert.Equal(t, routes, a.routesOfRecords(), "no record loses or changes a route")
	assert.Equal(t, earlier, a.ofEarlierRelease(), "what a way back needs stays in the records")
	stop()

	a.run()
	a.quiet()
	require.Empty(t, kept(t, after, a.rowsOfOVN(true)), "a restart writes nothing")

	// A project that is made beside the adopted ones: its Network and Subnet have one name.
	ctx := context.Background()
	require.NoError(t, a.api.Client.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "adopt-new"}}))
	network := &netv1.Network{ObjectMeta: metav1.ObjectMeta{Namespace: "adopt-new", Name: "default"}, Spec: netv1.NetworkSpec{CIDRs: []string{"10.60.0.0/16"}}}
	subnet := &netv1.Subnet{ObjectMeta: network.ObjectMeta, Spec: netv1.SubnetSpec{NetworkRef: netv1.ObjectRef{Name: "default"}, CIDRs: []string{"10.60.0.0/24"}}}
	require.NoError(t, a.api.Client.Create(ctx, network))
	require.NoError(t, a.api.Client.Create(ctx, subnet))
	a.quiet()
	require.NoError(t, a.api.Client.Get(ctx, client.ObjectKeyFromObject(network), network))
	require.NoError(t, a.api.Client.Get(ctx, client.ObjectKeyFromObject(subnet), subnet))
	require.NotEmpty(t, network.Status.OVNName)
	require.NotEmpty(t, subnet.Status.OVNName)
	require.NotEqual(t, network.Status.OVNName, subnet.Status.OVNName)
	kept(t, after, a.rowsOfOVN(true))
}
