package netconvert

import (
	"testing"

	"github.com/stretchr/testify/require"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

const (
	donorUID = "11111111-2222-3333-4444-555555555555"
	donorEIP = "lb-" + donorUID
	donorIP  = "203.0.113.42"
)

func poolService(name, uid, ip string, port int) obj {
	pool := "services-plane"
	if ip == donorIP {
		pool = "public"
	}
	svc := object("v1", "Service", tenantA, name, obj{
		"type": "LoadBalancer", "loadBalancerClass": util.LoadBalancerClass,
		"ports": []obj{{"port": port}},
	}, obj{util.RouterLBRuleVipsAnnotation: ip, util.LoadBalancerPoolAnnotation: pool})
	svc["metadata"].(obj)["uid"] = uid
	svc["metadata"].(obj)["generation"] = 3
	svc["status"] = obj{
		"loadBalancer": obj{"ingress": []obj{{"ip": ip}}},
		"conditions": []obj{{
			"type": "fabric.cloudyfolks.io/LoadBalancerReady", "status": "True", "reason": "Allocated",
			"message": "assigned " + ip + " from pool " + pool, "observedGeneration": 3,
		}},
	}
	return svc
}

func poolEIP(subnet, ip string) obj {
	eip := engine("OvnEip", donorEIP, obj{"externalSubnet": subnet, "v4Ip": ip, "type": "nat"})
	eip["metadata"].(obj)["labels"] = obj{util.LoadBalancerServiceLabel: tenantA + ".web"}
	eip["status"] = obj{"ready": true, "v4Ip": ip}
	return eip
}

func TestLegacyServiceEIPKeepsAnAssignedAddress(t *testing.T) {
	for subnet, ip := range map[string]string{"public": donorIP, "services": "10.240.1.56"} {
		t.Run(subnet, func(t *testing.T) {
			svc := poolService("web", donorUID, ip, 80)
			// A stale mirror does not authorize or change a claim.
			svc["metadata"].(obj)["annotations"].(obj)[util.RouterLBRuleVipsAnnotation] = "203.0.113.99"
			p := convert(t, Options{}, poolEIP(subnet, ip), svc)
			require.Empty(t, blocked(p, ref("OvnEip", donorEIP)))
			require.Contains(t, p.Report.Skipped, Finding{Object: ref("OvnEip", donorEIP), Reason: "Service " + tenantA + "/web keeps " + ip})
			require.NotContains(t, names(t, p), "ElasticIP "+tenantA+"/"+donorEIP)
		})
	}
}

func TestLegacyServiceEIPRequiresBothFamilies(t *testing.T) {
	const v6 = "2001:db8::42"
	subnet := engine("Subnet", "public", obj{
		"vpc": "ovn-cluster", "vlan": "public-vlan", "cidrBlock": "203.0.113.0/24,2001:db8::/64",
		"gateway": "203.0.113.1,2001:db8::1", "protocol": "Dual",
	})
	eip := poolEIP("public", donorIP)
	eip["spec"].(obj)["v6Ip"], eip["status"].(obj)["v6Ip"] = v6, v6
	svc := poolService("web", donorUID, donorIP, 80)
	delete(svc["spec"].(obj), "loadBalancerClass")
	status := svc["status"].(obj)
	status["conditions"].([]obj)[0]["message"] = "assigned " + donorIP + "," + v6 + " from pool public"
	status["loadBalancer"].(obj)["ingress"] = []obj{{"ip": donorIP}, {"ip": "2001:0db8::42"}}
	p := convert(t, Options{}, subnet, eip, svc)
	require.Empty(t, blocked(p, ref("OvnEip", donorEIP)))
	require.Contains(t, p.Report.Skipped, Finding{Object: "core/Service " + tenantA + "/web", Reason: "keep --default-load-balancer-class enabled to retain its Fabric address"})

	for _, remaining := range []string{donorIP, v6} {
		status["loadBalancer"].(obj)["ingress"] = []obj{{"ip": remaining}}
		p = convert(t, Options{}, subnet, eip, svc)
		require.Contains(t, blocked(p, ref("OvnEip", donorEIP)), v6)
	}
}

func TestLegacyServiceEIPRequiresAnExactAssignment(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(svc, eip, ready obj)
	}{
		{"announcement failed after allocation", func(_, _, ready obj) {
			ready["status"], ready["reason"], ready["message"] = "False", "DynamicRoutingNotReady", "dynamic routing is disabled"
		}},
		{"annotation and ingress only", func(svc, _, _ obj) { delete(svc["status"].(obj), "conditions") }},
		{"wrong reason", func(_, _, ready obj) { ready["reason"] = "AllocationFailed" }},
		{"ports edited after allocation", func(_, _, ready obj) { ready["observedGeneration"] = 2 }},
		{"event", func(_, _, ready obj) { ready["message"] = "assigned ip " + donorIP + " from pool public" }},
		{"different assignment", func(_, _, ready obj) { ready["message"] = "assigned 203.0.113.43 from pool public" }},
		{"invalid pool", func(_, _, ready obj) { ready["message"] = "assigned " + donorIP + " from pool bad name" }},
		{"superseded Ready", func(svc, _, ready obj) {
			svc["status"].(obj)["conditions"] = []obj{ready, {"type": "fabric.cloudyfolks.io/LoadBalancerAllocated", "status": "False"}}
		}},
		{"wrong ingress", func(svc, _, _ obj) {
			svc["status"].(obj)["loadBalancer"] = obj{"ingress": []obj{{"ip": "203.0.113.43"}}}
		}},
		{"recreated Service", func(svc, _, _ obj) { svc["metadata"].(obj)["uid"] = "replacement" }},
		{"missing UID", func(svc, _, _ obj) { delete(svc["metadata"].(obj), "uid") }},
		{"missing label", func(_, eip, _ obj) { delete(eip["metadata"].(obj), "labels") }},
		{"transferred label", func(_, eip, _ obj) { eip["metadata"].(obj)["labels"] = obj{util.LoadBalancerServiceLabel: "other.web"} }},
		{"foreign class", func(svc, _, _ obj) { svc["spec"].(obj)["loadBalancerClass"] = "example.org/other" }},
		{"changed type", func(svc, _, _ obj) { svc["spec"].(obj)["type"] = "ClusterIP" }},
		{"no EIP status", func(_, eip, _ obj) { delete(eip, "status") }},
		{"EIP differs", func(_, eip, _ obj) { eip["status"].(obj)["v4Ip"] = "203.0.113.43" }},
		{"old translation", func(_, eip, _ obj) { eip["status"].(obj)["nat"] = "fip" }},
		{"wrong network", func(_, eip, _ obj) { eip["spec"].(obj)["externalSubnet"] = "services" }},
		{"no network", func(_, eip, _ obj) { eip["spec"].(obj)["externalSubnet"] = "missing" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, eip := poolService("web", donorUID, donorIP, 80), poolEIP("public", donorIP)
			tc.edit(svc, eip, svc["status"].(obj)["conditions"].([]obj)[0])
			opts := Options{Overrides: Overrides{Namespaces: map[string]string{"OvnEip/" + donorEIP: tenantA}}}
			p := convert(t, opts, eip, svc)
			require.NotEmpty(t, blocked(p, ref("OvnEip", donorEIP)))
			require.NotContains(t, names(t, p), "ElasticIP "+tenantA+"/"+donorEIP)
		})
	}
	p := convert(t, Options{}, poolEIP("services", "10.240.1.56"))
	require.Contains(t, blocked(p, ref("OvnEip", donorEIP)), "Service")
}

