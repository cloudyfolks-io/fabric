package loadbalancer

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/netapitest"
	"github.com/cloudyfolks-io/fabric/pkg/ovs"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

// targetsEnv is one namespace with a Network "net" on the router "<ns>.net" and its
// Subnet "sub" on the switch "<ns>.sub".
type targetsEnv struct {
	api    *netapitest.API
	f      *netapitest.Fixture
	ns     string
	router string
	record string
}

func newTargetsEnv(t *testing.T) targetsEnv {
	t.Helper()
	api := netapitest.Start(t)
	ns := api.Namespace(t)
	e := targetsEnv{api: api, f: netapitest.NewDeps(t), ns: ns, router: ns + ".net", record: ns + ".sub"}
	e.network(t, ns, "net", e.router)
	e.subnet(t, ns, "sub", "net", e.record, "10.0.1.0/24")
	e.f.Addresses.Add(e.record, "10.0.1.200", "10.0.1.201")
	return e
}

func (e targetsEnv) network(t *testing.T, ns, name, router string) {
	t.Helper()
	n := netapitest.Network(ns, name, "10.0.0.0/16")
	e.api.Create(t, n)
	n.Status.OVNName = router
	require.NoError(t, e.api.Client.Status().Update(context.Background(), n))
}

func (e targetsEnv) subnet(t *testing.T, ns, name, network, record, cidr string) {
	t.Helper()
	s := netapitest.Subnet(ns, name, network, cidr)
	e.api.Create(t, s)
	s.Status.OVNName = record
	netapi.Accept(&s.Status.Status, s.Generation)
	require.NoError(t, e.api.Client.Status().Update(context.Background(), s))
	n := &netv1.Network{}
	require.NoError(t, e.api.Client.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: network}, n))
	e.api.Create(t, &fabricv1.Subnet{ObjectMeta: metav1.ObjectMeta{Name: record}, Spec: fabricv1.SubnetSpec{CIDRBlock: cidr, Vpc: n.Status.OVNName}})
}

// ipRecord is what Fabric writes for a port that it gave an address.
func (e targetsEnv) ipRecord(t *testing.T, namespace, owner, provider, logicalSwitch, ip string) {
	t.Helper()
	err := e.api.Client.Create(context.Background(), &fabricv1.IP{
		ObjectMeta: metav1.ObjectMeta{Name: ovs.PodNameToPortName(owner, namespace, provider)},
		Spec:       fabricv1.IPSpec{Namespace: namespace, PodName: owner, Subnet: logicalSwitch, IPAddress: ip},
	})
	// The launcher pods of a VM have one record.
	require.NoError(t, client.IgnoreAlreadyExists(err))
}

func (e targetsEnv) recordAnnotation(t *testing.T, record string) string {
	t.Helper()
	s := &fabricv1.Subnet{}
	require.NoError(t, e.api.Client.Get(context.Background(), types.NamespacedName{Name: record}, s))
	return s.Annotations[util.HealthCheckSourceAnnotation]
}

type targetsNIC struct{ provider, logicalSwitch, router, ip string }

func (e targetsEnv) nic(ip string) targetsNIC {
	return targetsNIC{util.OvnProvider, e.record, e.router, ip}
}

// annotated is a pod with the annotations of the interfaces.
func (e targetsEnv) annotated(name string, labels map[string]string, nics ...targetsNIC) *corev1.Pod {
	p := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: e.ns, Name: name, Labels: labels, Annotations: map[string]string{}},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "i"}}},
	}
	for _, n := range nics {
		p.Annotations[n.provider+".cloudyfolks.io/allocated"] = "true"
		p.Annotations[n.provider+".cloudyfolks.io/logical_switch"] = n.logicalSwitch
		p.Annotations[n.provider+".cloudyfolks.io/logical_router"] = n.router
		p.Annotations[n.provider+".cloudyfolks.io/ip_address"] = n.ip
	}
	return p
}

