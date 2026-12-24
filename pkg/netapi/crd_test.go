package netapi_test

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	gwv1 "sigs.k8s.io/gateway-api/apis/v1"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	gatewayv1 "github.com/cloudyfolks-io/fabric/pkg/apis/gateway/v1"
)

func startAPI(t *testing.T) client.Client {
	t.Helper()
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS is not set, make ut sets it")
	}
	env := &envtest.Environment{
		CRDDirectoryPaths:     []string{"../../charts/fabric/charts/fabric-crds/templates/crds.yaml"},
		ErrorIfCRDPathMissing: true,
	}
	cfg, err := env.Start()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, env.Stop()) })

	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, netv1.AddToScheme(scheme))
	require.NoError(t, gatewayv1.AddToScheme(scheme))
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	require.NoError(t, err)
	return c
}

func meta(name string) metav1.ObjectMeta {
	return metav1.ObjectMeta{Name: name, Namespace: "default"}
}

type bad[T client.Object] struct {
	want   string
	change func(T)
}

// check creates the valid object, then expects every bad create and every bad update to be
// refused with a message that contains its want.
func check[T client.Object](t *testing.T, c client.Client, valid func() T, creates, updates []bad[T]) {
	t.Helper()
	ctx := context.Background()
	for _, b := range creates {
		obj := valid()
		b.change(obj)
		err := c.Create(ctx, obj, client.DryRunAll)
		if err == nil || !strings.Contains(err.Error(), b.want) {
			t.Errorf("create %T: got %v, want %q", obj, err, b.want)
		}
	}
	require.NoError(t, c.Create(ctx, valid()))
	for _, b := range updates {
		obj := valid()
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(obj), obj))
		b.change(obj)
		err := c.Update(ctx, obj, client.DryRunAll)
		if err == nil || !strings.Contains(err.Error(), b.want) {
			t.Errorf("update %T: got %v, want %q", obj, err, b.want)
		}
	}
}

func accepted(t *testing.T, c client.Client, objs ...client.Object) {
	t.Helper()
	for i, obj := range objs {
		if err := c.Create(context.Background(), obj, client.DryRunAll); err != nil {
			t.Errorf("valid object %d %T refused: %v", i, obj, err)
		}
	}
}

func selector() *metav1.LabelSelector {
	return &metav1.LabelSelector{MatchLabels: map[string]string{"a": "b"}}
}

func many(n int, v string) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = v
	}
	return out
}

const badName = "DNS label"

