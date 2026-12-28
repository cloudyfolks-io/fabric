package elasticip

import (
	"cmp"
	"context"
	"net/netip"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/feature/portforward"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/netapitest"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/program"
	"github.com/cloudyfolks-io/fabric/pkg/ovs"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
)

func TestMain(m *testing.M) { netapitest.Main(m) }

type forwarded struct {
	router   string
	external netip.Addr
	rules    []portforward.Rule
	replaces []string
}

type world struct {
	t   *testing.T
	api *netapitest.API
	f   *netapitest.Fixture
	r   *reconciler
	ns  string
	// extnet is the ExternalNetwork and pool its Subnet record.
	extnet, pool string
	// network is the router and record the switch of the Subnet "s".
	network, record string
	forwards        map[netapi.Owner]map[netip.Addr]forwarded
	mu              sync.Mutex
}

// newWorld has a Network "n" with a Subnet "s" whose router is on an ExternalNetwork.
func newWorld(t *testing.T) *world {
	t.Helper()
	api := netapitest.Start(t)
	w := &world{t: t, api: api, f: netapitest.NewDeps(t), ns: api.Namespace(t), forwards: map[netapi.Owner]map[netip.Addr]forwarded{}}
	w.extnet, w.pool = w.ns+"-ext", w.ns+"-ext-rec"
	w.network, w.record = netv1.NetworkRecordName(w.ns, "n"), netv1.RecordName(w.ns, "s")

	w.externalNetwork(w.extnet, w.pool, func(*netv1.ExternalNetwork) {})
	api.Create(t,
		&fabricv1.Vpc{ObjectMeta: metav1.ObjectMeta{Name: w.network}},
		&fabricv1.Subnet{ObjectMeta: metav1.ObjectMeta{Name: w.record, Labels: map[string]string{
			netv1.LabelOwnerKind: "Subnet", netv1.LabelOwnerNamespace: w.ns, netv1.LabelOwnerName: "s", netv1.LabelOwnerUID: "u",
		}}, Spec: fabricv1.SubnetSpec{Vpc: w.network, CIDRBlock: "10.0.1.0/24"}},
	)
	subnet := netapitest.Subnet(w.ns, "s", "n", "10.0.1.0/24")
	api.Create(t, netapitest.Network(w.ns, "n", "10.0.0.0/16"), subnet)
	subnet.Status.OVNName = w.record
	require.NoError(t, api.Client.Status().Update(context.Background(), subnet))

	require.NoError(t, w.f.OVN.CreateLogicalRouter(w.network))
	w.routerPort(w.network, w.pool)

	w.f.Addresses.Add(w.pool, "192.0.2.10", "192.0.2.11", "192.0.2.12")
	w.r = newReconciler(api.Client, w.f.Deps)
	w.r.syncForwards = func(_ ovs.NbClient, o netapi.Owner, router string, external netip.Addr, rules []portforward.Rule, replaces []string) error {
		w.mu.Lock()
		defer w.mu.Unlock()
		if w.forwards[o] == nil {
			w.forwards[o] = map[netip.Addr]forwarded{}
		}
		w.forwards[o][external] = forwarded{router, external, rules, replaces}
		return nil
	}
	w.r.removeForwards = func(_ ovs.NbClient, o netapi.Owner) error {
		w.mu.Lock()
		defer w.mu.Unlock()
		delete(w.forwards, o)
		return nil
	}
	return w
}

func (w *world) routerPort(router, carrier string) {
	w.t.Helper()
	require.NoError(w.t, w.f.OVN.CreateLogicalRouterPort(router, router+"-"+carrier, "00:00:5e:00:53:01", []string{"192.0.2.2/24"}))
}

func (w *world) externalNetwork(name, record string, change func(*netv1.ExternalNetwork)) {
	w.t.Helper()
	extnet := netapitest.ExternalNetwork(name, "pn", "192.0.2.0/24", "192.0.2.1")
	change(extnet)
	w.api.Create(w.t, extnet)
	extnet.Status.OVNName = record
	require.NoError(w.t, w.api.Client.Status().Update(context.Background(), extnet))
}

// eip creates an ElasticIP of the world's ExternalNetwork.
func (w *world) eip(name string, change func(*netv1.ElasticIPSpec)) *netv1.ElasticIP {
	w.t.Helper()
	eip := netapitest.ElasticIP(w.ns, name)
	eip.Spec.ExternalNetworkRef = &netv1.LocalRef{Name: w.extnet}
	if change != nil {
		change(&eip.Spec)
	}
	w.api.Create(w.t, eip)
	return eip
}

// pod creates a pod that Fabric has given the address on the Subnet "s".
func (w *world) pod(name, ip string, change ...func(*corev1.Pod)) *corev1.Pod {
	w.t.Helper()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: w.ns, Name: name, Annotations: map[string]string{
			"fabric.cloudyfolks.io/allocated":      "true",
			"fabric.cloudyfolks.io/logical_router": w.network,
			"fabric.cloudyfolks.io/logical_switch": w.record,
			"fabric.cloudyfolks.io/ip_address":     ip,
			"fabric.cloudyfolks.io/mac_address":    "00:00:5e:00:53:aa",
		}},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "i"}}},
	}
	for _, c := range change {
		c(pod)
	}
	w.api.Create(w.t, pod)
	podName := cmp.Or(pod.Annotations["fabric.cloudyfolks.io/virtualmachine"], name)
	w.ipRecord(podName, w.ns, w.record, ip)
	return pod
}