func TestLegacyServiceEIPChecksEverySharedFrontend(t *testing.T) {
	const ip = "10.240.1.56"
	eip := poolEIP("services", ip)
	service := func(name, uid string, port int) obj {
		svc := poolService(name, uid, ip, port)
		svc["metadata"].(obj)["annotations"].(obj)[util.LoadBalancerSharedIPAnnotation] = "shared"
		return svc
	}
	donor := service("web", donorUID, 80)
	second := service("metrics", "second", 8080)
	third := service("dns", "third", 80)
	third["spec"].(obj)["ports"] = []obj{{"protocol": "UDP", "port": 80}}
	claim := ref("OvnEip", donorEIP)
	p := convert(t, Options{}, eip, donor, second, third)
	require.Empty(t, blocked(p, claim))

	third["spec"].(obj)["ports"] = []obj{{"protocol": "TCP", "port": 8080}}
	p = convert(t, Options{}, eip, donor, second, third)
	require.Contains(t, blocked(p, claim), "TCP port 8080")

	failed := service("metrics", "second", 8080)
	failed["status"].(obj)["conditions"].([]obj)[0]["status"] = "False"
	p = convert(t, Options{}, eip, donor, failed)
	require.Contains(t, blocked(p, claim), "metrics needs matching ingress")

	delete(second["metadata"].(obj), "annotations")
	p = convert(t, Options{}, eip, donor, second)
	require.Contains(t, blocked(p, claim), "cannot share")

	// On deletion of the donor the old controller could transfer the
	// label to a borrower without changing the UID in the EIP name.
	eip["metadata"].(obj)["labels"] = obj{util.LoadBalancerServiceLabel: tenantA + ".metrics"}
	p = convert(t, Options{}, eip, service("metrics", "second", 8080))
	require.Contains(t, blocked(p, claim), "lb-<UID>")
}

