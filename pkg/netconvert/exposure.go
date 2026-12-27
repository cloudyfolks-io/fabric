package netconvert

import (
	"maps"
	"net/netip"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/feature/secgroup"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/networkpeering"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

type groupConverter func([]secgroup.LegacyGroup) (map[string]netv1.SecurityGroupSpec, []secgroup.LegacyProblem, error)

func (c *converter) securityGroups(convert groupConverter) error {
	records, err := decode[fabricv1.SecurityGroup](c.dump, fabricv1.SchemeGroupVersion.Group, "SecurityGroup")
	if err != nil || len(records) == 0 {
		return err
	}
	groups := make([]secgroup.LegacyGroup, len(records))
	for i, record := range records {
		groups[i] = secgroup.LegacyGroup{Name: record.Name, Spec: record.Spec}
	}
	specs, problems, err := convert(groups)
	if err != nil {
		return err
	}
	for _, problem := range problems {
		c.block(ref("SecurityGroup", problem.Group), "%s", problem.Message)
	}

	namespaces := map[string]string{}
	c.groupNamespaces = namespaces
	for i := range records {
		record := &records[i]
		if ns, ok := c.namespaceOf("SecurityGroup", record, nil, c.usage.groups[record.Name]); ok {
			namespaces[record.Name] = ns
		}
	}
	for i := range records {
		record := &records[i]
		object := ref("SecurityGroup", record.Name)
		spec, ok := specs[record.Name]
		if !ok || !c.named(object, record.Name) {
			continue
		}
		namespace := namespaces[record.Name]
		if namespace == "" {
			c.block(object, "no namespace: name one in the overrides")
			continue
		}
		for _, peer := range peersOf(spec) {
			if peer.SecurityGroupRef != nil && namespaces[peer.SecurityGroupRef.Name] != namespace {
				c.block(object, "a rule names the group %s of another namespace", peer.SecurityGroupRef.Name)
			}
		}
		out := &netv1.SecurityGroup{ObjectMeta: publicMeta(namespace, record.Name, record), Spec: spec}
		adopts(&out.ObjectMeta, record.Name)
		out.Status.OVNName = record.Name
		c.emit("SecurityGroup", out)
	}
	return nil
}

func peersOf(spec netv1.SecurityGroupSpec) []netv1.Peer {
	var out []netv1.Peer
	for _, rule := range spec.Ingress {
		out = append(out, rule.From)
	}
	for _, rule := range spec.Egress {
		out = append(out, rule.To)
	}
	return out
}

func (c *converter) fips() (map[string][]oldFip, error) {
	fips, err := decode[oldFip](c.dump, fabricv1.SchemeGroupVersion.Group, "OvnFip")
	if err != nil {
		return nil, err
	}
	records, err := decode[oldVip](c.dump, fabricv1.SchemeGroupVersion.Group, "Vip")
	if err != nil {
		return nil, err
	}
	vips := make(map[string]oldVip, len(records))
	for _, vip := range records {
		vips[vip.Name] = vip
	}
	out := map[string][]oldFip{}
	for _, fip := range fips {
		spec := &fip.Spec
		// When ipName was set the engine took both the address and the
		// router from that record, even if explicit fields were present.
		if name := spec.IPName; name != "" {
			var subnet string
			spec.Vpc, spec.V4Ip, spec.V6Ip = "", "", ""
			if spec.IPType == util.Vip {
				vip := vips[name]
				subnet, spec.V4Ip, spec.V6Ip = vip.Spec.Subnet, vip.Status.V4ip, vip.Status.V6ip
			} else if ip := c.ips[name]; ip != nil {
				subnet, spec.V4Ip, spec.V6Ip = ip.Spec.Subnet, ip.Spec.V4IPAddress, ip.Spec.V6IPAddress
			}
			if record := c.subnets[subnet]; record != nil {
				spec.Vpc = record.Spec.Vpc
			}
		} else if fip.Status.V4Eip != "" && fip.Status.Vpc != "" && fip.Status.V4Ip != "" {
			if spec.Vpc == "" {
				spec.Vpc = fip.Status.Vpc
			}
			if spec.V4Ip == "" {
				spec.V4Ip = fip.Status.V4Ip
			}
		}
		out[fip.Spec.OvnEip] = append(out[fip.Spec.OvnEip], fip)
	}
	return out, nil
}

func (c *converter) balancers() ([]oldBalancer, error) {
	out, err := decode[oldBalancer](c.dump, fabricv1.SchemeGroupVersion.Group, "LoadBalancer")
	for i := range out {
		out[i].Spec.Vip = out[i].Spec.Frontend.Vip
		out[i].Spec.OvnEip = out[i].Spec.Frontend.OvnEip
	}
	return out, err
}

// publicEip says whether an OvnEip is an address of a tenant: one to NAT or to balance.
func (c *converter) publicEip(eip *oldEip) bool {
	external := c.external[eip.Spec.ExternalSubnet]
	return eip.Spec.Type == util.OvnEipTypeNAT && external != nil && external.Spec.Purpose == netv1.PurposeAddresses
}

// A seeded status is an existing IPAM claim. Never seed the requested IPv4
// address if the engine recorded a different one.
func (eip *oldEip) validIPv4() bool {
	ip, err := netip.ParseAddr(eip.Spec.V4Ip)
	return err == nil && ip.Is4() && (eip.Status.V4Ip == "" || eip.Status.V4Ip == eip.Spec.V4Ip)
}

func (c *converter) elasticIPs() error {
	fips, err := c.fips()
	if err != nil {
		return err
	}
	rules, err := c.snatRules()
	if err != nil {
		return err
	}
	balancers, err := c.balancers()
	if err != nil {
		return err
	}
	services, err := decode[corev1.Service](c.dump, "", "Service")
	if err != nil {
		return err
	}
	donors := map[string]*corev1.Service{}
	for i := range services {
		if uid := services[i].UID; uid != "" {
			donors["lb-"+string(uid)] = &services[i]
		}
	}
	for _, name := range slices.Sorted(maps.Keys(c.eips)) {
		eip := c.eips[name]
		object := ref("OvnEip", name)
		if eip.Spec.Type == util.OvnEipTypeLSP {
			c.block(object, "the legacy lsp switch port has no replacement in the network API")
			continue
		}
		// Check both signs of ownership, also on SharedServices networks.
		// A lost label must not turn a Service address into an ElasticIP.
		if donor := donors[name]; donor != nil || eip.hasServiceLabel() {
			c.checkServiceEIP(eip, donor, services)
			continue
		}
		if !c.publicEip(eip) {
			// Cleanup would free an address that nothing else takes over.
			external := c.external[eip.Spec.ExternalSubnet]
			if eip.Spec.Type == util.OvnEipTypeNAT && (external == nil || external.Spec.Purpose == netv1.PurposeTransit) {
				c.block(object, "no ExternalNetwork for addresses holds it: its Subnet %s is not converted as one", eip.Spec.ExternalSubnet)
			}
			continue
		}
		if !eip.validIPv4() {
			c.block(object, "the OvnEip IPv4 address is missing or disagrees with its status")
			continue
		}
		users := map[string]bool{}
		use := func(vpc string) {
			if network := c.networks[vpc]; network != nil {
				users[network.Namespace] = true
			}
		}
		for _, fip := range fips[name] {
			use(fip.Spec.Vpc)
		}
		for _, rule := range rules {
			if rule.Spec.OvnEip == name {
				use(rule.Spec.Vpc)
			}
		}
		for _, balancer := range balancers {
			if balancer.Spec.OvnEip == name {
				use(balancer.Spec.Vpc)
			}
		}
		namespace, ok := c.namespaceOf("OvnEip", eip, nil, users)
		if !ok {
			c.block(object, "no namespace for this address: name one in the overrides, or accept that it only stays excluded")
			// Nobody else may get it.
			external := c.external[eip.Spec.ExternalSubnet]
			if !slices.Contains(external.Spec.ExcludeIPs, eip.Spec.V4Ip) {
				external.Spec.ExcludeIPs = append(external.Spec.ExcludeIPs, eip.Spec.V4Ip)
			}
			continue
		}
		if !c.named(object, name) {
			continue
		}
		external := c.external[eip.Spec.ExternalSubnet]
		spec := netv1.ElasticIPSpec{ExternalNetworkRef: &netv1.LocalRef{Name: external.Name}, Address: eip.Spec.V4Ip}
		out := &netv1.ElasticIP{ObjectMeta: publicMeta(namespace, name, eip), Spec: spec}
		// The seeded address is already in use before the first live sync.
		// Keep it claimed through dry run, including for gateways and balancers.
		out.Finalizers = []string{netv1.Finalizer}
		out.Status.Addresses = []string{eip.Spec.V4Ip}
		out.Status.ExternalNetwork = external.Name
		switch len(fips[name]) {
		case 0:
		case 1:
			fip := fips[name][0]
			if target := c.target(fip, namespace); target != nil {
				out.Spec.Target = target
				out.Status.LegacyFIP = &netv1.LegacyFIP{Router: fip.Spec.Vpc, ExternalIP: eip.Spec.V4Ip, LogicalIP: fip.Spec.V4Ip}
			}
		default:
			c.block(object, "two floating IPs use it")
		}
		c.elastic[name] = out
		c.emit("ElasticIP", out)
	}
	for _, name := range slices.Sorted(maps.Keys(fips)) {
		// Only an emitted ElasticIP can take over the translation. A
		// Service can hold an address on the same network without one.
		if c.elastic[name] == nil {
			for _, fip := range fips[name] {
				c.block(ref("OvnFip", fip.Name), "its OvnEip %s is not converted into an ElasticIP", name)
			}
		}
	}
	return nil
}

// target is the workload of a floating IP, as the address it has in its Subnet.
func (c *converter) target(fip oldFip, namespace string) *netv1.WorkloadRef {
	object := ref("OvnFip", fip.Name)
	if fip.Spec.Type == fabricv1.GWDistributedType {
		c.block(object, "a distributed floating IP cannot be expressed")
		return nil
	}
	eip, status := c.eips[fip.Spec.OvnEip], fip.Status
	address, err := netip.ParseAddr(fip.Spec.V4Ip)
	if err != nil || !address.Is4() || fip.Spec.Vpc == "" {
		c.block(object, "the floating IP has no resolved IPv4 address and router")
		return nil
	}
	if status.Ready && (status.Vpc == "" || status.V4Ip == "" || status.V4Eip == "") ||
		status.Vpc != "" && status.Vpc != fip.Spec.Vpc || status.V4Ip != "" && status.V4Ip != fip.Spec.V4Ip ||
		status.V4Eip != "" && status.V4Eip != eip.Spec.V4Ip {
		c.block(object, "the floating IP status is incomplete or disagrees with its router or addresses")
		return nil
	}
	if (fip.Spec.V6Ip != "" || status.V6Ip != "") && (eip.Spec.V6Ip != "" || eip.Status.V6Ip != "" || status.V6Eip != "") {
		c.block(object, "a floating IPv6 address cannot be expressed")
		return nil
	}
	record, ok := c.subnetOf(fip.Spec.Vpc, address)
	if !ok || c.subnetObjectsBy[record.Name] == nil {
		c.block(object, "no converted Subnet of its Vpc holds its address")
		return nil
	}
	subnet := c.subnetObjectsBy[record.Name]
	if subnet.Namespace != namespace {
		c.block(object, "its address is in the namespace %s and the public address in %s", subnet.Namespace, namespace)
		return nil
	}
	subnetRef := &netv1.LocalRef{Name: subnet.Name}
	// Without dynamic routing the engine gives the NAT of a floating IP that names an IP
	// record the port and the MAC of that record. Only a workload as the target has them.
	// A VIP has no MAC, so its NAT is not distributed either way.
	if fip.Spec.IPName != "" && fip.Spec.IPType != util.Vip {
		ip := c.ips[fip.Spec.IPName]
		if ip == nil || ip.Spec.Subnet != record.Name || ip.Spec.Namespace != namespace {
			c.block(object, "the IP record %s must belong to namespace %s on Subnet %s", fip.Spec.IPName, namespace, record.Name)
			return nil
		}
		if vpc := c.vpcs[fip.Spec.Vpc]; vpc != nil && vpc.Spec.DynamicRouting.IsEnabled() {
			return &netv1.WorkloadRef{Kind: netv1.WorkloadAddress, SubnetRef: subnetRef, Address: fip.Spec.V4Ip}
		}
		if ip.Spec.PodName == "" {
			c.block(object, "there is no IP record %s of a workload", fip.Spec.IPName)
			return nil
		}
		kind := netv1.WorkloadPod
		if ip.Spec.PodType == util.KindVirtualMachine {
			kind = netv1.WorkloadVirtualMachine
		}
		return &netv1.WorkloadRef{Kind: kind, Name: ip.Spec.PodName, SubnetRef: subnetRef}
	}
	return &netv1.WorkloadRef{Kind: netv1.WorkloadAddress, SubnetRef: subnetRef, Address: fip.Spec.V4Ip}
}

func (c *converter) internetGateways() error {
	rules, err := c.snatRules()
	if err != nil {
		return err
	}
	byEip := map[string][]snatRule{}
	addresses := map[string]int{}
	invalid := map[string]bool{}
	for _, rule := range rules {
		eip := c.eips[rule.Spec.OvnEip]
		if eip == nil {
			c.block(ref("OvnSnatRule", rule.Name), "%s", rule.problem)
			continue
		}
		if rule.problem != "" {
			c.block(ref("OvnEip", eip.Name)+" snat", "OvnSnatRule %s: %s", rule.Name, rule.problem)
			invalid[eip.Name] = true
		}
		if c.isShared(eip.Spec.ExternalSubnet) {
			continue
		}
		if len(byEip[eip.Name]) == 0 {
			addresses[rule.Spec.Vpc]++
		}
		byEip[eip.Name] = append(byEip[eip.Name], rule)
	}
	whole := map[string]string{}
	owners := map[string]string{}
	for _, name := range slices.Sorted(maps.Keys(byEip)) {
		if invalid[name] {
			continue
		}
		object := ref("OvnEip", name) + " snat"
		elastic := c.elastic[name]
		if elastic == nil {
			c.block(object, "the address of its SNAT rules is not converted")
			continue
		}
		vpc := byEip[name][0].Spec.Vpc
		network := c.networks[vpc]
		if network == nil || slices.ContainsFunc(byEip[name], func(r snatRule) bool { return r.Spec.Vpc != vpc }) {
			c.block(object, "its SNAT rules are not those of one converted Network")
			continue
		}
		if network.Namespace != elastic.Namespace {
			c.block(object, "the Network is in the namespace %s and the address in %s", network.Namespace, elastic.Namespace)
			continue
		}
		if elastic.Spec.Target != nil {
			c.block(object, "the address is both a floating IP and a SNAT address")
			continue
		}

		var subnets []string
		var sources []netip.Prefix
		var legacy []string
		ok := true
		for _, rule := range byEip[name] {
			legacy = append(legacy, rule.source.String())
			if rule.Spec.VpcSubnet != "" {
				subnets = append(subnets, rule.Spec.VpcSubnet)
				continue
			}
			if slices.ContainsFunc(c.subnetsOf(vpc), func(s *fabricv1.Subnet) bool {
				return slices.ContainsFunc(prefixes(s.Spec.CIDRBlock), func(p netip.Prefix) bool { return p != rule.source && contains(p, rule.source) })
			}) {
				c.block(object, "SNAT of a part of a subnet cannot be expressed")
				ok = false
				continue
			}
			sources = append(sources, rule.source)
		}
		if !ok {
			continue
		}
		spec := netv1.InternetGatewaySpec{NetworkRef: netv1.LocalRef{Name: network.Name}, ElasticIPRef: netv1.LocalRef{Name: elastic.Name}}
		if len(sources) == 0 || !c.whole(vpc, sources, addresses[vpc] > 1) {
			for _, record := range c.subnetsOf(vpc) {
				if slices.ContainsFunc(prefixes(record.Spec.CIDRBlock), func(p netip.Prefix) bool { return slices.Contains(sources, p) }) {
					subnets = append(subnets, record.Name)
				}
			}
			slices.Sort(subnets)
			subnets = slices.Compact(subnets)
			for _, record := range subnets {
				subnet := c.subnetObjectsBy[record]
				if subnet == nil {
					c.block(object, "the Subnet %s is not converted", record)
					continue
				}
				if subnet.Namespace != network.Namespace || subnet.Spec.NetworkRef.Name != network.Name {
					c.block(object, "the Subnet %s does not belong to %s", record, vpc)
					continue
				}
				if owner := owners[record]; owner != "" {
					c.block(object, "the Subnet %s already has the gateway %s", record, owner)
					continue
				}
				spec.SubnetRefs = append(spec.SubnetRefs, netv1.LocalRef{Name: subnet.Name})
			}
			// A partial gateway would still retire every saved source.
			if len(spec.SubnetRefs) == 0 || len(spec.SubnetRefs) != len(subnets) {
				continue
			}
			for _, record := range subnets {
				owners[record] = name
			}
		}
		if len(spec.SubnetRefs) == 0 {
			if owner := whole[vpc]; owner != "" {
				c.block(object, "the whole Network %s already has the gateway %s", vpc, owner)
				continue
			}
			covered := prefixes(legacy...)
			if missing := c.uncoveredSpokes(vpc, covered); len(missing) != 0 {
				c.block(object, "the gateway would translate spoke addresses %s that its SNAT rules do not cover", strings.Join(missing, ", "))
				continue
			}
			whole[vpc] = name
			if added := notIn(network.Spec.CIDRs, covered); len(added) != 0 {
				c.skip(object, "the gateway also translates %s, which no SNAT rule does today", strings.Join(added, ", "))
			}
		}
		out := &netv1.InternetGateway{ObjectMeta: publicMeta(network.Namespace, name, c.eips[name]), Spec: spec}
		out.Status.Address = elastic.Spec.Address
		// Network ranges can be narrower than the old rules. Preserve the
		// exact tuples for takeover, including a deletion before first sync.
		slices.Sort(legacy)
		out.Finalizers = []string{netv1.Finalizer}
		out.Status.LegacySNAT = &netv1.LegacySNAT{Router: vpc, Sources: slices.Compact(legacy)}
		c.emit("InternetGateway", out)
	}
	return nil
}

// A whole-Network gateway translates every IPv4 route back to a peer that takes
// its default. Compare that set with the union of this address's sources alone.
func (c *converter) uncoveredSpokes(vpc string, sources []netip.Prefix) []string {
	// A catch-all SNAT covers every address. UnroutedSources ignores a default
	// route because it does not grant consent to transit.
	if slices.Contains(sources, netip.PrefixFrom(netip.IPv4Unspecified(), 0)) {
		return nil
	}
	var routes []netip.Prefix
	for peer := range c.peers(c.vpcs[vpc]) {
		if !c.defaultThrough(peer, vpc) {
			continue
		}
		own, transit := c.routesThrough(vpc, peer)
		for _, route := range prefixes(append(own, transit...)...) {
			if route.Bits() != 0 {
				routes = append(routes, route)
			}
		}
	}
	return networkpeering.UnroutedSources(cover(routes), cover(sources))
}

func (c *converter) loadBalancers() error {
	balancers, err := c.balancers()
	if err != nil {
		return err
	}
	for _, kind := range []string{"SwitchLBRule", "RouterLBRule"} {
		rules, err := decode[oldBalancer](c.dump, fabricv1.SchemeGroupVersion.Group, kind)
		if err != nil {
			return err
		}
		for _, rule := range rules {
			if eip := c.eips[rule.Spec.OvnEip]; eip != nil && eip.hasServiceLabel() {
				c.block(ref(kind, rule.Name), "its OvnEip %s belongs to a Service", eip.Name)
				continue
			}
			if !slices.ContainsFunc(rule.GetOwnerReferences(), func(o metav1.OwnerReference) bool { return o.Kind == "LoadBalancer" }) {
				c.block(ref(kind, rule.GetName()), "no LoadBalancer owns it; make one or delete it")
			}
		}
	}
	for _, balancer := range balancers {
		object := ref("LoadBalancer", balancer.Name)
		if !c.named(object, balancer.Name) || !c.checkFields("LoadBalancer", balancer.Name,
			"vpc", "frontend", "namespace", "selector", "sessionAffinity", "ports") {
			continue
		}
		network := c.networks[balancer.Spec.Vpc]
		if network == nil {
			c.block(object, "its Vpc %s is not converted", balancer.Spec.Vpc)
			continue
		}
		namespace := balancer.Spec.Namespace
		if namespace == "" {
			namespace = network.Namespace
		}
		selector := &metav1.LabelSelector{MatchLabels: map[string]string{}}
		for _, entry := range balancer.Spec.Selector {
			key, value, found := strings.Cut(entry, ":")
			if !found {
				c.block(object, "a selector entry is not key:value")
			}
			selector.MatchLabels[strings.TrimSpace(key)] = strings.TrimSpace(value)
		}
		if len(selector.MatchLabels) == 0 {
			c.block(object, "it has no selector")
			continue
		}
		affinity := ""
		switch balancer.Spec.SessionAffinity {
		case "", "None":
		case "ClientIP":
			affinity = netv1.SessionAffinityClientIP
		default:
			c.block(object, "the session affinity %s cannot be expressed", balancer.Spec.SessionAffinity)
		}
		var health netv1.HealthCheck
		if balancer.Annotations[util.ServiceHealthCheck] == "false" {
			health.Enabled = new(false)
		}
		spec := netv1.LoadBalancerSpec{}
		for _, port := range balancer.Spec.Ports {
			target := port.TargetPort
			if target == 0 {
				target = port.Port
			}
			spec.Listeners = append(spec.Listeners, netv1.Listener{
				Port: port.Port, Protocol: netv1.ForwardProtocol(strings.ToUpper(port.Protocol)), TargetPort: target,
				Targets: netv1.Targets{Selector: selector}, HealthCheck: health, SessionAffinity: affinity,
			})
		}

		address := balancer.Spec.Vip
		if balancer.Spec.OvnEip != "" {
			elastic := c.elastic[balancer.Spec.OvnEip]
			if elastic == nil || elastic.Namespace != namespace {
				c.block(object, "its public address is not converted into the namespace %s", namespace)
				continue
			}
			address = elastic.Spec.Address
			spec.Frontend.ElasticIPRef = &netv1.LocalRef{Name: elastic.Name}
		} else {
			vip, err := netip.ParseAddr(balancer.Spec.Vip)
			record, ok := c.subnetOf(balancer.Spec.Vpc, vip)
			if err != nil || !ok || c.subnetObjectsBy[record.Name] == nil {
				c.block(object, "no converted Subnet of its Vpc holds its VIP")
				continue
			}
			subnet := c.subnetObjectsBy[record.Name]
			if subnet.Namespace != namespace {
				c.block(object, "its VIP is in a Subnet of the namespace %s, not %s", subnet.Namespace, namespace)
				continue
			}
			spec.Frontend.Internal = &netv1.InternalFrontend{SubnetRef: netv1.ObjectRef{Name: subnet.Name}, Address: balancer.Spec.Vip}
		}
		out := &netv1.LoadBalancer{ObjectMeta: publicMeta(namespace, balancer.Name, &balancer), Spec: spec}
		out.Status.Address = address
		c.balanced[balancer.Spec.Vpc+"/"+address] = true
		c.emit("LoadBalancer", out)
	}
	return nil
}

// notIn returns the ranges that no source holds.
func notIn(ranges []string, sources []netip.Prefix) []string {
	var out []string
	for _, p := range prefixes(ranges...) {
		if !slices.ContainsFunc(sources, func(s netip.Prefix) bool { return contains(s, p) }) {
			out = append(out, p.String())
		}
	}
	return out
}