// ipRecord writes what Fabric records when it gives an interface its address.
func (w *world) ipRecord(podName, namespace, record, ip string) {
	w.t.Helper()
	w.api.Create(w.t, &fabricv1.IP{
		ObjectMeta: metav1.ObjectMeta{Name: podName + "." + namespace},
		Spec: fabricv1.IPSpec{
			PodName: podName, Namespace: namespace, Subnet: record, IPAddress: ip,
			MacAddress: "00:00:5e:00:53:aa", AttachSubnets: []string{}, AttachIPs: []string{}, AttachMacs: []string{},
		},
	})
}

func (w *world) reconcile(eip *netv1.ElasticIP) {
	w.t.Helper()
	_, err := w.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(eip)})
	require.NoError(w.t, err)
	err = w.api.Client.Get(context.Background(), client.ObjectKeyFromObject(eip), eip)
	require.NoError(w.t, client.IgnoreNotFound(err))
}

func (w *world) ready(gateway *netv1.InternetGateway) {
	w.t.Helper()
	netapi.Ready(&gateway.Status.Status, gateway.Generation)
	require.NoError(w.t, w.api.Client.Status().Update(context.Background(), gateway))
}

func (w *world) owner(eip *netv1.ElasticIP) netapi.Owner {
	return netapi.Owner{Kind: "ElasticIP", Namespace: eip.Namespace, Name: eip.Name, UID: eip.UID}
}

func (w *world) nats(eip *netv1.ElasticIP) []netapi.NAT {
	rows, _ := w.f.Program.Of(w.owner(eip))
	return rows.NATs
}

func condition(eip *netv1.ElasticIP, conditionType string) (metav1.ConditionStatus, string) {
	c := meta.FindStatusCondition(eip.Status.Conditions, conditionType)
	if c == nil {
		return "", ""
	}
	return c.Status, c.Reason
}

func requireReady(t *testing.T, eip *netv1.ElasticIP) {
	t.Helper()
	status, _ := condition(eip, netv1.ConditionReady)
	require.Equal(t, metav1.ConditionTrue, status, "%+v", eip.Status.Conditions)
}

func requireCondition(t *testing.T, eip *netv1.ElasticIP, conditionType, reason string) {
	t.Helper()
	status, got := condition(eip, conditionType)
	require.Equal(t, metav1.ConditionFalse, status, "%+v", eip.Status.Conditions)
	require.Equal(t, reason, got, "%+v", eip.Status.Conditions)
}

func (w *world) nat(logicalIP, externalIP, pod string) netapi.NAT {
	return netapi.NAT{
		Router: w.network, Type: ovnnb.NATTypeDNATAndSNAT, ExternalIP: externalIP, LogicalIP: logicalIP,
		LogicalMAC: "00:00:5e:00:53:aa", LogicalPort: pod + "." + w.ns, ExternalNetwork: w.pool,
	}
}

func TestReservedAddress(t *testing.T) {
	w := newWorld(t)
	eip := w.eip("e", nil)
	w.reconcile(eip)

	require.Equal(t, []string{"192.0.2.10"}, eip.Status.Addresses)
	require.Equal(t, w.extnet, eip.Status.ExternalNetwork)
	require.Contains(t, eip.Finalizers, netv1.Finalizer)
	requireReady(t, eip)
	require.Empty(t, w.nats(eip))
	claim, ok := w.f.Addresses.Held(w.pool, "ElasticIP/"+w.ns+"/e")
	require.True(t, ok)
	require.Equal(t, []string{"192.0.2.10"}, claim.Addresses)

	// The address never changes.
	w.reconcile(eip)
	require.Equal(t, []string{"192.0.2.10"}, eip.Status.Addresses)
}

func TestDefaultExternalNetwork(t *testing.T) {
	w := newWorld(t)
	name := w.ns + "-default"
	w.externalNetwork(name, w.pool, func(n *netv1.ExternalNetwork) { n.Spec.Default = true })
	t.Cleanup(func() {
		require.NoError(t, w.api.Client.Delete(context.Background(), &netv1.ExternalNetwork{ObjectMeta: metav1.ObjectMeta{Name: name}}))
	})
	eip := w.eip("e", func(s *netv1.ElasticIPSpec) { s.ExternalNetworkRef = nil })
	w.reconcile(eip)
	require.Equal(t, name, eip.Status.ExternalNetwork)
}

func TestRefusedAddresses(t *testing.T) {
	w := newWorld(t)
	w.externalNetwork(w.ns+"-own", w.pool, func(n *netv1.ExternalNetwork) {
		n.Spec.AllowedNamespaces.From = netv1.NamespacesFromSame
	})
	w.externalNetwork(w.ns+"-transit", w.pool, func(n *netv1.ExternalNetwork) { n.Spec.Purpose = netv1.PurposeTransit })
	w.externalNetwork(w.ns+"-excluded", w.pool, func(n *netv1.ExternalNetwork) {
		n.Spec.ExcludeIPs = []string{"192.0.2.100..192.0.2.110"}
	})
	first := w.eip("first", func(s *netv1.ElasticIPSpec) { s.Address = "192.0.2.50" })
	w.reconcile(first)
	requireReady(t, first)

	for _, tc := range []struct{ name, extnet, address, reason string }{
		{"missing", "gone", "", netv1.ReasonRefNotFound},
		{"forbidden", w.ns + "-own", "", netv1.ReasonNotPermitted},
		{"purpose", w.ns + "-transit", "", netv1.ReasonInvalid},
		{"outside", w.extnet, "198.51.100.1", netv1.ReasonInvalid},
		{"gateway", w.extnet, "192.0.2.1", netv1.ReasonAddressReserved},
		{"network", w.extnet, "192.0.2.0", netv1.ReasonAddressReserved},
		{"broadcast", w.extnet, "192.0.2.255", netv1.ReasonAddressReserved},
		{"excluded", w.ns + "-excluded", "192.0.2.105", netv1.ReasonAddressReserved},
		{"taken", w.extnet, "192.0.2.50", netv1.ReasonAddressInUse},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eip := netapitest.ElasticIP(w.ns, tc.name)
			eip.Spec.ExternalNetworkRef = &netv1.LocalRef{Name: tc.extnet}
			eip.Spec.Address = tc.address
			w.api.Create(t, eip)
			w.reconcile(eip)
			requireCondition(t, eip, netv1.ConditionAccepted, tc.reason)
			require.Empty(t, eip.Status.Addresses)
		})
	}
}