// pod is annotated and has the IP records of its interfaces.
func (e targetsEnv) pod(t *testing.T, name string, labels map[string]string, change func(*corev1.Pod), nics ...targetsNIC) *corev1.Pod {
	t.Helper()
	p := e.annotated(name, labels, nics...)
	if change != nil {
		change(p)
	}
	for _, n := range nics {
		e.ipRecord(t, e.ns, portOwner(p, n.provider), n.provider, n.logicalSwitch, n.ip)
	}
	e.api.Create(t, p)
	return p
}

func (e targetsEnv) balancer(targets netv1.Targets) (*netv1.LoadBalancer, netv1.Listener) {
	lb := netapitest.LoadBalancer(e.ns, "lb", "ip")
	lb.Spec.Listeners[0].Targets = targets
	return lb, lb.Spec.Listeners[0]
}

func (e targetsEnv) resolve(t *testing.T, targets netv1.Targets) (string, []netapi.Backend, map[string]string) {
	t.Helper()
	lb, listener := e.balancer(targets)
	router, backends, sources, err := resolveTargets(context.Background(), e.api.Client, e.f.Deps, lb, listener)
	require.NoError(t, err)
	return router, backends, sources
}

func targetsSelector(app string) netv1.Targets {
	return netv1.Targets{Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": app}}}
}

func TestResolveSelector(t *testing.T) {
	e := newTargetsEnv(t)
	web := map[string]string{"app": "web"}
	e.pod(t, "b", web, nil, e.nic("10.0.1.11"))
	e.pod(t, "a", web, nil, e.nic("10.0.1.12"))
	e.pod(t, "other", map[string]string{"app": "db"}, nil, e.nic("10.0.1.13"))
	e.pod(t, "waiting", web, nil)
	e.pod(t, "host", web, func(p *corev1.Pod) { p.Spec.HostNetwork = true }, e.nic("10.0.1.14"))
	done := e.pod(t, "done", web, func(p *corev1.Pod) { p.Spec.RestartPolicy = corev1.RestartPolicyNever }, e.nic("10.0.1.15"))
	done.Status.Phase = corev1.PodSucceeded
	require.NoError(t, e.api.Client.Status().Update(context.Background(), done))
	leaving := e.pod(t, "leaving", web, func(p *corev1.Pod) { p.Finalizers = []string{"test/hold"} }, e.nic("10.0.1.16"))
	require.NoError(t, e.api.Client.Delete(context.Background(), leaving))

	router, backends, sources := e.resolve(t, targetsSelector("web"))
	require.Equal(t, e.router, router)
	require.Equal(t, []netapi.Backend{
		{Address: "10.0.1.11", Port: 8080, LogicalPort: "b." + e.ns},
		{Address: "10.0.1.12", Port: 8080, LogicalPort: "a." + e.ns},
	}, backends)
	require.Equal(t, map[string]string{"10.0.1.11": "10.0.1.200", "10.0.1.12": "10.0.1.200"}, sources)
	require.Equal(t, "10.0.1.200", e.recordAnnotation(t, e.record))
	held, ok := e.f.Addresses.Held(e.record, "Subnet//"+e.record)
	require.True(t, ok)
	require.Equal(t, []string{"10.0.1.200"}, held.Addresses)

	_, _, again := e.resolve(t, targetsSelector("web"))
	require.Equal(t, sources, again)
}

func TestResolveNothing(t *testing.T) {
	e := newTargetsEnv(t)
	e.pod(t, "a", map[string]string{"app": "web"}, nil, e.nic("10.0.1.12"))
	for _, targets := range []netv1.Targets{{}, targetsSelector("none"), {Members: []netv1.WorkloadRef{{Kind: netv1.WorkloadPod, Name: "gone"}}}} {
		router, backends, _ := e.resolve(t, targets)
		require.Empty(t, router)
		require.Empty(t, backends)
	}
	require.Empty(t, e.recordAnnotation(t, e.record))
}

func TestResolveMembers(t *testing.T) {
	e := newTargetsEnv(t)
	vmPod := func(name, ip string) {
		e.pod(t, name, map[string]string{"vm.kubevirt.io/name": "db"}, func(p *corev1.Pod) {
			p.Annotations["fabric.cloudyfolks.io/virtualmachine"] = "db"
		}, e.nic(ip))
	}
	// Two launcher pods of one VM, as during a migration, are one target.
	vmPod("virt-launcher-db-1", "10.0.1.20")
	vmPod("virt-launcher-db-2", "10.0.1.20")
	e.pod(t, "solo", nil, nil, e.nic("10.0.1.21,fd00::21"))

	_, backends, sources := e.resolve(t, netv1.Targets{Members: []netv1.WorkloadRef{
		{Kind: netv1.WorkloadVirtualMachine, Name: "db"},
		{Kind: netv1.WorkloadPod, Name: "solo"},
	}})
	require.Equal(t, []netapi.Backend{
		{Address: "10.0.1.20", Port: 8080, LogicalPort: "db." + e.ns},
		{Address: "10.0.1.21", Port: 8080, LogicalPort: "solo." + e.ns},
		{Address: "fd00::21", Port: 8080, LogicalPort: "solo." + e.ns},
	}, backends)
	// The source is of the family of the backend; this Subnet has IPv4 only.
	require.Equal(t, map[string]string{"10.0.1.20": "10.0.1.200", "10.0.1.21": "10.0.1.200"}, sources)
}

func TestResolveWithoutCheck(t *testing.T) {
	e := newTargetsEnv(t)
	e.pod(t, "a", map[string]string{"app": "web"}, nil, e.nic("10.0.1.12"))
	off := false
	for _, change := range []func(*netv1.Listener){
		func(l *netv1.Listener) { l.HealthCheck.Enabled = &off },
		func(l *netv1.Listener) { l.Protocol = netv1.ProtocolSCTP },
	} {
		lb, listener := e.balancer(targetsSelector("web"))
		change(&listener)
		_, backends, sources, err := resolveTargets(context.Background(), e.api.Client, e.f.Deps, lb, listener)
		require.NoError(t, err)
		require.Len(t, backends, 1)
		require.Empty(t, sources)
	}
	require.Empty(t, e.recordAnnotation(t, e.record))
}

func TestResolveDryRunLeavesTheRecord(t *testing.T) {
	e := newTargetsEnv(t)
	e.pod(t, "a", map[string]string{"app": "web"}, nil, e.nic("10.0.1.12"))
	cfg := netapi.DefaultConfig()
	cfg.DryRun = true
	e.f.SetConfig(cfg)

	_, _, sources := e.resolve(t, targetsSelector("web"))
	require.Equal(t, map[string]string{"10.0.1.12": "10.0.1.200"}, sources)
	require.Empty(t, e.recordAnnotation(t, e.record))
}

func TestResolveNoSourceLeft(t *testing.T) {
	e := newTargetsEnv(t)
	e.pod(t, "a", map[string]string{"app": "web"}, nil, e.nic("10.0.1.12"))
	_, err := e.f.Addresses.Claim(context.Background(), netapi.Claim{Pool: e.record, Key: "x"})
	require.NoError(t, err)
	_, err = e.f.Addresses.Claim(context.Background(), netapi.Claim{Pool: e.record, Key: "y"})
	require.NoError(t, err)

	lb, listener := e.balancer(targetsSelector("web"))
	_, _, _, err = resolveTargets(context.Background(), e.api.Client, e.f.Deps, lb, listener)
	var refusal *netapi.Refusal
	require.ErrorAs(t, err, &refusal)
	require.Equal(t, netv1.ReasonAddressExhausted, refusal.Reason)
}

func TestResolveInterfaces(t *testing.T) {
	e := newTargetsEnv(t)
	second := e.ns + ".second"
	e.subnet(t, e.ns, "second", "net", second, "10.0.2.0/24")
	e.f.Addresses.Add(second, "10.0.2.200")
	// The default interface is on a switch of no public Subnet.
	engine := targetsNIC{util.OvnProvider, util.DefaultSubnet, util.DefaultVpc, "10.16.0.5"}
	e.pod(t, "a", map[string]string{"app": "web"}, nil, engine,
		targetsNIC{"a." + e.ns + ".fabric", e.record, e.router, "10.0.1.30"},
		targetsNIC{"b." + e.ns + ".fabric", second, e.router, "10.0.2.30"})

	_, backends, _ := e.resolve(t, targetsSelector("web"))
	require.Equal(t, []netapi.Backend{{Address: "10.0.1.30", Port: 8080, LogicalPort: "a." + e.ns + ".a." + e.ns + ".fabric"}}, backends)

	_, backends, sources := e.resolve(t, netv1.Targets{Members: []netv1.WorkloadRef{
		{Kind: netv1.WorkloadPod, Name: "a", SubnetRef: &netv1.LocalRef{Name: "second"}},
	}})
	require.Equal(t, []netapi.Backend{{Address: "10.0.2.30", Port: 8080, LogicalPort: "a." + e.ns + ".b." + e.ns + ".fabric"}}, backends)
	require.Equal(t, map[string]string{"10.0.2.30": "10.0.2.200"}, sources)
}

func TestResolveSeveralNetworks(t *testing.T) {
	e := newTargetsEnv(t)
	other, record := e.ns+".other", e.ns+".other-sub"
	e.network(t, e.ns, "other", other)
	e.subnet(t, e.ns, "other-sub", "other", record, "10.0.3.0/24")
	e.f.Addresses.Add(record, "10.0.3.200")
	web := map[string]string{"app": "web"}
	e.pod(t, "a", web, nil, e.nic("10.0.1.12"))
	e.pod(t, "b", web, nil, targetsNIC{util.OvnProvider, record, other, "10.0.3.12"})

	lb, listener := e.balancer(targetsSelector("web"))
	first, kept, _, err := resolveTargets(context.Background(), e.api.Client, e.f.Deps, lb, listener)
	var refusal *netapi.Refusal
	require.ErrorAs(t, err, &refusal)
	require.Equal(t, netv1.ReasonInvalid, refusal.Reason)
	require.Equal(t, e.router, first)
	require.Len(t, kept, 1, "the targets of the first Network keep their traffic")

	// An internal frontend takes the targets of its Network only.
	lb.Spec.Frontend = netv1.Frontend{Internal: &netv1.InternalFrontend{SubnetRef: netv1.ObjectRef{Name: "sub"}}}
	router, backends, _, err := resolveTargets(context.Background(), e.api.Client, e.f.Deps, lb, listener)
	require.NoError(t, err)
	require.Equal(t, e.router, router)
	require.Len(t, backends, 1)
	require.Equal(t, "10.0.1.12", backends[0].Address)
}

// A platform namespace puts its address on a Subnet of another namespace, and its pods
// answer there with the interface of that Subnet.
func TestResolveFrontendOfAnotherNamespace(t *testing.T) {
	e := newTargetsEnv(t)
	tenant := e.api.Namespace(t)
	router, record := tenant+".net", tenant+".db"
	e.network(t, tenant, "net", router)
	e.subnet(t, tenant, "db", "net", record, "10.0.9.0/24")
	e.f.Addresses.Add(record, "10.0.9.200")
	cfg := netapi.DefaultConfig()
	cfg.PlatformNamespaces = []string{e.ns}
	e.f.SetConfig(cfg)
	e.pod(t, "router-0", map[string]string{"app": "db"}, nil, e.nic("10.0.1.40"),
		targetsNIC{"db." + e.ns + ".fabric", record, router, "10.0.9.40"})
	e.pod(t, "router-1", map[string]string{"app": "db"}, nil, e.nic("10.0.1.41"))

	lb, listener := e.balancer(targetsSelector("db"))
	lb.Spec.Frontend = netv1.Frontend{Internal: &netv1.InternalFrontend{SubnetRef: netv1.ObjectRef{Namespace: tenant, Name: "db"}}}
	got, backends, sources, err := resolveTargets(context.Background(), e.api.Client, e.f.Deps, lb, listener)
	require.NoError(t, err)
	require.Equal(t, router, got)
	require.Equal(t, []netapi.Backend{{Address: "10.0.9.40", Port: 8080, LogicalPort: "router-0." + e.ns + ".db." + e.ns + ".fabric"}}, backends)
	require.Equal(t, map[string]string{"10.0.9.40": "10.0.9.200"}, sources)
}

// forged is a pod with annotations that its owner wrote, and no record of its own.
func (e targetsEnv) forged(t *testing.T, name string, labels map[string]string, nics ...targetsNIC) {
	t.Helper()
	e.api.Create(t, e.annotated(name, labels, nics...))
}

func TestResolveForgedAnnotations(t *testing.T) {
	e := newTargetsEnv(t)
	victim := e.api.Namespace(t)
	router, record := victim+".net", victim+".sub"
	e.network(t, victim, "net", router)
	e.subnet(t, victim, "sub", "net", record, "10.0.9.0/24")
	e.f.Addresses.Add(record, "10.0.9.200")
	evil := map[string]string{"app": "evil"}

	// A provider that the pod does not have, on the switch of another tenant.
	e.forged(t, "stranger", evil, targetsNIC{"zz", record, router, "10.0.9.5"})
	// The same, with a name that reads as the port of a pod of the other tenant.
	e.ipRecord(t, victim, "dotted."+e.ns, util.OvnProvider, record, "10.0.9.6")
	e.forged(t, "dotted", evil, targetsNIC{victim, record, router, "10.0.9.6"})
	// A port that Fabric made, but the Subnet does not take pods of this namespace.
	e.pod(t, "refused", evil, nil, targetsNIC{util.OvnProvider, record, router, "10.0.9.7"})
	// A record of another switch than the annotation names.
	e.ipRecord(t, e.ns, "moved", util.OvnProvider, e.record, "10.0.1.50")
	e.forged(t, "moved", evil, targetsNIC{util.OvnProvider, record, router, "10.0.9.8"})

	lb, listener := e.balancer(targetsSelector("evil"))
	got, backends, sources, err := resolveTargets(context.Background(), e.api.Client, e.f.Deps, lb, listener)
	require.NoError(t, err)
	require.Empty(t, got)
	require.Empty(t, backends)
	require.Empty(t, sources)
	require.Empty(t, e.recordAnnotation(t, record))

	// Of a real port, the router and the address are those of the records.
	labels := map[string]string{"app": "real"}
	e.ipRecord(t, e.ns, "liar", util.OvnProvider, e.record, "10.0.1.60")
	e.forged(t, "liar", labels, targetsNIC{util.OvnProvider, e.record, router, "169.254.169.254"})
	lb.Spec.Frontend = netv1.Frontend{Internal: &netv1.InternalFrontend{SubnetRef: netv1.ObjectRef{Name: "sub"}}}
	for _, frontend := range []*netv1.LoadBalancer{lb, netapitest.LoadBalancer(e.ns, "public", "ip")} {
		got, backends, _, err = resolveTargets(context.Background(), e.api.Client, e.f.Deps, frontend, netv1.Listener{TargetPort: 8080, Targets: targetsSelector("real")})
		require.NoError(t, err)
		require.Equal(t, e.router, got)
		require.Equal(t, []netapi.Backend{{Address: "10.0.1.60", Port: 8080, LogicalPort: "liar." + e.ns}}, backends)
	}
}

// An earlier release probed from a Vip named like the Subnet record: its address stays.
func TestResolveKeepsTheSourceOfTheVip(t *testing.T) {
	e := newTargetsEnv(t)
	ctx := context.Background()
	// The kind has no status subresource.
	e.api.Create(t, &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": fabricv1.SchemeGroupVersion.String(), "kind": "Vip",
		"metadata": map[string]any{"name": e.record},
		"spec":     map[string]any{"subnet": e.record},
		"status":   map[string]any{"v4ip": "10.0.1.7"},
	}})
	// The engine holds the address under the name of the Vip.
	_, err := e.f.Addresses.Claim(ctx, netapi.Claim{Pool: e.record, Key: e.record, Addresses: []string{"10.0.1.7"}})
	require.NoError(t, err)
	e.pod(t, "a", map[string]string{"app": "web"}, nil, e.nic("10.0.1.12"))

	_, _, sources := e.resolve(t, targetsSelector("web"))
	require.Equal(t, map[string]string{"10.0.1.12": "10.0.1.7"}, sources)
	require.Equal(t, "10.0.1.7", e.recordAnnotation(t, e.record))
	_, held := e.f.Addresses.Held(e.record, "Subnet//"+e.record)
	require.True(t, held)
}