func TestLegacyServiceEIPChecksBorrowersAfterIngressLoss(t *testing.T) {
	eip := poolEIP("public", donorIP)
	donor := poolService("web", donorUID, donorIP, 80)
	donor["metadata"].(obj)["annotations"].(obj)[util.LoadBalancerSharedIPAnnotation] = "shared"
	claim := ref("OvnEip", donorEIP)
	for _, tc := range []struct {
		name string
		edit func(svc obj)
	}{
		{"failed pool selection and replaced ingress", func(svc obj) {
			status := svc["status"].(obj)
			status["loadBalancer"] = obj{"ingress": []obj{{"ip": "203.0.113.43"}}}
			ready := status["conditions"].([]obj)[0]
			ready["status"], ready["reason"], ready["message"] = "False", "PoolSelectionFailed", "no matching pool"
		}},
		{"missing status and sharing key", func(svc obj) {
			delete(svc, "status")
			delete(svc["metadata"].(obj)["annotations"].(obj), util.LoadBalancerSharedIPAnnotation)
		}},
		{"default class and multiple VIPs", func(svc obj) {
			delete(svc["spec"].(obj), "loadBalancerClass")
			delete(svc["status"].(obj), "loadBalancer")
			svc["metadata"].(obj)["annotations"].(obj)[util.RouterLBRuleVipsAnnotation] = "2001:db8::42, " + donorIP + " "
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := poolService("metrics", "second", donorIP, 8080)
			svc["metadata"].(obj)["annotations"].(obj)[util.LoadBalancerSharedIPAnnotation] = "shared"
			tc.edit(svc)
			p := convert(t, Options{}, eip, donor, svc)
			require.Contains(t, blocked(p, claim), tenantA+"/metrics")
			require.Contains(t, blocked(p, claim), "without matching ingress")
			require.NotContains(t, names(t, p), "ElasticIP "+tenantA+"/"+donorEIP)
		})
	}

	// A headless rule Service can use the same annotation without borrowing
	// an EIP. An unrelated native Service can reuse the key on another subnet.
	rule := object("v1", "Service", tenantA, "rule", obj{"type": "ClusterIP", "clusterIP": "None"}, obj{util.RouterLBRuleVipsAnnotation: donorIP})
	other := poolService("other", "third", "10.240.1.56", 80)
	other["metadata"].(obj)["annotations"].(obj)[util.LoadBalancerSharedIPAnnotation] = "shared"
	p := convert(t, Options{}, eip, donor, rule, other)
	require.Empty(t, blocked(p, claim))
}