func TestWaitsForTheExternalNetwork(t *testing.T) {
	w := newWorld(t)
	w.externalNetwork(w.ns+"-new", "", func(*netv1.ExternalNetwork) {})
	eip := w.eip("e", func(s *netv1.ElasticIPSpec) { s.ExternalNetworkRef.Name = w.ns + "-new" })
	w.reconcile(eip)
	requireCondition(t, eip, netv1.ConditionReady, netv1.ReasonPending)
	require.Empty(t, eip.Status.Addresses)
}

func TestPodTarget(t *testing.T) {
	w := newWorld(t)
	w.pod("web", "10.0.1.5")
	eip := w.eip("e", func(s *netv1.ElasticIPSpec) { s.Target = &netv1.WorkloadRef{Kind: netv1.WorkloadPod, Name: "web"} })
	w.reconcile(eip)

	requireReady(t, eip)
	require.Equal(t, []netapi.NAT{w.nat("10.0.1.5", "192.0.2.10", "web")}, w.nats(eip))

	// A router with dynamic routing announces from one place.
	vpc := &fabricv1.Vpc{}
	require.NoError(t, w.api.Client.Get(context.Background(), types.NamespacedName{Name: w.network}, vpc))
	vpc.Spec.EnableExternal = true
	vpc.Spec.DynamicRouting = &fabricv1.VpcDynamicRouting{Enabled: true, VrfID: 1000, ExternalSubnet: w.pool, Redistribute: []fabricv1.RedistributeType{fabricv1.RedistributeNAT}}
	require.NoError(t, w.api.Client.Update(context.Background(), vpc))
	w.reconcile(eip)
	want := w.nat("10.0.1.5", "192.0.2.10", "web")
	want.LogicalMAC, want.LogicalPort = "", ""
	require.Equal(t, []netapi.NAT{want}, w.nats(eip))
}

func TestTargetThatIsNotThere(t *testing.T) {
	w := newWorld(t)
	pod := w.pod("web", "10.0.1.5")
	eip := w.eip("e", func(s *netv1.ElasticIPSpec) { s.Target = &netv1.WorkloadRef{Kind: netv1.WorkloadPod, Name: "web"} })
	w.reconcile(eip)
	require.Len(t, w.nats(eip), 1)

	require.NoError(t, w.api.Client.Delete(context.Background(), pod, client.GracePeriodSeconds(0)))
	w.reconcile(eip)
	requireCondition(t, eip, netv1.ConditionAccepted, netv1.ReasonRefNotFound)
	require.Empty(t, w.nats(eip))
	require.Equal(t, []string{"192.0.2.10"}, eip.Status.Addresses, "the claim stays")
}

// A tenant may patch the annotations of its pod. The router and the address of another
// Network must not come from them.
func TestAnnotationsOfAPodAreNotTrusted(t *testing.T) {
	w := newWorld(t)
	w.pod("web", "10.0.1.5", func(p *corev1.Pod) {
		p.Annotations["fabric.cloudyfolks.io/logical_router"] = "victim"
		p.Annotations["fabric.cloudyfolks.io/logical_switch"] = "victim-switch"
	})
	pod := &corev1.Pod{}
	require.NoError(t, w.api.Client.Get(context.Background(), types.NamespacedName{Namespace: w.ns, Name: "web"}, pod))
	pod.Annotations["fabric.cloudyfolks.io/ip_address"] = "172.16.5.5"
	delete(pod.Annotations, "fabric.cloudyfolks.io/mac_address")
	require.NoError(t, w.api.Client.Update(context.Background(), pod))
	eip := w.eip("e", func(s *netv1.ElasticIPSpec) { s.Target = &netv1.WorkloadRef{Kind: netv1.WorkloadPod, Name: "web"} })
	w.reconcile(eip)

	requireReady(t, eip)
	require.Equal(t, []netapi.NAT{w.nat("10.0.1.5", "192.0.2.10", "web")}, w.nats(eip))
}