func TestWatchTargets(t *testing.T) {
	e := newTargetsEnv(t)
	selecting := netapitest.LoadBalancer(e.ns, "selecting", "ip")
	selecting.Spec.Listeners[0].Targets = targetsSelector("web")
	without := netapitest.LoadBalancer(e.ns, "without", "ip")
	e.api.Create(t, selecting, without)

	seen := make(chan string, 100)
	e.api.Run(t, e.f.Deps, func(mgr manager.Manager, _ *netapi.Deps) error {
		b := ctrl.NewControllerManagedBy(mgr).Named("watchtargets").For(&corev1.Secret{})
		watchTargets(mgr.GetClient())(b)
		return b.Complete(reconcile.Func(func(_ context.Context, r reconcile.Request) (reconcile.Result, error) {
			if r.Namespace == e.ns && (r.Name == "selecting" || r.Name == "without") {
				seen <- r.Name
			}
			return reconcile.Result{}, nil
		}))
	})
	e.pod(t, "a", nil, nil)
	require.Eventually(t, func() bool { return len(seen) > 0 }, waitFor, tick)
	for len(seen) > 0 {
		require.Equal(t, "selecting", <-seen)
	}
	e.ipRecord(t, e.ns, "late", util.OvnProvider, e.record, "10.0.1.70")
	require.Eventually(t, func() bool { return len(seen) > 0 }, waitFor, tick)
	require.Equal(t, "selecting", <-seen)
}

// staleRecords is a cache that has not seen the annotation of a Subnet record yet.
type staleRecords struct {
	client.Client
	old *fabricv1.Subnet
}

func (c staleRecords) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if s, ok := obj.(*fabricv1.Subnet); ok {
		c.old.DeepCopyInto(s)
		return nil
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

// The engine and the balancers share the annotation: neither writes over the other.
func TestHealthSourceNeverWritesOverAnotherValue(t *testing.T) {
	e := newTargetsEnv(t)
	ctx := context.Background()
	old := &fabricv1.Subnet{}
	require.NoError(t, e.api.Client.Get(ctx, types.NamespacedName{Name: e.record}, old))
	current := old.DeepCopy()
	current.Annotations = map[string]string{util.HealthCheckSourceAnnotation: "10.0.1.9"}
	require.NoError(t, e.api.Client.Update(ctx, current))

	_, err := healthSource(ctx, staleRecords{e.api.Client, old}, e.f.Deps, e.record)
	require.True(t, k8serrors.IsConflict(err), "%v", err)
	require.Equal(t, "10.0.1.9", e.recordAnnotation(t, e.record))
}
