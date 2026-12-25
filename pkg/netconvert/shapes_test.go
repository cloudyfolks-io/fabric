package netconvert

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
)

type obj = map[string]any

func object(apiVersion, kind, namespace, name string, spec, annotations obj) obj {
	meta := obj{"name": name}
	if namespace != "" {
		meta["namespace"] = namespace
	}
	if annotations != nil {
		meta["annotations"] = annotations
	}
	return obj{"apiVersion": apiVersion, "kind": kind, "metadata": meta, "spec": spec}
}

func engine(kind, name string, spec obj) obj {
	return object("fabric.cloudyfolks.io/v1", kind, "", name, spec, nil)
}

// convert converts testdata with more objects. An object replaces one of its kind and name.
func convert(t *testing.T, opts Options, more ...obj) *Plan {
	t.Helper()
	dump, err := ReadDump("testdata/dump")
	require.NoError(t, err)
	dir := t.TempDir()
	for _, o := range more {
		data, err := json.Marshal(o)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(dir, "more.json"), data, 0o600))
		added, err := ReadDump(dir)
		require.NoError(t, err)
		for key, objects := range added.objects {
			for _, one := range objects {
				kept := dump.objects[key][:0:0]
				for _, have := range dump.objects[key] {
					if have.GetName() != one.GetName() || have.GetNamespace() != one.GetNamespace() {
						kept = append(kept, have)
					}
				}
				dump.objects[key] = append(kept, one)
			}
		}
	}
	opts.ConvertGroups = groups
	p, err := Convert(dump, opts)
	require.NoError(t, err)
	return p
}

func find[T any](t *testing.T, p *Plan, name string) T {
	t.Helper()
	for _, o := range p.Objects {
		if typed, ok := o.(T); ok && o.GetName() == name {
			return typed
		}
	}
	var zero T
	require.Failf(t, "not in the plan", "%T %s", zero, name)
	return zero
}

func blocked(p *Plan, object string) string {
	for _, f := range p.Report.Blocked {
		if f.Object == object {
			return f.Reason
		}
	}
	return ""
}

const (
	tenantA    = "t-aaaaaaaaaa"
	web        = tenantA + "-web"
	mainVpc    = tenantA + "-main"
	switchNote = "fabric.cloudyfolks.io/logical_switch"
	groupNote  = "fabric.cloudyfolks.io/security_groups"
)

func TestEveryNamespaceWithPodsMayUseTheSubnet(t *testing.T) {
	p := convert(t, Options{},
		object("v1", "Pod", "platform", "guest", nil, obj{switchNote: web}),
		object("v1", "Pod", "kube-system", "system", nil, obj{switchNote: web}))
	allowed := find[*netv1.Subnet](t, p, web).Spec.AllowedNamespaces
	require.Equal(t, []string{"kube-system", "platform", tenantA}, allowed.Selector.MatchExpressions[0].Values,
		"the selector also has to permit the namespace of the Subnet")
}

func TestAGroupOfAnotherNamespace(t *testing.T) {
	group := "fabric.cloudyfolks.io/SecurityGroup " + web
	system := object("v1", "Pod", "kube-system", "system", nil, obj{groupNote: web})
	require.Empty(t, blocked(convert(t, Options{}, system), group))
	guest := object("v1", "Pod", "t-bbbbbbbbbb", "guest", nil, obj{groupNote: web})
	require.Contains(t, blocked(convert(t, Options{Overrides: Overrides{Namespaces: map[string]string{"SecurityGroup/" + web: tenantA}}}, guest), group), "t-bbbbbbbbbb")
}