func TestPodOnASwitchOfAnotherNamespace(t *testing.T) {
	w := newWorld(t)
	other := w.api.Namespace(t)
	record := netv1.RecordName(other, "s")
	subnet := netapitest.Subnet(other, "s", "n", "172.16.5.0/24")
	w.api.Create(t, subnet, &fabricv1.Subnet{ObjectMeta: metav1.ObjectMeta{Name: record, Labels: map[string]string{
		netv1.LabelOwnerKind: "Subnet", netv1.LabelOwnerNamespace: other, netv1.LabelOwnerName: "s", netv1.LabelOwnerUID: "u",
	}}, Spec: fabricv1.SubnetSpec{Vpc: netv1.NetworkRecordName(other, "n"), CIDRBlock: "172.16.5.0/24"}})
	router := netv1.NetworkRecordName(other, "n")
	w.api.Create(t, &fabricv1.Vpc{ObjectMeta: metav1.ObjectMeta{Name: router}})
	require.NoError(t, w.f.OVN.CreateLogicalRouter(router))
	w.routerPort(router, w.pool)
	// Fabric writes the record again from the annotations when it starts, so the record
	// of a pod of this namespace may name that switch.
	w.ipRecord("web", w.ns, record, "172.16.5.5")
	require.NoError(t, w.api.Client.Create(context.Background(), &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: w.ns, Name: "web", Annotations: map[string]string{"fabric.cloudyfolks.io/allocated": "true"}},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "i"}}},
	}))
	eip := w.eip("e", func(s *netv1.ElasticIPSpec) { s.Target = &netv1.WorkloadRef{Kind: netv1.WorkloadPod, Name: "web"} })
	w.reconcile(eip)
	requireCondition(t, eip, netv1.ConditionAccepted, netv1.ReasonNotPermitted)
	require.Empty(t, w.nats(eip))

	// A Subnet that is shared with the namespace is fine.
	require.NoError(t, w.api.Client.Get(context.Background(), client.ObjectKeyFromObject(subnet), subnet))
	subnet.Spec.AllowedNamespaces.From = netv1.NamespacesFromAll
	require.NoError(t, w.api.Client.Update(context.Background(), subnet))
	w.reconcile(eip)
	requireReady(t, eip)
	require.Equal(t, router, w.nats(eip)[0].Router)
}

func TestRestoreBeforeTheExternalNetworkHasAStatus(t *testing.T) {
	w := newWorld(t)
	name := w.ns + "-adopted"
	extnet := netapitest.ExternalNetwork(name, "pn", "192.0.2.0/24", "192.0.2.1")
	extnet.Annotations = map[string]string{netv1.AnnotationRecordName: w.pool}
	w.api.Create(t, extnet)
	eip := w.eip("e", func(s *netv1.ElasticIPSpec) { s.ExternalNetworkRef.Name = name })
	eip.Status.ExternalNetwork, eip.Status.Addresses = name, []string{"192.0.2.50"}
	require.NoError(t, w.api.Client.Status().Update(context.Background(), eip))

	claims, err := restore(context.Background(), w.api.Client)
	require.NoError(t, err)
	require.Contains(t, claims, netapi.Claim{Pool: w.pool, Key: "ElasticIP/" + w.ns + "/e", Addresses: []string{"192.0.2.50"}})
}

func TestVirtualMachineTarget(t *testing.T) {
	w := newWorld(t)
	eip := w.eip("e", func(s *netv1.ElasticIPSpec) {
		s.Target = &netv1.WorkloadRef{Kind: netv1.WorkloadVirtualMachine, Name: "vm"}
	})
	w.reconcile(eip)
	requireCondition(t, eip, netv1.ConditionReady, netv1.ReasonPending)

	w.pod("virt-launcher-vm-a", "10.0.1.7", func(p *corev1.Pod) {
		p.Labels = map[string]string{"vm.kubevirt.io/name": "vm"}
		p.Annotations["fabric.cloudyfolks.io/virtualmachine"] = "vm"
	})
	w.reconcile(eip)
	requireReady(t, eip)
	require.Equal(t, []netapi.NAT{w.nat("10.0.1.7", "192.0.2.10", "vm")}, w.nats(eip))
}

func TestPrivateIPAndAddressTargets(t *testing.T) {
	w := newWorld(t)
	private := netapitest.PrivateIP(w.ns, "vip", "s")
	w.api.Create(t, private)
	private.Status.Addresses = []string{"10.0.1.20"}
	require.NoError(t, w.api.Client.Status().Update(context.Background(), private))

	for i, ref := range []netv1.WorkloadRef{
		{Kind: netv1.WorkloadPrivateIP, Name: "vip"},
		{Kind: netv1.WorkloadAddress, Address: "10.0.1.21", SubnetRef: &netv1.LocalRef{Name: "s"}},
	} {
		eip := w.eip(strings.ToLower(ref.Kind), func(s *netv1.ElasticIPSpec) { s.Target = &ref })
		w.reconcile(eip)
		requireReady(t, eip)
		require.Equal(t, []netapi.NAT{{
			Router: w.network, Type: ovnnb.NATTypeDNATAndSNAT, ExternalIP: eip.Status.Addresses[0],
			LogicalIP: []string{"10.0.1.20", "10.0.1.21"}[i], ExternalNetwork: w.pool,
		}}, w.nats(eip))
	}

	outside := w.eip("outside", func(s *netv1.ElasticIPSpec) {
		s.Target = &netv1.WorkloadRef{Kind: netv1.WorkloadAddress, Address: "10.9.0.1", SubnetRef: &netv1.LocalRef{Name: "s"}}
	})
	w.reconcile(outside)
	requireCondition(t, outside, netv1.ConditionAccepted, netv1.ReasonInvalid)
}

func TestAddressOfARecordOfAnother(t *testing.T) {
	w := newWorld(t)
	foreign := netapitest.Subnet(w.ns, "foreign", "n", "10.0.1.0/24")
	w.api.Create(t, foreign)
	foreign.Status.OVNName = w.record
	require.NoError(t, w.api.Client.Status().Update(context.Background(), foreign))
	eip := w.eip("e", func(s *netv1.ElasticIPSpec) {
		s.Target = &netv1.WorkloadRef{Kind: netv1.WorkloadAddress, Address: "10.0.1.21", SubnetRef: &netv1.LocalRef{Name: "foreign"}}
	})
	w.reconcile(eip)
	requireCondition(t, eip, netv1.ConditionAccepted, netv1.ReasonNotPermitted)
	require.Empty(t, w.nats(eip))
}