func TestCRDs(t *testing.T) {
	c := startAPI(t)
	long := strings.Repeat("a", 64)

	t.Run("Network", func(t *testing.T) {
		valid := func() *netv1.Network {
			return &netv1.Network{ObjectMeta: meta("n1"), Spec: netv1.NetworkSpec{
				CIDRs:        []string{"10.0.0.0/16", "fd00::/64"},
				StaticRoutes: []netv1.StaticRoute{{CIDR: "192.168.0.0/24", NextHop: "10.0.0.9"}},
			}}
		}
		type n = *netv1.Network
		check(t, c, valid, []bad[n]{
			{badName, func(o n) { o.Name = long }},
			{badName, func(o n) { o.Name = "a.b" }},
			{"spec.cidrs", func(o n) { o.Spec.CIDRs = []string{}; o.Spec.StaticRoutes = nil }},
			{"canonical", func(o n) { o.Spec.CIDRs = []string{"10.0.0.1/16"}; o.Spec.StaticRoutes = nil }},
			{"canonical", func(o n) { o.Spec.CIDRs = []string{"x"}; o.Spec.StaticRoutes = nil }},
			{"must not overlap", func(o n) { o.Spec.CIDRs = []string{"10.0.0.0/16", "10.0.1.0/24"} }},
			{"Too many", func(o n) { o.Spec.CIDRs = many(9, "10.0.0.0/16") }},
			{"default route", func(o n) { o.Spec.StaticRoutes[0].CIDR = "0.0.0.0/0" }},
			{"nextHop must be an IP", func(o n) { o.Spec.StaticRoutes[0].NextHop = "x" }},
			{"nextHop of a static route", func(o n) { o.Spec.StaticRoutes[0].NextHop = "10.9.0.1" }},
			{"spec.internetAccess", func(o n) { o.Spec.InternetAccess = "Public" }},
			{"with from Selector", func(o n) { o.Spec.AllowedNamespaces = netv1.AllowedNamespaces{From: "Selector"} }},
			{"with from Selector", func(o n) { o.Spec.AllowedNamespaces = netv1.AllowedNamespaces{Selector: selector()} }},
			{"spec.allowedNamespaces.from", func(o n) { o.Spec.AllowedNamespaces.From = "None" }},
			{"spec.externalNetworkRefs", func(o n) { o.Spec.ExternalNetworkRefs = []netv1.LocalRef{{Name: ""}} }},
		}, []bad[n]{
			{"cannot be removed", func(o n) { o.Spec.CIDRs = o.Spec.CIDRs[:1] }},
		})
	})

	t.Run("Subnet", func(t *testing.T) {
		valid := func() *netv1.Subnet {
			return &netv1.Subnet{ObjectMeta: meta("s1"), Spec: netv1.SubnetSpec{
				NetworkRef: netv1.ObjectRef{Name: "n1"}, CIDRs: []string{"10.0.1.0/24"}, Gateway: "10.0.1.1",
			}}
		}
		type s = *netv1.Subnet
		accepted(t, c, func() s {
			o := valid()
			o.Name = "s2"
			o.Spec.ExcludeIPs = []string{"10.0.1.5", "10.0.1.10..10.0.1.20"}
			o.Spec.DHCP = &netv1.DHCP{Enabled: true, DNSServers: []string{"1.1.1.1"}, MTU: 1400}
			o.Spec.Isolated = true
			o.Spec.IsolationExceptions = &netv1.IsolationExceptions{From: []string{"10.0.0.0/8"}, To: []string{"fd00::/8"}}
			o.Spec.PublicIPv6 = true
			o.Spec.Bandwidth = &netv1.Bandwidth{Max: netv1.Rates{Ingress: 100}}
			return o
		}())
		check(t, c, valid, []bad[s]{
			{badName, func(o s) { o.Name = long }},
			{"canonical", func(o s) { o.Spec.CIDRs = []string{"10.0.1.1/24"} }},
			{"one range per address family", func(o s) { o.Spec.CIDRs = []string{"10.0.1.0/24", "10.0.2.0/24"} }},
			{"Too many", func(o s) { o.Spec.CIDRs = many(3, "10.0.1.0/24") }},
			{"gateway must be an IP", func(o s) { o.Spec.Gateway = "x" }},
			{"gateway must be inside", func(o s) { o.Spec.Gateway = "10.9.0.1" }},
			{"excludeIPs takes", func(o s) { o.Spec.ExcludeIPs = []string{"10.0.1.1..x"} }},
			{"dnsServers takes", func(o s) { o.Spec.DHCP = &netv1.DHCP{DNSServers: []string{"x"}} }},
			{"spec.dhcp.mtu", func(o s) { o.Spec.DHCP = &netv1.DHCP{MTU: 100} }},
			{"isolationExceptions needs isolated", func(o s) { o.Spec.IsolationExceptions = &netv1.IsolationExceptions{} }},
			{"from takes CIDRs", func(o s) {
				o.Spec.Isolated, o.Spec.IsolationExceptions = true, &netv1.IsolationExceptions{From: []string{"x"}}
			}},
			{"to takes CIDRs", func(o s) {
				o.Spec.Isolated, o.Spec.IsolationExceptions = true, &netv1.IsolationExceptions{To: []string{"x"}}
			}},
			{"cidrs has no IPv6", func(o s) { o.Spec.PublicIPv6, o.Spec.CIDRs, o.Spec.Gateway = true, []string{"fd00::/64"}, "" }},
			{"spec.bandwidth", func(o s) { o.Spec.Bandwidth = &netv1.Bandwidth{Default: netv1.Rates{Egress: 2000000}} }},
			{"spec.networkRef.name", func(o s) { o.Spec.NetworkRef.Name = "" }},
		}, []bad[s]{
			{"networkRef is immutable", func(o s) { o.Spec.NetworkRef.Name = "n2" }},
			{"cidrs is immutable", func(o s) { o.Spec.CIDRs, o.Spec.Gateway = []string{"10.0.2.0/24"}, "" }},
			{"publicIPv6 is immutable", func(o s) { o.Spec.PublicIPv6 = true }},
		})
	})

	t.Run("SecurityGroup", func(t *testing.T) {
		valid := func() *netv1.SecurityGroup {
			return &netv1.SecurityGroup{ObjectMeta: meta("g1"), Spec: netv1.SecurityGroupSpec{
				Ingress: []netv1.IngressRule{{
					RuleMatch: netv1.RuleMatch{Protocol: netv1.RuleProtocolTCP, Ports: "80-90"},
					From:      netv1.Peer{CIDR: "0.0.0.0/0"},
				}},
				Egress: []netv1.EgressRule{{To: netv1.Peer{SecurityGroupRef: &netv1.LocalRef{Name: "g1"}}}},
			}}
		}
		type g = *netv1.SecurityGroup
		check(t, c, valid, []bad[g]{
			{badName, func(o g) { o.Name = long }},
			{"ports needs protocol", func(o g) { o.Spec.Ingress[0].Protocol = netv1.RuleProtocolICMP }},
			{"ports needs protocol", func(o g) { o.Spec.Ingress[0].Protocol = "" }},
			{"spec.ingress[0].ports", func(o g) { o.Spec.Ingress[0].Ports = "a" }},
			{"lower one first", func(o g) { o.Spec.Ingress[0].Ports = "90-80" }},
			{"lower one first", func(o g) { o.Spec.Ingress[0].Ports = "0" }},
			{"lower one first", func(o g) { o.Spec.Ingress[0].Ports = "70000" }},
			{"spec.ingress[0].priority", func(o g) { o.Spec.Ingress[0].Priority = 1001 }},
			{"spec.ingress[0].action", func(o g) { o.Spec.Ingress[0].Action = "Log" }},
			{"spec.ingress[0].protocol", func(o g) { o.Spec.Ingress[0].Protocol = "GRE" }},
			{"exactly one of cidr", func(o g) { o.Spec.Ingress[0].From = netv1.Peer{} }},
			{"exactly one of cidr", func(o g) { o.Spec.Egress[0].To.CIDR = "10.0.0.0/8" }},
			{"cidr must be a CIDR", func(o g) { o.Spec.Ingress[0].From.CIDR = "x" }},
			{"Too many", func(o g) {
				rules := make([]netv1.IngressRule, 101)
				for i := range rules {
					rules[i] = o.Spec.Ingress[0]
				}
				o.Spec.Ingress = rules
			}},
		}, nil)
	})

	t.Run("ElasticIP", func(t *testing.T) {
		valid := func() *netv1.ElasticIP {
			return &netv1.ElasticIP{ObjectMeta: meta("e1"), Spec: netv1.ElasticIPSpec{
				ExternalNetworkRef: &netv1.LocalRef{Name: "x1"}, Address: "203.0.113.5",
				PortForwards: []netv1.PortForward{{Port: 80, Target: netv1.WorkloadRef{Kind: "Pod", Name: "p"}}},
			}}
		}
		type e = *netv1.ElasticIP
		accepted(t, c,
			&netv1.ElasticIP{ObjectMeta: meta("e2")},
			&netv1.ElasticIP{ObjectMeta: meta("e3"), Spec: netv1.ElasticIPSpec{Target: &netv1.WorkloadRef{
				Kind: "Address", Address: "10.0.1.4", SubnetRef: &netv1.LocalRef{Name: "s1"},
			}}},
		)
		check(t, c, valid, []bad[e]{
			{badName, func(o e) { o.Name = long }},
			{"at most one of target", func(o e) { o.Spec.Target = &netv1.WorkloadRef{Kind: "Pod", Name: "p"} }},
			{"address must be an IP", func(o e) { o.Spec.Address = "x" }},
			{"kind Address takes", func(o e) { o.Spec.PortForwards[0].Target = netv1.WorkloadRef{Kind: "Pod"} }},
			{"kind Address takes", func(o e) { o.Spec.PortForwards[0].Target.Address = "10.0.0.1" }},
			{"kind Address takes", func(o e) {
				o.Spec.PortForwards[0].Target = netv1.WorkloadRef{Kind: "Address", Address: "10.0.0.1"}
			}},
			{"address must be an IP", func(o e) {
				o.Spec.PortForwards[0].Target = netv1.WorkloadRef{Kind: "Address", Address: "x", SubnetRef: &netv1.LocalRef{Name: "s1"}}
			}},
			{"spec.portForwards[0].target.kind", func(o e) { o.Spec.PortForwards[0].Target.Kind = "Node" }},
			{"spec.portForwards[0].port", func(o e) { o.Spec.PortForwards[0].Port = 70000 }},
			{"spec.portForwards[0].targetPort", func(o e) { o.Spec.PortForwards[0].TargetPort = 70000 }},
			{"spec.portForwards[0].protocol", func(o e) { o.Spec.PortForwards[0].Protocol = "ICMP" }},
			{"Duplicate value", func(o e) { o.Spec.PortForwards = append(o.Spec.PortForwards, o.Spec.PortForwards[0]) }},
		}, []bad[e]{
			{"externalNetworkRef is immutable", func(o e) { o.Spec.ExternalNetworkRef.Name = "x2" }},
			{"externalNetworkRef is immutable", func(o e) { o.Spec.ExternalNetworkRef = nil }},
			{"address is immutable", func(o e) { o.Spec.Address = "203.0.113.6" }},
			{"address is immutable", func(o e) { o.Spec.Address = "" }},
		})
	})

	t.Run("LoadBalancer", func(t *testing.T) {
		valid := func() *netv1.LoadBalancer {
			return &netv1.LoadBalancer{ObjectMeta: meta("l1"), Spec: netv1.LoadBalancerSpec{
				Frontend:  netv1.Frontend{ElasticIPRef: &netv1.LocalRef{Name: "e1"}},
				Listeners: []netv1.Listener{{Port: 80, TargetPort: 8080, Targets: netv1.Targets{Selector: selector()}}},
			}}
		}
		type l = *netv1.LoadBalancer
		accepted(t, c, func() l {
			o := valid()
			o.Name = "l2"
			o.Spec.Frontend = netv1.Frontend{Internal: &netv1.InternalFrontend{SubnetRef: netv1.ObjectRef{Name: "s1", Namespace: "other"}}}
			o.Spec.Listeners[0].Targets = netv1.Targets{Members: []netv1.WorkloadRef{{Kind: "VirtualMachine", Name: "vm"}}}
			return o
		}())
		check(t, c, valid, []bad[l]{
			{badName, func(o l) { o.Name = long }},
			{"exactly one of elasticIPRef", func(o l) { o.Spec.Frontend = netv1.Frontend{} }},
			{"exactly one of elasticIPRef", func(o l) {
				o.Spec.Frontend.Internal = &netv1.InternalFrontend{SubnetRef: netv1.ObjectRef{Name: "s1"}}
			}},
			{"address must be an IP", func(o l) {
				o.Spec.Frontend = netv1.Frontend{Internal: &netv1.InternalFrontend{SubnetRef: netv1.ObjectRef{Name: "s1"}, Address: "x"}}
			}},
			{"spec.listeners", func(o l) { o.Spec.Listeners = []netv1.Listener{} }},
			{"Duplicate value", func(o l) { o.Spec.Listeners = append(o.Spec.Listeners, o.Spec.Listeners[0]) }},
			{"spec.listeners[0].port", func(o l) { o.Spec.Listeners[0].Port = 70000 }},
			{"spec.listeners[0].targetPort", func(o l) { o.Spec.Listeners[0].TargetPort = 0 }},
			{"spec.listeners[0].protocol", func(o l) { o.Spec.Listeners[0].Protocol = "HTTP" }},
			{"spec.listeners[0].sessionAffinity", func(o l) { o.Spec.Listeners[0].SessionAffinity = "Cookie" }},
			{"spec.listeners[0].healthCheck", func(o l) { o.Spec.Listeners[0].HealthCheck.IntervalSeconds = -1 }},
			{"at most one of selector", func(o l) {
				o.Spec.Listeners[0].Targets.Members = []netv1.WorkloadRef{{Kind: "Pod", Name: "p"}}
			}},
			{"members are pods", func(o l) {
				o.Spec.Listeners[0].Targets = netv1.Targets{Members: []netv1.WorkloadRef{{Kind: "PrivateIP", Name: "p"}}}
			}},
		}, []bad[l]{
			{"frontend is immutable", func(o l) { o.Spec.Frontend.ElasticIPRef.Name = "e2" }},
		})
	})

	t.Run("InternetGateway", func(t *testing.T) {
		valid := func() *netv1.InternetGateway {
			return &netv1.InternetGateway{ObjectMeta: meta("i1"), Spec: netv1.InternetGatewaySpec{
				NetworkRef: netv1.LocalRef{Name: "n1"}, ElasticIPRef: netv1.LocalRef{Name: "e1"},
			}}
		}
		type i = *netv1.InternetGateway
		check(t, c, valid, []bad[i]{
			{badName, func(o i) { o.Name = long }},
			{"spec.elasticIPRef.name", func(o i) { o.Spec.ElasticIPRef.Name = "" }},
			{"Too many", func(o i) {
				for range 65 {
					o.Spec.SubnetRefs = append(o.Spec.SubnetRefs, netv1.LocalRef{Name: "s"})
				}
			}},
		}, []bad[i]{
			{"networkRef is immutable", func(o i) { o.Spec.NetworkRef.Name = "n2" }},
		})
	})

	t.Run("NetworkPeering", func(t *testing.T) {
		valid := func() *netv1.NetworkPeering {
			return &netv1.NetworkPeering{ObjectMeta: meta("p1"), Spec: netv1.NetworkPeeringSpec{
				NetworkRef: netv1.LocalRef{Name: "n1"}, PeerRef: netv1.ObjectRef{Name: "n2", Namespace: "other"},
				Routes: []string{"10.0.0.0/24"},
			}}
		}
		type p = *netv1.NetworkPeering
		check(t, c, valid, []bad[p]{
			{badName, func(o p) { o.Name = long }},
			{"routes must be canonical", func(o p) { o.Spec.Routes = []string{"10.0.0.1/24"} }},
		}, []bad[p]{
			{"networkRef is immutable", func(o p) { o.Spec.NetworkRef.Name = "n3" }},
			{"peerRef is immutable", func(o p) { o.Spec.PeerRef.Namespace = "third" }},
		})
	})

	t.Run("DNSZone", func(t *testing.T) {
		valid := func() *netv1.DNSZone {
			return &netv1.DNSZone{ObjectMeta: meta("z1"), Spec: netv1.DNSZoneSpec{
				Zone: "corp.internal", Records: []netv1.DNSRecord{{Name: "db", IPs: []string{"10.0.0.1"}}},
			}}
		}
		type z = *netv1.DNSZone
		check(t, c, valid, []bad[z]{
			{badName, func(o z) { o.Name = long }},
			{"spec.zone", func(o z) { o.Spec.Zone = "Corp." }},
			{"ips takes IP", func(o z) { o.Spec.Records[0].IPs = []string{"x"} }},
			{"spec.records[0].ips", func(o z) { o.Spec.Records[0].IPs = []string{} }},
			{"Duplicate value", func(o z) { o.Spec.Records = append(o.Spec.Records, o.Spec.Records[0]) }},
		}, nil)
	})

	t.Run("PrivateIP", func(t *testing.T) {
		valid := func() *netv1.PrivateIP {
			return &netv1.PrivateIP{ObjectMeta: meta("v1"), Spec: netv1.PrivateIPSpec{
				SubnetRef: netv1.LocalRef{Name: "s1"}, Address: "10.0.1.9",
				Holders: []netv1.WorkloadRef{{Kind: "Pod", Name: "p"}},
			}}
		}
		type v = *netv1.PrivateIP
		check(t, c, valid, []bad[v]{
			{badName, func(o v) { o.Name = long }},
			{"address must be an IP", func(o v) { o.Spec.Address = "x" }},
			{"holders are pods", func(o v) { o.Spec.Holders[0].Kind = "PrivateIP" }},
		}, []bad[v]{
			{"subnetRef is immutable", func(o v) { o.Spec.SubnetRef.Name = "s2" }},
			{"address is immutable", func(o v) { o.Spec.Address = "10.0.1.10" }},
			{"address is immutable", func(o v) { o.Spec.Address = "" }},
		})
	})

	t.Run("IPPool", func(t *testing.T) {
		valid := func() *netv1.IPPool {
			return &netv1.IPPool{ObjectMeta: meta("pool1"), Spec: netv1.IPPoolSpec{
				SubnetRef: netv1.LocalRef{Name: "s1"}, IPs: []string{"10.0.1.5", "10.0.1.6..10.0.1.9", "10.0.1.64/28"},
			}}
		}
		type p = *netv1.IPPool
		check(t, c, valid, []bad[p]{
			{badName, func(o p) { o.Name = long }},
			{"ips takes addresses", func(o p) { o.Spec.IPs = []string{"x"} }},
			{"spec.ips", func(o p) { o.Spec.IPs = []string{} }},
		}, nil)
	})

	t.Run("IPAllocation", func(t *testing.T) {
		valid := func() *netv1.IPAllocation {
			// The name is not a DNS label: it mirrors the record of the engine.
			return &netv1.IPAllocation{ObjectMeta: meta("vm.default"), Spec: netv1.IPAllocationSpec{
				SubnetRef: netv1.ObjectRef{Name: "s1"}, OwnerKind: "VirtualMachine", OwnerName: "vm",
				Addresses: []string{"10.0.1.3"},
			}}
		}
		type a = *netv1.IPAllocation
		check(t, c, valid, []bad[a]{
			{"spec.addresses", func(o a) { o.Spec.Addresses = many(3, "10.0.1.3") }},
			{"spec.mac", func(o a) { o.Spec.MAC = strings.Repeat("a", 18) }},
		}, nil)
	})

	t.Run("ExternalNetwork", func(t *testing.T) {
		valid := func() *netv1.ExternalNetwork {
			return &netv1.ExternalNetwork{ObjectMeta: metav1.ObjectMeta{Name: "x1"}, Spec: netv1.ExternalNetworkSpec{
				ProviderNetworkRef: &netv1.LocalRef{Name: "pn"}, VlanID: 10,
				CIDRs: []string{"203.0.113.0/24"}, Gateways: []string{"203.0.113.1"},
			}}
		}
		type x = *netv1.ExternalNetwork
		bgp := func(o x) {
			o.Name, o.Spec.ProviderNetworkRef, o.Spec.Gateways, o.Spec.VlanID = "x2", nil, nil, 0
			o.Spec.Announce, o.Spec.BGPTransitRef = netv1.AnnounceBGP, &netv1.LocalRef{Name: "x1"}
		}
		shared := func(o x) {
			o.Name, o.Spec.Purpose = "x3", netv1.PurposeSharedServices
			o.Spec.SharedServices = &netv1.SharedServices{IdentityRange: "203.0.113.128/25", ReachableCIDRs: []string{"10.0.0.0/8"}}
			o.Spec.IPv6Delegation = &netv1.IPv6Delegation{Prefix: "2001:db8::/48"}
			o.Spec.ExcludeIPs = []string{"203.0.113.2..203.0.113.9"}
		}
		for _, change := range []func(x){bgp, shared} {
			o := valid()
			change(o)
			accepted(t, c, o)
		}
		check(t, c, valid, []bad[x]{
			{"providerNetworkRef is required", func(o x) { o.Spec.ProviderNetworkRef = nil }},
			{"gateways is required", func(o x) { o.Spec.Gateways = nil }},
			{"gateways must be inside", func(o x) { o.Spec.Gateways = []string{"10.0.0.1"} }},
			{"gateways takes IP", func(o x) { o.Spec.Gateways = []string{"x"} }},
			{"one address per family", func(o x) { o.Spec.Gateways = []string{"203.0.113.1", "203.0.113.2"} }},
			{"needs bgpTransitRef", func(o x) { o.Spec.Announce = netv1.AnnounceBGP }},
			{"set sharedServices with purpose", func(o x) { o.Spec.Purpose = netv1.PurposeSharedServices }},
			{"set sharedServices with purpose", func(o x) {
				o.Spec.SharedServices = &netv1.SharedServices{IdentityRange: "203.0.113.128/25"}
			}},
			{"identityRange must be inside", func(o x) { shared(o); o.Spec.SharedServices.IdentityRange = "10.0.0.0/24" }},
			{"identityRange must be a CIDR", func(o x) { shared(o); o.Spec.SharedServices.IdentityRange = "x" }},
			{"reachableCIDRs takes", func(o x) { shared(o); o.Spec.SharedServices.ReachableCIDRs = []string{"x"} }},
			{"prefix must be an IPv6", func(o x) { shared(o); o.Spec.IPv6Delegation.Prefix = "10.0.0.0/8" }},
			{"prefix must be an IPv6", func(o x) { shared(o); o.Spec.IPv6Delegation.Prefix = "2001:db8::/96" }},
			{"subnetPrefixLength", func(o x) { shared(o); o.Spec.IPv6Delegation.SubnetPrefixLength = 70 }},
			{"cidrs must be canonical", func(o x) { o.Spec.CIDRs = []string{"203.0.113.1/24"} }},
			{"excludeIPs takes", func(o x) { o.Spec.ExcludeIPs = []string{"x"} }},
			{"spec.vlanId", func(o x) { o.Spec.VlanID = 4095 }},
			{"spec.purpose", func(o x) { o.Spec.Purpose = "Other" }},
			{"spec.announce", func(o x) { o.Spec.Announce = "OSPF" }},
		}, []bad[x]{
			{"providerNetworkRef is immutable", func(o x) { o.Spec.ProviderNetworkRef.Name = "pn2" }},
			{"providerNetworkRef is immutable", func(o x) { bgp(o); o.Name = "x1"; o.Spec.BGPTransitRef.Name = "x9" }},
			{"vlanId is immutable", func(o x) { o.Spec.VlanID = 11 }},
			{"vlanId is immutable", func(o x) { o.Spec.VlanID = 0 }},
		})
		stored := valid()
		require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(stored), stored))
		require.Equal(t, netv1.NamespacesFromAll, stored.Spec.AllowedNamespaces.From)
	})

	t.Run("ProviderNetwork", func(t *testing.T) {
		valid := func() *netv1.ProviderNetwork {
			return &netv1.ProviderNetwork{ObjectMeta: metav1.ObjectMeta{Name: "pn"}, Spec: netv1.ProviderNetworkSpec{
				DefaultInterface: "eth1", CustomInterfaces: []netv1.CustomInterface{{Interface: "bond0", Nodes: []string{"a"}}},
				VlanInterfaces: []string{"eth1.10"},
			}}
		}
		type p = *netv1.ProviderNetwork
		check(t, c, valid, []bad[p]{
			{"spec.defaultInterface", func(o p) { o.Spec.DefaultInterface = "a/b" }},
			{"spec.defaultInterface", func(o p) { o.Spec.DefaultInterface = strings.Repeat("a", 16) }},
			{"spec.customInterfaces[0].interface", func(o p) { o.Spec.CustomInterfaces[0].Interface = "" }},
			{"spec.customInterfaces[0].nodes", func(o p) { o.Spec.CustomInterfaces[0].Nodes = []string{} }},
			{"spec.vlanInterfaces", func(o p) { o.Spec.VlanInterfaces = []string{"eth1"} }},
		}, []bad[p]{
			{"defaultInterface is immutable", func(o p) { o.Spec.DefaultInterface = "eth2" }},
		})
	})

	t.Run("EgressGateway", func(t *testing.T) {
		valid := func() *netv1.EgressGateway {
			return &netv1.EgressGateway{ObjectMeta: metav1.ObjectMeta{Name: "g1"}, Spec: netv1.EgressGatewaySpec{
				ExternalNetworkRef: netv1.LocalRef{Name: "x1"}, ViaRef: netv1.LocalRef{Name: "x2"},
				Addresses: []string{"203.0.113.20"},
			}}
		}
		type g = *netv1.EgressGateway
		check(t, c, valid, []bad[g]{
			{"spec.addresses", func(o g) { o.Spec.Addresses = []string{} }},
			{"addresses takes IP", func(o g) { o.Spec.Addresses = []string{"x"} }},
			{"spec.portBlockPrefix", func(o g) { o.Spec.PortBlockPrefix = 33 }},
			{"spec.blockedPorts", func(o g) { o.Spec.BlockedPorts = []int32{0} }},
		}, []bad[g]{
			{"externalNetworkRef is immutable", func(o g) { o.Spec.ExternalNetworkRef.Name = "x3" }},
			{"viaRef is immutable", func(o g) { o.Spec.ViaRef.Name = "x3" }},
		})
		stored := valid()
		require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(stored), stored))
		require.Equal(t, []int32{25}, stored.Spec.BlockedPorts)
		require.EqualValues(t, 26, stored.Spec.PortBlockPrefix)
	})

	t.Run("BGPConfiguration", func(t *testing.T) {
		valid := func() *netv1.BGPConfiguration {
			return &netv1.BGPConfiguration{ObjectMeta: metav1.ObjectMeta{Name: "b1"}, Spec: netv1.BGPConfigurationSpec{
				LocalASN: 65000, Peers: []netv1.BGPPeer{{Address: "10.0.0.1", ASN: 4200000000}},
				PasswordRef: &netv1.SecretKeyRef{Namespace: "kube-system", Name: "bgp"},
			}}
		}
		type b = *netv1.BGPConfiguration
		check(t, c, valid, []bad[b]{
			{"spec.localASN", func(o b) { o.Spec.LocalASN = 0 }},
			{"spec.localASN", func(o b) { o.Spec.LocalASN = 1 << 32 }},
			{"spec.peers", func(o b) { o.Spec.Peers = []netv1.BGPPeer{} }},
			{"Duplicate value", func(o b) { o.Spec.Peers = append(o.Spec.Peers, o.Spec.Peers[0]) }},
			{"IPv4 address", func(o b) { o.Spec.Peers[0].Address = "fd00::1" }},
			{"spec.peers[0].asn", func(o b) { o.Spec.Peers[0].ASN = 0 }},
			{"spec.passwordRef.name", func(o b) { o.Spec.PasswordRef.Name = "" }},
			{"spec.bfd.detectMultiplier", func(o b) { o.Spec.BFD = &netv1.BFDTimers{DetectMultiplier: 1} }},
			{"spec.bfd.receiveIntervalMs", func(o b) { o.Spec.BFD = &netv1.BFDTimers{ReceiveIntervalMs: 5} }},
			{"spec.bfd.transmitIntervalMs", func(o b) { o.Spec.BFD = &netv1.BFDTimers{TransmitIntervalMs: 70000} }},
			{"spec.advertiseFilter", func(o b) { o.Spec.AdvertiseFilter = many(65, "10.0.0.0/8") }},
			{"spec.redistributeTables", func(o b) { o.Spec.RedistributeTables = []int64{0} }},
		}, nil)
	})

	t.Run("RoutePolicy", func(t *testing.T) {
		valid := func() *gatewayv1.RoutePolicy {
			p := &gatewayv1.RoutePolicy{ObjectMeta: meta("r1"), Spec: gatewayv1.RoutePolicySpec{
				RateLimit:          &gatewayv1.RateLimit{RequestsPerSecond: 10, Burst: 20},
				AllowedSourceCIDRs: []string{"10.0.0.0/8"},
				DeniedPathRegexes:  []string{"^/admin"},
			}}
			p.Spec.TargetRefs = []gwv1.LocalPolicyTargetReferenceWithSectionName{{}}
			p.Spec.TargetRefs[0].Group, p.Spec.TargetRefs[0].Kind, p.Spec.TargetRefs[0].Name = "gateway.networking.k8s.io", "HTTPRoute", "web"
			return p
		}
		type r = *gatewayv1.RoutePolicy
		check(t, c, valid, []bad[r]{
			{"spec.targetRefs", func(o r) { o.Spec.TargetRefs = []gwv1.LocalPolicyTargetReferenceWithSectionName{} }},
			{"takes HTTPRoutes", func(o r) { o.Spec.TargetRefs[0].Kind = "GRPCRoute" }},
			{"takes HTTPRoutes", func(o r) { o.Spec.TargetRefs[0].Group = "other.io" }},
			{"allowedSourceCIDRs takes", func(o r) { o.Spec.AllowedSourceCIDRs = []string{"x"} }},
			{"spec.deniedPathRegexes", func(o r) { o.Spec.DeniedPathRegexes = []string{strings.Repeat("a", 257)} }},
			{"spec.rateLimit.requestsPerSecond", func(o r) { o.Spec.RateLimit.RequestsPerSecond = 0 }},
			{"spec.rateLimit.burst", func(o r) { o.Spec.RateLimit.Burst = 0 }},
		}, nil)
	})
}