func TestWhatCannotBeExpressedIsBlocked(t *testing.T) {
	subnet := func(extra obj) obj {
		spec := obj{"vpc": mainVpc, "cidrBlock": "10.1.0.0/24", "gateway": "10.1.0.1", "namespaces": []any{tenantA}}
		maps.Copy(spec, extra)
		return engine("Subnet", web, spec)
	}
	snat := func(spec obj) obj {
		spec["ovnEip"], spec["vpc"] = "out-ip", mainVpc
		return engine("OvnSnatRule", "extra", spec)
	}
	for want, c := range map[string]struct {
		object string
		more   obj
	}{
		"spec.acls":        {"Subnet " + web, subnet(obj{"acls": []any{obj{"action": "drop", "match": "ip4", "priority": 1, "direction": "to-lport"}}})},
		"centralized":      {"Subnet " + web, subnet(obj{"gatewayType": "centralized"})},
		"spec.natOutgoing": {"Subnet " + web, subnet(obj{"natOutgoing": true})},
		"spec.policyRoutes": {"Vpc " + mainVpc, engine("Vpc", mainVpc, obj{
			"namespaces":   []any{tenantA},
			"policyRoutes": []any{obj{"priority": 1, "match": "ip4", "action": "drop"}},
		})},
		"no LoadBalancer owns it": {"SwitchLBRule alone", engine("SwitchLBRule", "alone", obj{"vip": "10.1.0.9"})},
		"distributed floating IP": {"OvnFip web-fip", engine("OvnFip", "web-fip", obj{"ovnEip": "web-ip", "vpc": mainVpc, "v4Ip": "10.1.0.20", "type": "distributed"})},
		"part of a subnet":        {"OvnEip out-ip snat", snat(obj{"v4IpCidr": "10.1.0.7/32"})},
		"one workload":            {"OvnEip out-ip snat", snat(obj{"ipName": "web-1"})},
		"spec.password":           {"BgpConf bgp", engine("BgpConf", "bgp", obj{"localASN": 64512, "password": "x"})},
		"session affinity": {"LoadBalancer public", engine("LoadBalancer", "public", obj{
			"vpc": mainVpc, "namespace": tenantA,
			"frontend": obj{"ovnEip": "lb-ip"}, "selector": []any{"app:web"}, "sessionAffinity": "Cookie",
		})},
		"spec.endpoints": {"LoadBalancer public", engine("LoadBalancer", "public", obj{
			"vpc": mainVpc, "namespace": tenantA,
			"frontend": obj{"ovnEip": "lb-ip"}, "endpoints": []any{"10.1.0.9"},
		})},
	} {
		p := convert(t, Options{}, c.more)
		require.Contains(t, blocked(p, "fabric.cloudyfolks.io/"+c.object), want, c.object)
	}
}

func TestSNATOfASubnetNamesIt(t *testing.T) {
	var rules []obj
	for _, name := range []string{"out-0", "out-1", "out-2"} {
		rules = append(rules, engine("OvnSnatRule", name, obj{"ovnEip": "out-ip", "vpc": mainVpc, "vpcSubnet": web}))
	}
	p := convert(t, Options{}, rules...)
	require.Equal(t, []netv1.LocalRef{{Name: web}}, find[*netv1.InternetGateway](t, p, "out-ip").Spec.SubnetRefs)
	require.Equal(t, []string{"10.1.0.0/24", "100.69.0.0/24"}, find[*netv1.Network](t, p, mainVpc).Spec.CIDRs)
}

func TestIPPool(t *testing.T) {
	p := convert(t, Options{}, engine("IPPool", "pool", obj{"subnet": web, "ips": []any{"10.1.0.30..10.1.0.40"}}))
	pool := find[*netv1.IPPool](t, p, "pool")
	require.Equal(t, tenantA, pool.Namespace)
	require.Equal(t, web, pool.Spec.SubnetRef.Name)
}

func TestDefaultExternalNetwork(t *testing.T) {
	p := convert(t, Options{Overrides: Overrides{DefaultExternalNetwork: "public"}})
	require.True(t, find[*netv1.ExternalNetwork](t, p, "public").Spec.Default)
}

func TestTheMappingNamesTheNamespaceOfAProject(t *testing.T) {
	file := filepath.Join(t.TempDir(), "mapping.yaml")
	require.NoError(t, os.WriteFile(file, []byte("tenant: x\nprojects:\n- namespace: t-bbbbbbbbbb\n  externalID: p-1\n  adoptVMs: true\n"), 0o600))
	mapping, _, err := ReadMapping(file, "")
	require.NoError(t, err)
	eip := engine("OvnEip", "hold-ip", obj{"externalSubnet": "public", "v4Ip": "203.0.113.23", "type": "nat"})
	eip["metadata"].(obj)["labels"] = obj{"bedrock.cloudyfolks.com/project-id": "p-1"}
	p := convert(t, Options{Mapping: mapping}, eip)
	require.Equal(t, "t-bbbbbbbbbb", find[*netv1.ElasticIP](t, p, "hold-ip").Namespace)

	_, _, err = ReadMapping("", file)
	require.ErrorContains(t, err, "unknown field", "a mistyped override is an error")
}

func TestRunbook(t *testing.T) {
	text := Runbook(Report{Converted: map[string]int{"Network": 2}, Blocked: []Finding{{Object: "a b", Reason: "c"}}})
	require.Contains(t, text, "- Network: 2")
	require.Contains(t, text, "- a b: c")
	order := []string{"Stop the old fabric-controller", `dry-run: "true"`, "netconvert apply", "Start the new fabric-controller", "netconvert cleanup -confirm"}
	for i := 1; i < len(order); i++ {
		require.Less(t, strings.Index(text, order[i-1]), strings.Index(text, order[i]), order[i])
		require.Contains(t, text, order[i])
	}
}