func TestTwoAddressesForOneWorkload(t *testing.T) {
	w := newWorld(t)
	w.pod("web", "10.0.1.5")
	target := func(s *netv1.ElasticIPSpec) { s.Target = &netv1.WorkloadRef{Kind: netv1.WorkloadPod, Name: "web"} }
	a := w.eip("a", target)
	w.reconcile(a)
	b := w.eip("b", target)
	w.reconcile(b)
	w.reconcile(a)
	requireReady(t, a)
	requireCondition(t, b, netv1.ConditionAccepted, netv1.ReasonConflict)
	require.Empty(t, w.nats(b))
}

func TestWaitsForTheRouterPort(t *testing.T) {
	w := newWorld(t)
	require.NoError(t, w.f.OVN.DeleteLogicalRouterPort(w.network+"-"+w.pool))
	w.pod("web", "10.0.1.5")
	eip := w.eip("e", func(s *netv1.ElasticIPSpec) { s.Target = &netv1.WorkloadRef{Kind: netv1.WorkloadPod, Name: "web"} })
	w.reconcile(eip)
	requireCondition(t, eip, netv1.ConditionReady, netv1.ReasonPending)
	require.Empty(t, w.nats(eip))
}

func TestUsedBy(t *testing.T) {
	w := newWorld(t)
	w.pod("web", "10.0.1.5")
	eip := w.eip("e", nil)
	gateway := netapitest.InternetGateway(w.ns, "gw", "n", "e")
	balancer := netapitest.LoadBalancer(w.ns, "lb", "e")
	w.api.Create(t, gateway, balancer)
	w.reconcile(eip)
	require.Equal(t, []netv1.KindName{{Kind: "InternetGateway", Name: "gw"}, {Kind: "LoadBalancer", Name: "lb"}}, eip.Status.UsedBy)

	// A target cannot take an address that a gateway or a balancer serves already.
	w.ready(gateway)
	eip.Spec.Target = &netv1.WorkloadRef{Kind: netv1.WorkloadPod, Name: "web"}
	require.NoError(t, w.api.Client.Update(context.Background(), eip))
	w.reconcile(eip)
	requireCondition(t, eip, netv1.ConditionAccepted, netv1.ReasonConflict)
	require.Empty(t, w.nats(eip))
}

func TestTargetThatIsLiveStays(t *testing.T) {
	w := newWorld(t)
	w.pod("web", "10.0.1.5")
	eip := w.eip("e", func(s *netv1.ElasticIPSpec) { s.Target = &netv1.WorkloadRef{Kind: netv1.WorkloadPod, Name: "web"} })
	w.reconcile(eip)
	gateway := netapitest.InternetGateway(w.ns, "gw", "n", "e")
	w.api.Create(t, gateway)
	w.ready(gateway)
	w.reconcile(eip)
	requireReady(t, eip)
	require.Len(t, w.nats(eip), 1)
}

func TestPortForwards(t *testing.T) {
	w := newWorld(t)
	w.pod("web", "10.0.1.5")
	w.pod("db", "10.0.1.6")
	forward := func(port, target int32, pod string) netv1.PortForward {
		return netv1.PortForward{Protocol: netv1.ProtocolTCP, Port: port, TargetPort: target, Target: netv1.WorkloadRef{Kind: netv1.WorkloadPod, Name: pod}}
	}
	eip := w.eip("e", func(s *netv1.ElasticIPSpec) {
		s.PortForwards = []netv1.PortForward{forward(2222, 22, "web"), forward(5432, 0, "db"), forward(80, 80, "none")}
	})
	gateway := netapitest.InternetGateway(w.ns, "gw", "n", "e")
	w.api.Create(t, gateway)
	w.reconcile(eip)

	got := w.forwards[w.owner(eip)][netip.MustParseAddr("192.0.2.10")]
	require.Equal(t, w.network, got.router)
	require.Equal(t, []portforward.Rule{
		{Protocol: netv1.ProtocolTCP, Port: 2222, TargetPort: 22, Backend: netip.MustParseAddr("10.0.1.5")},
		{Protocol: netv1.ProtocolTCP, Port: 5432, Backend: netip.MustParseAddr("10.0.1.6")},
	}, got.rules)
	// The forward without a target is reported, the others work.
	requireCondition(t, eip, netv1.ConditionAccepted, netv1.ReasonRefNotFound)
	require.Empty(t, w.nats(eip))

	eip.Spec.PortForwards = eip.Spec.PortForwards[:2]
	require.NoError(t, w.api.Client.Update(context.Background(), eip))
	w.reconcile(eip)
	requireReady(t, eip)

	eip.Spec.PortForwards = nil
	require.NoError(t, w.api.Client.Update(context.Background(), eip))
	w.reconcile(eip)
	require.Empty(t, w.forwards)
}