func TestLegacyServiceEIPChecksFormerBorrowersAfterTypeChange(t *testing.T) {
	eip := poolEIP("public", donorIP)
	donor := poolService("web", donorUID, donorIP, 80)
	donor["metadata"].(obj)["annotations"].(obj)[util.LoadBalancerSharedIPAnnotation] = "shared"
	claim := ref("OvnEip", donorEIP)
	for _, key := range []string{util.RouterLBRuleVipsAnnotation, util.SwitchLBRuleVipsAnnotation} {
		t.Run(key, func(t *testing.T) {
			// Switching to ClusterIP clears the class and ingress. The old
			// endpoint worker could still publish this Service on the EIP.
			svc := poolService("metrics", "second", donorIP, 8080)
			svc["spec"] = obj{"type": "ClusterIP", "clusterIP": "10.96.0.17", "ports": []obj{{"port": 8080}}}
			svc["metadata"].(obj)["annotations"] = obj{key: donorIP}
			delete(svc, "status")
			p := convert(t, Options{}, eip, donor, svc)
			require.Contains(t, blocked(p, claim), tenantA+"/metrics")
			require.Contains(t, blocked(p, claim), key+" without matching ingress")

			svc["spec"].(obj)["clusterIP"] = "None"
			p = convert(t, Options{}, eip, donor, svc)
			require.Empty(t, blocked(p, claim))
		})
	}

	// With the Fabric class still set, only the router annotation applied.
	svc := poolService("other", "third", "10.240.1.56", 80)
	svc["metadata"].(obj)["annotations"].(obj)[util.SwitchLBRuleVipsAnnotation] = donorIP
	p := convert(t, Options{}, eip, donor, svc)
	require.Empty(t, blocked(p, claim))
}

func TestServiceEIPCannotDropATranslation(t *testing.T) {
	// Reproduce a misplaced label on web-ip with the original web-fip.
	// Even accepting the EIP finding cannot silently accept loss of the FIP.
	eip := poolEIP("public", "203.0.113.20")
	eip["metadata"] = obj{"name": "web-ip", "labels": obj{util.LoadBalancerServiceLabel: "ns.web"}}
	p := convert(t, Options{Overrides: Overrides{Accept: []string{ref("OvnEip", "web-ip")}}}, eip)
	require.Contains(t, blocked(p, ref("OvnFip", "web-fip")), "web-ip")
	require.NotContains(t, names(t, p), "ElasticIP "+tenantA+"/web-ip")

	// A valid Service assignment also cannot take over any of these rows.
	svc := poolService("web", donorUID, donorIP, 80)
	fip := engine("OvnFip", "extra", obj{"ovnEip": donorEIP, "vpc": mainVpc, "v4Ip": "10.1.0.15"})
	snat := engine("OvnSnatRule", "extra", obj{"ovnEip": donorEIP, "vpc": mainVpc, "v4IpCidr": "10.0.0.0/8"})
	lb := engine("LoadBalancer", "extra", obj{"vpc": mainVpc, "frontend": obj{"ovnEip": donorEIP}, "selector": []string{"app:web"}})
	child := engine("RouterLBRule", "extra", obj{"ovnEip": donorEIP})
	child["metadata"].(obj)["ownerReferences"] = []obj{{"kind": "LoadBalancer", "name": "public"}}
	p = convert(t, Options{}, poolEIP("public", donorIP), svc, fip, snat, lb, child)
	require.Empty(t, blocked(p, ref("OvnEip", donorEIP)))
	require.Contains(t, blocked(p, ref("OvnFip", "extra")), donorEIP)
	require.Contains(t, blocked(p, ref("OvnEip", donorEIP)+" snat"), "Service")
	require.Contains(t, blocked(p, ref("LoadBalancer", "extra")), "not converted")
	require.Contains(t, blocked(p, ref("RouterLBRule", "extra")), "Service")
	require.NotContains(t, names(t, p), "InternetGateway "+tenantA+"/"+donorEIP)
	require.NotContains(t, names(t, p), "LoadBalancer "+tenantA+"/extra")

	// SharedServices SNAT takes a separate path that seeds Network identities.
	const ip = "10.241.0.19"
	p = convert(t, Options{}, poolEIP("services", ip), poolService("web", donorUID, ip, 80), snat)
	require.Contains(t, blocked(p, ref("OvnEip", donorEIP)+" snat"), "Service")
	require.Equal(t, "10.241.0.10", find[*netv1.Network](t, p, mainVpc).Status.SharedServices[0].Identity)
}