// Cleanup removes these kinds, or a controller would not keep what they state.
func TestNothingIsLeftOutInSilence(t *testing.T) {
	p := convert(t, Options{},
		engine("Vip", "reserved", obj{"subnet": web, "v4ip": "10.1.0.50"}),
		engine("Vip", "internal", obj{"subnet": tenantA + "-main-lb", "v4ip": "100.69.0.10", "type": "switch_lb_vip"}),
		engine("OvnDnatRule", "ssh", obj{"ovnEip": "web-ip"}),
		engine("DNSZone", "internal-zone", obj{"zone": "example.test"}),
		engine("OvnFip", "lost", obj{"ovnEip": "not-there", "vpc": mainVpc, "v4Ip": "10.1.0.21"}))
	require.Equal(t, "10.1.0.50", find[*netv1.PrivateIP](t, p, "reserved").Spec.Address)
	require.Empty(t, blocked(p, "fabric.cloudyfolks.io/Vip internal"), "a converted balancer holds its address")
	require.NotEmpty(t, blocked(p, "fabric.cloudyfolks.io/OvnDnatRule ssh"))
	require.NotEmpty(t, blocked(p, "fabric.cloudyfolks.io/DNSZone internal-zone"))
	require.NotEmpty(t, blocked(p, "fabric.cloudyfolks.io/OvnFip lost"))
	require.Empty(t, blocked(p, "fabric.cloudyfolks.io/OvnFip web-fip"))
}

// spec.cidrs is never narrowed again, and a wide range overlaps every peer.
func TestAGatewayDoesNotWidenItsNetwork(t *testing.T) {
	p := convert(t, Options{})
	require.Equal(t, []string{"10.1.0.0/24", "100.69.0.0/24"}, find[*netv1.Network](t, p, mainVpc).Spec.CIDRs)
	require.Empty(t, find[*netv1.InternetGateway](t, p, "out-ip").Spec.SubnetRefs)
	require.Contains(t, p.Report.Skipped, Finding{
		Object: "fabric.cloudyfolks.io/Vpc " + mainVpc,
		Reason: "SNAT translates 10.0.0.0/8, which is not inside a range of a Subnet; the Network does not get it",
	})
}

func TestAPeeringStatesTheRoutesThatTheRouterHas(t *testing.T) {
	more := func(vpc, cidr, gateway string) obj {
		return engine("Subnet", vpc+"-more", obj{"vpc": vpc, "cidrBlock": cidr, "gateway": gateway, "namespaces": []any{"platform"}})
	}
	for name, c := range map[string]struct {
		more    obj
		finding string
	}{
		"the side of the object": {more("green", "10.41.0.0/24", "10.41.0.1"), "fabric.cloudyfolks.io/Vpc blue peering green"},
		"the other side":         {more("blue", "10.40.0.0/24", "10.40.0.1"), "fabric.cloudyfolks.io/Vpc green peering blue"},
	} {
		p := convert(t, Options{}, c.more)
		require.Contains(t, blocked(p, c.finding), "would import", name)
		var routes [][]string
		for _, o := range p.Objects {
			if peering, ok := o.(*netv1.NetworkPeering); ok && peering.Spec.NetworkRef.Name == "blue" && peering.Spec.PeerRef.Name == "green" {
				routes = append(routes, peering.Status.Routes)
			}
		}
		require.Equal(t, [][]string{{"10.31.0.0/24"}}, routes, name)
	}
}

// Isolated drops the traffic inside the Subnet, which private allows.
func TestAPrivateSubnetIsBlocked(t *testing.T) {
	p := convert(t, Options{}, engine("Subnet", web, obj{
		"vpc": mainVpc, "cidrBlock": "10.1.0.0/24", "gateway": "10.1.0.1",
		"namespaces": []any{tenantA}, "private": true, "allowSubnets": []any{"10.2.0.0/24"},
	}))
	require.Contains(t, blocked(p, "fabric.cloudyfolks.io/Subnet "+web), "private")
	require.NotContains(t, names(t, p), "Subnet "+tenantA+"/"+web)
}

// A public pool that BGP announces needs no VLAN.
func TestAPublicPoolWithoutAVlan(t *testing.T) {
	p := convert(t, Options{},
		engine("Subnet", "overlay", obj{"vpc": "ovn-cluster", "cidrBlock": "198.18.0.0/24", "gateway": "198.18.0.1"}),
		engine("OvnEip", "overlay-ip", obj{"externalSubnet": "overlay", "v4Ip": "198.18.0.5", "type": "nat"}))
	pool := find[*netv1.ExternalNetwork](t, p, "overlay")
	require.Nil(t, pool.Spec.ProviderNetworkRef)
	require.Equal(t, netv1.AnnounceBGP, pool.Spec.Announce)
	require.NotNil(t, pool.Spec.BGPTransitRef)
	require.Equal(t, netv1.PurposeAddresses, pool.Spec.Purpose)
}

// Cleanup frees every old address, so one that no network takes over is not passed by.
func TestAnAddressOfNoExternalNetworkIsBlocked(t *testing.T) {
	p := convert(t, Options{}, engine("OvnEip", "lost-ip", obj{"externalSubnet": "nowhere", "v4Ip": "198.18.1.5", "type": "nat"}))
	require.Contains(t, blocked(p, "fabric.cloudyfolks.io/OvnEip lost-ip"), "nowhere")
}