func TestPortForwardsWithAPeeringDefault(t *testing.T) {
	w := newWorld(t)
	w.pod("web", "10.0.1.5")
	vpc := &fabricv1.Vpc{}
	require.NoError(t, w.api.Client.Get(t.Context(), types.NamespacedName{Name: w.network}, vpc))
	vpc.Spec.VpcPeerings = []*fabricv1.VpcPeering{{RemoteVpc: "hub", LocalConnectIP: "169.254.2.1/30"}}
	vpc.Spec.StaticRoutes = []*fabricv1.StaticRoute{{Policy: fabricv1.PolicyDst, CIDR: "0.0.0.0/0", NextHopIP: "169.254.2.2"}}
	require.NoError(t, w.api.Client.Update(t.Context(), vpc))
	eip := w.eip("e", func(s *netv1.ElasticIPSpec) {
		s.PortForwards = []netv1.PortForward{{Protocol: netv1.ProtocolTCP, Port: 22, Target: netv1.WorkloadRef{Kind: netv1.WorkloadPod, Name: "web"}}}
	})
	w.reconcile(eip)
	requireCondition(t, eip, netv1.ConditionAccepted, netv1.ReasonConflict)
	require.Empty(t, w.forwards)

	vpc.Spec.StaticRoutes[0].CIDR = "10.1.0.0/24"
	require.NoError(t, w.api.Client.Update(t.Context(), vpc))
	w.reconcile(eip)
	requireReady(t, eip)
	require.NotEmpty(t, w.forwards)
}

func TestPortForwardsAndAGatewayOfAnotherNetwork(t *testing.T) {
	w := newWorld(t)
	w.pod("web", "10.0.1.5")
	gateway := netapitest.InternetGateway(w.ns, "gw", "other", "e")
	w.api.Create(t, netapitest.Network(w.ns, "other", "10.1.0.0/16"), gateway)
	w.ready(gateway)
	eip := w.eip("e", func(s *netv1.ElasticIPSpec) {
		s.PortForwards = []netv1.PortForward{{Protocol: netv1.ProtocolTCP, Port: 22, Target: netv1.WorkloadRef{Kind: netv1.WorkloadPod, Name: "web"}}}
	})
	w.reconcile(eip)
	requireCondition(t, eip, netv1.ConditionAccepted, netv1.ReasonConflict)
	require.Empty(t, w.forwards)
}

func TestLivePortForwardsStayBesideALaterGateway(t *testing.T) {
	for _, row := range []string{"own", "engine"} {
		t.Run(row, func(t *testing.T) {
			w := newWorld(t)
			w.pod("web", "10.0.1.5")
			eip := w.eip("e", func(s *netv1.ElasticIPSpec) {
				s.PortForwards = []netv1.PortForward{{Protocol: netv1.ProtocolTCP, Port: 22, Target: netv1.WorkloadRef{Kind: netv1.WorkloadPod, Name: "web"}}}
			})
			gateway := netapitest.InternetGateway(w.ns, "gw", "other", "e")
			w.api.Create(t, netapitest.Network(w.ns, "other", "10.1.0.0/16"), gateway)
			// A gateway that is not ready takes nothing away.
			w.reconcile(eip)
			requireReady(t, eip)

			require.NoError(t, w.f.OVN.CreateLoadBalancer("lb", "tcp"))
			require.NoError(t, w.f.OVN.LoadBalancerAddVip("lb", "192.0.2.10:22", "10.0.1.5:22"))
			require.NoError(t, w.f.OVN.LogicalRouterUpdateLoadBalancers(w.network, "insert", "lb"))
			if row == "own" {
				// The row that the library of the port forwards writes.
				lb, err := w.f.OVN.GetLoadBalancer("lb", false)
				require.NoError(t, err)
				lb.ExternalIDs = w.owner(eip).ExternalIDs(netapi.WriterPortForward)
				ops, err := w.f.OVN.Where(lb).Update(lb, &lb.ExternalIDs)
				require.NoError(t, err)
				require.NoError(t, w.f.OVN.Transact("lb-owner", ops))
			}
			w.ready(gateway)
			w.reconcile(eip)
			requireReady(t, eip)
			require.Len(t, w.forwards[w.owner(eip)], 1)
		})
	}
}

func TestPortForwardsTakeOverTheRulesOfTheEngine(t *testing.T) {
	w := newWorld(t)
	w.pod("web", "10.0.1.5")
	rule := func(name, vip, backend string) {
		require.NoError(t, w.f.OVN.CreateLoadBalancer(name, "tcp"))
		require.NoError(t, w.f.OVN.LoadBalancerAddVip(name, vip, backend))
		require.NoError(t, w.f.OVN.LogicalRouterUpdateLoadBalancers(w.network, "insert", name))
	}
	rule("old-rule", "192.0.2.10:2222", "10.0.1.5:22")
	rule("other-backend", "192.0.2.10:80", "10.0.1.99:80")
	rule("other-address", "192.0.2.99:2222", "10.0.1.5:22")
	eip := w.eip("e", func(s *netv1.ElasticIPSpec) {
		s.PortForwards = []netv1.PortForward{
			{Protocol: netv1.ProtocolTCP, Port: 2222, TargetPort: 22, Target: netv1.WorkloadRef{Kind: netv1.WorkloadPod, Name: "web"}},
			{Protocol: netv1.ProtocolTCP, Port: 80, Target: netv1.WorkloadRef{Kind: netv1.WorkloadPod, Name: "web"}},
		}
	})
	w.reconcile(eip)
	require.Equal(t, []string{"old-rule"}, w.forwards[w.owner(eip)][netip.MustParseAddr("192.0.2.10")].replaces)
}

