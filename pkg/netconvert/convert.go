package netconvert

import (
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/feature/secgroup"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

// labelProjectID is the label of the operator of the region on every object of a project.
const labelProjectID = "bedrock.cloudyfolks.com/project-id"

// Labels and annotations that the public object keeps.
var keptPrefixes = []string{"bedrock.cloudyfolks.com/", "app.kubernetes.io/", "recovery.cloudyfolks.com/"}

// Options change a conversion.
type Options struct {
	Mapping   Mapping
	Overrides Overrides
	// Config is the data of the destination fabric-network-config ConfigMap.
	// Without it the plan uses the same defaults as the controller.
	Config map[string]string
	// ConvertGroups translates the security groups. Nil means secgroup.ConvertLegacy.
	ConvertGroups func([]secgroup.LegacyGroup) (map[string]netv1.SecurityGroupSpec, []secgroup.LegacyProblem, error)
}

// Plan is what a conversion makes. Objects hold their status.
type Plan struct {
	Objects []client.Object
	Report  Report
}

type converter struct {
	cfg       netapi.Config
	dump      *Dump
	mapping   Overrides
	projects  map[string]string // project id -> namespace
	namespace map[string]bool   // the namespaces of the region, empty when the dump has none

	vpcs     map[string]*fabricv1.Vpc
	subnets  map[string]*fabricv1.Subnet
	vlans    map[string]*fabricv1.Vlan
	eips     map[string]*oldEip
	ips      map[string]*fabricv1.IP
	pools    []fabricv1.IPPool
	usage    usage
	external map[string]*netv1.ExternalNetwork // by name of the Subnet record
	networks map[string]*netv1.Network         // by Vpc
	elastic  map[string]*netv1.ElasticIP       // by OvnEip

	// identity is the address of each Vpc on a shared services network, sources its SNAT.
	identity map[string]map[string]string // Vpc -> ExternalNetwork -> address

	subnetObjectsBy map[string]*netv1.Subnet // by Subnet record
	groupNamespaces map[string]string        // by SecurityGroup record
	balanced        map[string]bool          // the VIPs of the converted balancers, "<Vpc>/<address>"

	objects []client.Object
	report  Report
}

// Convert makes the public objects of a dump. What cannot be expressed is in the Blocked
// findings of the report and is not converted.
func Convert(dump *Dump, opts Options) (*Plan, error) {
	cfg, err := netapi.ParseConfig(opts.Config)
	if err != nil {
		return nil, err
	}
	if opts.ConvertGroups == nil {
		opts.ConvertGroups = secgroup.ConvertLegacy
	}
	c := &converter{
		cfg:  cfg,
		dump: dump, mapping: opts.Overrides, projects: map[string]string{}, namespace: map[string]bool{},
		vpcs: map[string]*fabricv1.Vpc{}, subnets: map[string]*fabricv1.Subnet{}, vlans: map[string]*fabricv1.Vlan{}, eips: map[string]*oldEip{}, ips: map[string]*fabricv1.IP{},
		external: map[string]*netv1.ExternalNetwork{}, networks: map[string]*netv1.Network{}, subnetObjectsBy: map[string]*netv1.Subnet{}, elastic: map[string]*netv1.ElasticIP{},
		identity: map[string]map[string]string{}, balanced: map[string]bool{},
		report: Report{Converted: map[string]int{}},
	}
	for _, p := range opts.Mapping.Projects {
		c.projects[p.ExternalID] = p.Namespace
	}
	if err := c.load(); err != nil {
		return nil, err
	}
	steps := []func() error{
		c.providerNetworks, c.bgpConfigurations, c.externalNetworks,
		c.identities, c.networkObjects, c.subnetObjects, c.ipPools,
		func() error { return c.securityGroups(opts.ConvertGroups) },
		c.checkInterfaces,
		c.elasticIPs, c.internetGateways, c.loadBalancers, c.privateIPs, c.peerings, c.leftovers,
	}
	for _, step := range steps {
		if err := step(); err != nil {
			return nil, err
		}
	}
	sortFindings(c.report.Blocked)
	sortFindings(c.report.Skipped)
	return &Plan{Objects: c.objects, Report: c.report}, nil
}

func (c *converter) load() error {
	for _, ns := range c.dump.list("", "Namespace") {
		c.namespace[ns.GetName()] = true
		if id := ns.GetLabels()[labelProjectID]; id != "" && c.projects[id] == "" {
			c.projects[id] = ns.GetName()
		}
	}
	vpcs, err := decode[fabricv1.Vpc](c.dump, fabricv1.SchemeGroupVersion.Group, "Vpc")
	if err != nil {
		return err
	}
	for i := range vpcs {
		c.vpcs[vpcs[i].Name] = &vpcs[i]
	}
	subnets, err := decode[fabricv1.Subnet](c.dump, fabricv1.SchemeGroupVersion.Group, "Subnet")
	if err != nil {
		return err
	}
	for i := range subnets {
		c.subnets[subnets[i].Name] = &subnets[i]
	}
	vlans, err := decode[fabricv1.Vlan](c.dump, fabricv1.SchemeGroupVersion.Group, "Vlan")
	if err != nil {
		return err
	}
	for i := range vlans {
		c.vlans[vlans[i].Name] = &vlans[i]
	}
	eips, err := decode[oldEip](c.dump, fabricv1.SchemeGroupVersion.Group, "OvnEip")
	if err != nil {
		return err
	}
	for i := range eips {
		c.eips[eips[i].Name] = &eips[i]
	}
	ips, err := decode[fabricv1.IP](c.dump, fabricv1.SchemeGroupVersion.Group, "IP")
	if err != nil {
		return err
	}
	for i := range ips {
		c.ips[ips[i].Name] = &ips[i]
	}
	c.pools, err = decode[fabricv1.IPPool](c.dump, fabricv1.SchemeGroupVersion.Group, "IPPool")
	if err != nil {
		return err
	}
	return c.readUsage()
}

// namespaceOf finds the namespace of an old object. A person decides first, then what the
// object says, its project label, its name and last who uses it.
func (c *converter) namespaceOf(kind string, obj metav1.Object, explicit []string, users map[string]bool) (string, bool) {
	if ns := c.mapping.Namespaces[kind+"/"+obj.GetName()]; ns != "" {
		return ns, c.exists(ns)
	}
	if len(explicit) == 1 {
		return explicit[0], c.exists(explicit[0])
	}
	if ns := c.projects[obj.GetLabels()[labelProjectID]]; ns != "" {
		return ns, c.exists(ns)
	}
	best := ""
	for ns := range c.namespace {
		if len(ns) > len(best) && (obj.GetName() == ns || strings.HasPrefix(obj.GetName(), ns+"-")) {
			best = ns
		}
	}
	if best != "" {
		return best, true
	}
	if len(users) == 1 {
		for ns := range users {
			return ns, c.exists(ns)
		}
	}
	return "", false
}

func (c *converter) exists(namespace string) bool {
	return len(c.namespace) == 0 || c.namespace[namespace]
}

// named blocks an old object whose name a public object cannot have.
func (c *converter) named(object, name string) bool {
	if problems := validation.IsDNS1123Label(name); len(problems) != 0 {
		c.block(object, "the name is not a DNS label of at most 63 characters")
		return false
	}
	return true
}

// meta is the metadata of a public object that comes from an old one.
func publicMeta(namespace, name string, from metav1.Object) metav1.ObjectMeta {
	kept := func(in map[string]string) map[string]string {
		out := map[string]string{}
		for k, v := range in {
			if slices.ContainsFunc(keptPrefixes, func(p string) bool { return strings.HasPrefix(k, p) }) {
				out[k] = v
			}
		}
		if len(out) == 0 {
			return nil
		}
		return out
	}
	return metav1.ObjectMeta{Namespace: namespace, Name: name, Labels: kept(from.GetLabels()), Annotations: kept(from.GetAnnotations())}
}

// adopts marks the object as the owner of the record of its name.
func adopts(m *metav1.ObjectMeta, record string) {
	annotations := maps.Clone(m.Annotations)
	if annotations == nil {
		annotations = map[string]string{}
	}
	annotations[netv1.AnnotationRecordName] = record
	m.Annotations = annotations
}

func (c *converter) emit(kind string, obj client.Object) {
	obj.GetObjectKind().SetGroupVersionKind(netv1.GroupVersion.WithKind(kind))
	c.objects = append(c.objects, obj)
	c.report.Converted[kind]++
}

// unsupported returns the fields of the spec of an old object that hold a value and are
// not in known. What the conversion does not know it cannot express.
func unsupported(spec map[string]any, known ...string) []string {
	var out []string
	for field, value := range spec {
		if !slices.Contains(known, field) && !isZero(value) {
			out = append(out, field)
		}
	}
	slices.Sort(out)
	return out
}

func isZero(v any) bool {
	switch x := v.(type) {
	case nil:
		return true
	case bool:
		return !x
	case string:
		return x == ""
	case int64:
		return x == 0
	case float64:
		return x == 0
	case []any:
		return len(x) == 0
	case map[string]any:
		for _, value := range x {
			if !isZero(value) {
				return false
			}
		}
		return true
	}
	return false
}

// checkFields blocks the old objects of a kind that hold more than known.
func (c *converter) checkFields(kind, name string, known ...string) bool {
	for _, o := range c.dump.list(fabricv1.SchemeGroupVersion.Group, kind) {
		if o.GetName() != name {
			continue
		}
		spec, _ := o.Object["spec"].(map[string]any)
		if fields := unsupported(spec, known...); len(fields) != 0 {
			c.block(ref(kind, name), "spec.%s cannot be expressed", strings.Join(fields, ", spec."))
			return false
		}
	}
	return true
}

func prefixes(values ...string) []netip.Prefix {
	var out []netip.Prefix
	for _, value := range values {
		for part := range strings.SplitSeq(value, ",") {
			if p, err := netip.ParsePrefix(strings.TrimSpace(part)); err == nil {
				out = append(out, p.Masked())
			}
		}
	}
	return out
}

func contains(outer, inner netip.Prefix) bool {
	return outer.Bits() <= inner.Bits() && outer.Contains(inner.Addr())
}

// cover returns the ranges without those that another one holds, as text.
func cover(ranges []netip.Prefix) []string {
	sorted := slices.Clone(ranges)
	slices.SortFunc(sorted, func(a, b netip.Prefix) int {
		if n := a.Bits() - b.Bits(); n != 0 {
			return n
		}
		return a.Addr().Compare(b.Addr())
	})
	var kept []netip.Prefix
	for _, p := range sorted {
		if !slices.ContainsFunc(kept, func(k netip.Prefix) bool { return contains(k, p) }) {
			kept = append(kept, p)
		}
	}
	slices.SortFunc(kept, func(a, b netip.Prefix) int { return a.Addr().Compare(b.Addr()) })
	out := make([]string, len(kept))
	for i, p := range kept {
		out[i] = p.String()
	}
	return out
}

// cidrsOf are the ranges of a Subnet record.
func cidrsOf(s *fabricv1.Subnet) []string {
	var out []string
	for _, p := range prefixes(s.Spec.CIDRBlock) {
		out = append(out, p.String())
	}
	return out
}

// subnetOf finds the Subnet of a Vpc that holds the address.
func (c *converter) subnetOf(vpc string, address netip.Addr) (*fabricv1.Subnet, bool) {
	for _, name := range slices.Sorted(maps.Keys(c.subnets)) {
		s := c.subnets[name]
		if s.Spec.Vpc == vpc && slices.ContainsFunc(prefixes(s.Spec.CIDRBlock), func(p netip.Prefix) bool { return p.Contains(address) }) {
			return s, true
		}
	}
	return nil, false
}

func clusterVpc(name string) bool {
	return name == "" || name == util.DefaultVpc
}

func describe(object metav1.Object) string {
	return fmt.Sprintf("%s/%s", object.GetNamespace(), object.GetName())
}

// namespaceSelector permits exactly the namespaces.
func namespaceSelector(namespaces []string) netv1.AllowedNamespaces {
	return netv1.AllowedNamespaces{From: netv1.NamespacesFromSelector, Selector: &metav1.LabelSelector{
		MatchExpressions: []metav1.LabelSelectorRequirement{{Key: corev1.LabelMetadataName, Operator: metav1.LabelSelectorOpIn, Values: namespaces}},
	}}
}