func TestDeletion(t *testing.T) {
	w := newWorld(t)
	w.pod("web", "10.0.1.5")
	eip := w.eip("e", func(s *netv1.ElasticIPSpec) { s.Target = &netv1.WorkloadRef{Kind: netv1.WorkloadPod, Name: "web"} })
	w.reconcile(eip)
	balancer := netapitest.LoadBalancer(w.ns, "lb", "e")
	w.api.Create(t, balancer)
	require.NoError(t, w.api.Client.Delete(context.Background(), eip))

	w.reconcile(eip)
	requireCondition(t, eip, netv1.ConditionReady, netv1.ReasonInUse)
	require.Contains(t, meta.FindStatusCondition(eip.Status.Conditions, netv1.ConditionReady).Message, "LoadBalancer lb")
	require.Len(t, w.nats(eip), 1)

	require.NoError(t, w.api.Client.Delete(context.Background(), balancer))
	owner := w.owner(eip)
	w.reconcile(eip)
	err := w.api.Client.Get(context.Background(), client.ObjectKeyFromObject(eip), &netv1.ElasticIP{})
	require.True(t, k8serrors.IsNotFound(err), "%v", err)
	_, ok := w.f.Program.Of(owner)
	require.False(t, ok)
	_, held := w.f.Addresses.Held(w.pool, "ElasticIP/"+w.ns+"/e")
	require.False(t, held)
}

func TestDryRun(t *testing.T) {
	w := newWorld(t)
	cfg := netapi.DefaultConfig()
	cfg.DryRun = true
	w.f.SetConfig(cfg)
	w.pod("web", "10.0.1.5")
	eip := w.eip("e", func(s *netv1.ElasticIPSpec) {
		s.PortForwards = []netv1.PortForward{{Protocol: netv1.ProtocolTCP, Port: 22, Target: netv1.WorkloadRef{Kind: netv1.WorkloadPod, Name: "web"}}}
	})
	w.reconcile(eip)
	require.Empty(t, w.forwards)
	require.Empty(t, eip.Finalizers)
	requireCondition(t, eip, netv1.ConditionReady, netv1.ReasonNotProgrammed)
}

func TestRestore(t *testing.T) {
	w := newWorld(t)
	eip := w.eip("e", nil)
	w.reconcile(eip)

	claims, err := restore(context.Background(), w.api.Client)
	require.NoError(t, err)
	require.Contains(t, claims, netapi.Claim{Pool: w.pool, Key: "ElasticIP/" + w.ns + "/e", Addresses: []string{"192.0.2.10"}})
}

func TestWatches(t *testing.T) {
	w := newWorld(t)
	w.api.Run(t, w.f.Deps, func(mgr manager.Manager, _ *netapi.Deps) error {
		r := newReconciler(mgr.GetClient(), w.f.Deps)
		r.syncForwards, r.removeForwards = w.r.syncForwards, w.r.removeForwards
		return r.register(mgr)
	})
	eip := w.eip("e", func(s *netv1.ElasticIPSpec) { s.Target = &netv1.WorkloadRef{Kind: netv1.WorkloadPod, Name: "web"} })
	w.api.Eventually(t, eip, func() bool {
		_, reason := condition(eip, netv1.ConditionReady)
		return reason == netv1.ReasonRefNotFound
	})

	w.pod("web", "10.0.1.5")
	w.api.Eventually(t, eip, func() bool { status, _ := condition(eip, netv1.ConditionReady); return status == metav1.ConditionTrue })

	w.api.Create(t, netapitest.LoadBalancer(w.ns, "lb", "e"))
	w.api.Eventually(t, eip, func() bool { return len(eip.Status.UsedBy) == 1 })
}

// A balancer with a refused listener is not Ready, and its ports stay its own.
func TestPortForwardsLeaveThePortsOfABalancer(t *testing.T) {
	w := newWorld(t)
	w.pod("web", "10.0.1.5")
	balancer := netapitest.LoadBalancer(w.ns, "lb", "e")
	w.api.Create(t, balancer)
	balancer.Status.Listeners = []netv1.ListenerStatus{{Port: 80, Protocol: netv1.ProtocolTCP}}
	require.NoError(t, w.api.Client.Status().Update(context.Background(), balancer))
	forward := func(port int32) netv1.PortForward {
		return netv1.PortForward{Protocol: netv1.ProtocolTCP, Port: port, Target: netv1.WorkloadRef{Kind: netv1.WorkloadPod, Name: "web"}}
	}
	eip := w.eip("e", func(s *netv1.ElasticIPSpec) { s.PortForwards = []netv1.PortForward{forward(80), forward(22)} })
	w.reconcile(eip)

	requireCondition(t, eip, netv1.ConditionAccepted, netv1.ReasonConflict)
	got := w.forwards[w.owner(eip)][netip.MustParseAddr("192.0.2.10")]
	require.Equal(t, []portforward.Rule{{Protocol: netv1.ProtocolTCP, Port: 22, Backend: netip.MustParseAddr("10.0.1.5")}}, got.rules)
}

// The rows of a gateway stay on an address until it has written those of its new one.
func TestAGatewayOnTheAddressIsAUser(t *testing.T) {
	w := newWorld(t)
	eip := w.eip("e", func(*netv1.ElasticIPSpec) {})
	w.reconcile(eip)
	gateway := netapitest.InternetGateway(w.ns, "gw", "n", "another")
	w.api.Create(t, gateway)
	gateway.Status.Address = eip.Status.Addresses[0]
	require.NoError(t, w.api.Client.Status().Update(context.Background(), gateway))

	w.reconcile(eip)
	require.Equal(t, []netv1.KindName{{Kind: "InternetGateway", Name: "gw"}}, eip.Status.UsedBy)
}

func TestHandoffFloatingAddress(t *testing.T) {
	w := newWorld(t)
	leg := w.api.Handoff(t, w.extnet)
	w.pod("web", "10.0.1.5")
	eip := w.eip("e", func(s *netv1.ElasticIPSpec) { s.Target = &netv1.WorkloadRef{Kind: netv1.WorkloadPod, Name: "web"} })
	w.reconcile(eip)
	requireCondition(t, eip, netv1.ConditionReady, netv1.ReasonPending)
	require.Empty(t, w.nats(eip))

	netapitest.DynamicRouter(t, w.f.OVN, w.network)
	require.NoError(t, w.f.OVN.CreateLogicalRouterPort(w.network, w.network+"-"+leg, "00:00:5e:00:53:02", []string{"100.65.1.11/16"}))
	w.reconcile(eip)
	requireReady(t, eip)
	want := w.nat("10.0.1.5", "192.0.2.10", "web")
	want.LogicalMAC, want.LogicalPort, want.ExternalNetwork = "", "", leg
	require.Equal(t, []netapi.NAT{want}, w.nats(eip))
	require.Equal(t, w.extnet, eip.Status.ExternalNetwork)

	t.Setenv("FABRIC_HANDOFF_NEXT_HOP", "100.65.0.2")
	w.reconcile(eip)
	requireCondition(t, eip, netv1.ConditionReady, netv1.ReasonPending)
	require.Equal(t, []netapi.NAT{want}, w.nats(eip), "do not bind back to the address pool")
}

func TestHandoffPortForwardSNAT(t *testing.T) {
	for _, test := range []string{"same router", "move listener", "different owner", "other router", "floating IP", "other VIP router"} {
		t.Run(test, func(t *testing.T) {
			w := newWorld(t)
			leg := w.api.Handoff(t, w.extnet)
			nb := w.f.OVN
			w.f.Deps.Program = program.New(nb, w.f.Deps.Config)
			netapitest.DynamicRouter(t, nb, w.network)
			require.NoError(t, nb.CreateLogicalRouterPort(w.network, w.network+"-"+leg, "00:00:5e:00:53:02", []string{"100.65.1.11/16"}))
			require.NoError(t, nb.CreateBareLogicalSwitch(w.record))
			require.NoError(t, nb.CreateLogicalPatchPort(w.record, w.network, w.record+"-"+w.network, w.network+"-"+w.record, "10.0.1.1/24", ""))
			w.pod("web", "10.0.1.5")
			eip := w.eip("forward", func(s *netv1.ElasticIPSpec) {
				s.PortForwards = []netv1.PortForward{{Protocol: netv1.ProtocolTCP, Port: 2222, TargetPort: 22, Target: netv1.WorkloadRef{Kind: netv1.WorkloadPod, Name: "web"}}}
			})
			const ip = "192.0.2.10"
			if test == "move listener" || test == "different owner" {
				require.NoError(t, nb.CreateLogicalRouter("previous"))
				previousOwner := w.owner(eip)
				if test == "different owner" {
					previousOwner.UID = "another-uid"
				}
				rule := portforward.Rule{Protocol: netv1.ProtocolTCP, Port: 2222, TargetPort: 22, Backend: netip.MustParseAddr("10.2.1.11")}
				retired := rule
				retired.Port = 3333
				require.NoError(t, portforward.SyncRouted(nb, previousOwner, "previous", netip.MustParseAddr(ip), []portforward.Rule{rule, retired}, nil))
			}
			owner := w.network
			if test == "other router" || test == "other VIP router" {
				owner = "other"
				require.NoError(t, nb.CreateLogicalRouter(owner))
				require.NoError(t, nb.CreateLogicalRouterPort(owner, owner+"-"+leg, "00:00:5e:00:53:03", []string{"100.65.1.12/16"}))
			}
			port, err := nb.GetLogicalRouterPort(owner+"-"+leg, false)
			require.NoError(t, err)
			switch test {
			case "other VIP router":
				require.NoError(t, nb.CreateLoadBalancer("other-lb", "tcp"))
				require.NoError(t, nb.LoadBalancerAddVip("other-lb", ip+":443", "10.0.2.1:443"))
				require.NoError(t, nb.LogicalRouterUpdateLoadBalancers(owner, "insert", "other-lb"))
			case "floating IP":
				require.NoError(t, nb.AddNat(owner, ovnnb.NATTypeDNATAndSNAT, ip, "10.0.1.10", "", "", port.UUID, nil))
			default:
				require.NoError(t, nb.AddNat(owner, ovnnb.NATTypeSNAT, ip, "10.0.0.0/16", "", "", port.UUID, nil))
			}
			before, err := nb.ListNats(owner, "", "", nil)
			require.NoError(t, err)
			w.reconcile(eip)
			after, err := nb.ListNats(owner, "", "", nil)
			require.NoError(t, err)
			require.Equal(t, before, after)
			lr, err := nb.GetLogicalRouter(w.network, false)
			require.NoError(t, err)
			if test == "move listener" || test == "different owner" {
				previous, err := nb.GetLogicalRouter("previous", false)
				require.NoError(t, err)
				require.Equal(t, test == "move listener", len(previous.LoadBalancer) == 0)
			}
			if test != "same router" && test != "move listener" {
				requireCondition(t, eip, netv1.ConditionAccepted, netv1.ReasonConflict)
				require.Empty(t, lr.LoadBalancer)
				return
			}
			requireReady(t, eip)
			lbs, err := nb.ListLoadBalancers(nil)
			require.NoError(t, err)
			require.Len(t, lbs, 1)
			require.Equal(t, map[string]string{ip + ":2222": "10.0.1.5:22"}, lbs[0].Vips)
			require.Equal(t, w.owner(eip).Value(netapi.WriterPortForward), lbs[0].ExternalIDs[netapi.OwnerKey])
			require.Equal(t, []string{lbs[0].UUID}, lr.LoadBalancer)
			sw, err := nb.GetLogicalSwitch(w.record, false)
			require.NoError(t, err)
			require.Empty(t, sw.LoadBalancer)
		})
	}
}
