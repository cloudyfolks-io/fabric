package privateip_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/netapitest"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/privateip"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
)

func TestMain(m *testing.M) { netapitest.Main(m) }

const (
	address = "10.0.1.10"
	waitFor = 10 * time.Second
	tick    = 50 * time.Millisecond
)

type env struct {
	t    *testing.T
	api  *netapitest.API
	f    *netapitest.Fixture
	ns   string
	pool string
}

// newEnv is a namespace with the Subnet "s", its logical switch and one free address.
func newEnv(t *testing.T) *env {
	t.Helper()
	api := netapitest.Start(t)
	ns := api.Namespace(t)
	e := &env{t: t, api: api, f: netapitest.NewDeps(t), ns: ns, pool: "sw-" + ns}
	s := netapitest.Subnet(ns, "s", "n", "10.0.1.0/24")
	api.Create(t, netapitest.Network(ns, "n", "10.0.0.0/16"), s)
	s.Status.OVNName = e.pool
	require.NoError(t, api.Client.Status().Update(context.Background(), s))
	require.NoError(t, e.f.OVN.CreateBareLogicalSwitch(e.pool))
	e.f.Addresses.Add(e.pool, address)
	return e
}

func (e *env) run() { e.api.Run(e.t, e.f.Deps, privateip.Setup) }

// port is the switch port of a pod or a virtual machine, with port security.
func (e *env) port(name, ip string) string {
	e.t.Helper()
	port := name + "." + e.ns
	mac := "00:00:00:00:00:" + ip[len(ip)-2:]
	require.NoError(e.t, e.f.OVN.CreateBareLogicalSwitchPort(e.pool, port, ip, mac))
	require.NoError(e.t, e.f.OVN.SetLogicalSwitchPortExternalIDs(port, map[string]string{"pod": e.ns + "/" + name}))
	require.NoError(e.t, e.f.OVN.SetLogicalSwitchPortSecurity(true, port, mac, ip, ""))
	return port
}

func (e *env) pod(name string, owners ...metav1.OwnerReference) {
	e.t.Helper()
	e.api.Create(e.t, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: e.ns, Name: name, OwnerReferences: owners},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "i"}}},
	})
}

func (e *env) create(holders ...netv1.WorkloadRef) *netv1.PrivateIP {
	e.t.Helper()
	pip := netapitest.PrivateIP(e.ns, "v", "s")
	pip.Spec.Holders = holders
	e.api.Create(e.t, pip)
	return pip
}

func (e *env) ready(pip *netv1.PrivateIP) {
	e.t.Helper()
	e.api.Eventually(e.t, pip, func() bool {
		c := meta.FindStatusCondition(pip.Status.Conditions, netv1.ConditionReady)
		return c != nil && c.Status == metav1.ConditionTrue && c.ObservedGeneration == pip.Generation
	})
}

func (e *env) virtualPorts() []ovnnb.LogicalSwitchPort {
	e.t.Helper()
	ports, err := e.f.OVN.ListLogicalSwitchPorts(false, map[string]string{"ls": e.pool}, func(lsp *ovnnb.LogicalSwitchPort) bool {
		return lsp.Type == "virtual"
	})
	require.NoError(e.t, err)
	return ports
}

func (e *env) security(port string) []string {
	e.t.Helper()
	lsp, err := e.f.OVN.GetLogicalSwitchPort(port, false)
	require.NoError(e.t, err)
	return strings.Fields(strings.Join(lsp.PortSecurity, " "))
}

func (e *env) eventually(what string, done func() bool) {
	e.t.Helper()
	require.Eventually(e.t, done, waitFor, tick, what)
}

func (e *env) parents(want ...string) func() bool {
	return func() bool {
		ports := e.virtualPorts()
		return len(ports) == 1 && ports[0].Options["virtual-parents"] == strings.Join(want, ",")
	}
}

func pod(name string) netv1.WorkloadRef {
	return netv1.WorkloadRef{Kind: netv1.WorkloadPod, Name: name}
}

func TestClaimWithoutHolders(t *testing.T) {
	e := newEnv(t)
	e.run()
	pip := e.create()
	e.ready(pip)

	require.Equal(t, []string{address}, pip.Status.Addresses)
	require.NotEmpty(t, pip.Status.MAC)
	require.Contains(t, pip.Finalizers, netv1.Finalizer)
	require.Empty(t, e.virtualPorts())
	claim, ok := e.f.Addresses.Held(e.pool, "PrivateIP/"+e.ns+"/v")
	require.True(t, ok)
	require.Equal(t, []string{address}, claim.Addresses)
}

func TestHolders(t *testing.T) {
	e := newEnv(t)
	a, b, c := e.port("a", "10.0.1.21"), e.port("b", "10.0.1.22"), e.port("c", "10.0.1.23")
	for _, name := range []string{"a", "b", "c"} {
		e.pod(name)
	}
	e.run()
	pip := e.create(pod("a"), pod("b"))
	e.ready(pip)

	ports := e.virtualPorts()
	require.Len(t, ports, 1)
	require.Equal(t, address, ports[0].Options["virtual-ip"])
	require.Equal(t, a+","+b, ports[0].Options["virtual-parents"])
	require.Equal(t, netapi.Owner{Kind: "PrivateIP", Namespace: e.ns, Name: "v", UID: pip.UID}.Value(netapi.WriterPrivateIP), ports[0].ExternalIDs[netapi.OwnerKey])
	require.Contains(t, e.security(a), address)
	require.Contains(t, e.security(a), "10.0.1.21")
	require.Contains(t, e.security(b), address)
	require.NotContains(t, e.security(c), address)

	pip.Spec.Holders = []netv1.WorkloadRef{pod("b")}
	require.NoError(t, e.api.Client.Update(context.Background(), pip))
	e.eventually("a lets go", func() bool { return e.parents(b)() && !slices.Contains(e.security(a), address) })
	require.Contains(t, e.security(a), "10.0.1.21")
	require.Contains(t, e.security(b), address)

	require.NoError(t, e.api.Client.Patch(context.Background(), pip, client.RawPatch("application/merge-patch+json", []byte(`{"spec":{"holders":null}}`))))
	e.eventually("no port", func() bool { return len(e.virtualPorts()) == 0 && !slices.Contains(e.security(b), address) })

	require.NoError(t, e.api.Client.Delete(context.Background(), pip))
	e.eventually("released", func() bool {
		_, held := e.f.Addresses.Held(e.pool, "PrivateIP/"+e.ns+"/v")
		return !held && k8serrors.IsNotFound(e.api.Client.Get(context.Background(), client.ObjectKeyFromObject(pip), pip))
	})
}

func TestDelete(t *testing.T) {
	e := newEnv(t)
	a := e.port("a", "10.0.1.21")
	e.pod("a")
	e.run()
	pip := e.create(pod("a"))
	e.ready(pip)

	require.NoError(t, e.api.Client.Delete(context.Background(), pip))
	e.eventually("gone", func() bool {
		return len(e.virtualPorts()) == 0 && !slices.Contains(e.security(a), address) &&
			k8serrors.IsNotFound(e.api.Client.Get(context.Background(), client.ObjectKeyFromObject(pip), pip))
	})
	_, held := e.f.Addresses.Held(e.pool, "PrivateIP/"+e.ns+"/v")
	require.False(t, held)
}

// The engine adds the port of a holder after the PrivateIP may be there already.
func TestHolderPortAppearsLater(t *testing.T) {
	e := newEnv(t)
	e.run()
	pip := e.create(pod("a"))
	e.ready(pip)

	a := e.port("a", "10.0.1.21")
	e.pod("a")
	e.eventually("a is a parent", e.parents(a))
	require.Contains(t, e.security(a), address)
}

// The ports of a virtual machine are named after it, not after its launcher pod.
func TestVirtualMachineHolder(t *testing.T) {
	e := newEnv(t)
	vm := e.port("vm1", "10.0.1.21")
	e.pod("virt-launcher-vm1-x", metav1.OwnerReference{APIVersion: "kubevirt.io/v1", Kind: "VirtualMachineInstance", Name: "vm1", UID: "u"})
	e.run()
	pip := e.create(netv1.WorkloadRef{Kind: netv1.WorkloadVirtualMachine, Name: "vm1"})
	e.ready(pip)
	e.eventually("vm1 is a parent", e.parents(vm))
}

func TestAdoptVirtualPort(t *testing.T) {
	e := newEnv(t)
	a := e.port("a", "10.0.1.21")
	e.pod("a")
	require.NoError(t, e.f.OVN.CreateVirtualLogicalSwitchPort("db-vip", e.pool, address))
	require.NoError(t, e.f.OVN.SetVirtualLogicalSwitchPortVirtualParents("db-vip", a))
	before := e.virtualPorts()
	e.run()
	pip := e.create(pod("a"))
	e.ready(pip)

	ports := e.virtualPorts()
	require.Len(t, ports, 1)
	require.Equal(t, before[0].UUID, ports[0].UUID)
	require.Contains(t, ports[0].ExternalIDs[netapi.OwnerKey], "privateip/PrivateIP/"+e.ns+"/v/")
}

func TestSubnetVipIsNotTaken(t *testing.T) {
	e := newEnv(t)
	e.port("a", "10.0.1.21")
	e.pod("a")
	require.NoError(t, e.f.OVN.CreateVirtualLogicalSwitchPorts(e.pool, address))
	e.run()
	pip := e.create(pod("a"))

	e.api.Eventually(t, pip, func() bool {
		c := meta.FindStatusCondition(pip.Status.Conditions, netv1.ConditionReady)
		return c != nil && c.Reason == netv1.ReasonConflict
	})
	ports := e.virtualPorts()
	require.Len(t, ports, 1)
	require.NotContains(t, ports[0].ExternalIDs, netapi.OwnerKey)
	// A refused PrivateIP grants and claims nothing.
	require.Empty(t, pip.Status.Addresses)
	require.Empty(t, pip.Status.MAC)
	_, held := e.f.Addresses.Held(e.pool, "PrivateIP/"+e.ns+"/v")
	require.False(t, held)
	got, err := privateip.PortVIPs(context.Background(), e.api.Client, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: e.ns, Name: "a"}})
	require.NoError(t, err)
	require.Empty(t, got)
}

// The engine wrote the address from PortVIPs, and spec.vips takes it before a port exists:
// the holders lose it, but not those that ask for it themselves.
func TestRefusalRevokes(t *testing.T) {
	e := newEnv(t)
	a, b := e.port("a", "10.0.1.21"), e.port("b", "10.0.1.22")
	e.pod("a")
	e.api.Create(t, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: e.ns, Name: "b", Annotations: map[string]string{"ovn.cloudyfolks.io/port_vips": address}},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "i"}}},
	})
	require.NoError(t, e.f.OVN.SetLogicalSwitchPortSecurity(true, a, "00:00:00:00:00:21", "10.0.1.21", address))
	require.NoError(t, e.f.OVN.SetLogicalSwitchPortSecurity(true, b, "00:00:00:00:00:22", "10.0.1.22", address))
	require.NoError(t, e.f.OVN.CreateVirtualLogicalSwitchPorts(e.pool, address))
	e.run()
	e.create(pod("a"), pod("b"))

	e.eventually("a loses it", func() bool { return !slices.Contains(e.security(a), address) })
	require.Contains(t, e.security(a), "10.0.1.21")
	require.Contains(t, e.security(b), address)
}

func TestDeleteRevokesWithoutPort(t *testing.T) {
	e := newEnv(t)
	a := e.port("a", "10.0.1.21")
	e.pod("a")
	e.run()
	pip := e.create(pod("a"))
	e.ready(pip)

	// As after a port that somebody else removed, while the engine granted the address.
	require.NoError(t, e.f.OVN.DeleteLogicalSwitchPort("pip:"+e.ns+":v"))
	require.NoError(t, e.api.Client.Delete(context.Background(), pip))
	e.eventually("revoked", func() bool {
		return !slices.Contains(e.security(a), address) &&
			k8serrors.IsNotFound(e.api.Client.Get(context.Background(), client.ObjectKeyFromObject(pip), pip))
	})
}

// What comes later does not take an address from the PrivateIP that has it.
func TestProgrammedAddressStays(t *testing.T) {
	e := newEnv(t)
	a := e.port("a", "10.0.1.21")
	e.pod("a")
	e.run()
	pip := e.create(pod("a"))
	e.ready(pip)
	require.NoError(t, e.f.OVN.CreateVirtualLogicalSwitchPorts(e.pool, address))

	pip.Spec.Holders = []netv1.WorkloadRef{pod("a"), pod("b")}
	require.NoError(t, e.api.Client.Update(context.Background(), pip))
	e.ready(pip)
	require.Equal(t, []string{address}, pip.Status.Addresses)
	require.Contains(t, e.security(a), address)
}

func TestRefusals(t *testing.T) {
	e := newEnv(t)
	e.run()
	outside := netapitest.PrivateIP(e.ns, "outside", "s")
	outside.Spec.Address = "10.0.2.1"
	missing := netapitest.PrivateIP(e.ns, "missing", "nope")
	e.api.Create(t, outside, missing)

	for pip, reason := range map[*netv1.PrivateIP]string{outside: netv1.ReasonInvalid, missing: netv1.ReasonRefNotFound} {
		e.api.Eventually(t, pip, func() bool {
			c := meta.FindStatusCondition(pip.Status.Conditions, netv1.ConditionAccepted)
			return c != nil && c.Status == metav1.ConditionFalse && c.Reason == reason
		})
		require.Empty(t, pip.Status.Addresses)
	}
}

func TestDryRun(t *testing.T) {
	e := newEnv(t)
	a := e.port("a", "10.0.1.21")
	e.pod("a")
	cfg := netapi.DefaultConfig()
	cfg.DryRun = true
	e.f.SetConfig(cfg)
	e.run()
	pip := e.create(pod("a"))

	e.api.Eventually(t, pip, func() bool {
		c := meta.FindStatusCondition(pip.Status.Conditions, netv1.ConditionReady)
		return c != nil && c.Reason == netv1.ReasonPending
	})
	require.Empty(t, e.virtualPorts())
	require.NotContains(t, e.security(a), address)
}

// A finalizer removed by force leaves a port, which goes when the controller starts.
func TestSweepOrphans(t *testing.T) {
	e := newEnv(t)
	a := e.port("a", "10.0.1.21")
	require.NoError(t, e.f.OVN.CreateVirtualLogicalSwitchPort("orphan", e.pool, address))
	require.NoError(t, e.f.OVN.SetVirtualLogicalSwitchPortVirtualParents("orphan", a))
	owner := netapi.Owner{Kind: "PrivateIP", Namespace: e.ns, Name: "gone", UID: "u"}
	require.NoError(t, e.f.OVN.SetLogicalSwitchPortExternalIDs("orphan", owner.ExternalIDs(netapi.WriterPrivateIP)))
	require.NoError(t, e.f.OVN.SetLogicalSwitchPortSecurity(true, a, "00:00:00:00:00:21", "10.0.1.21", address))
	e.run()

	e.eventually("swept", func() bool { return len(e.virtualPorts()) == 0 && !slices.Contains(e.security(a), address) })
}

func TestRestoreAndPortVIPs(t *testing.T) {
	e := newEnv(t)
	e.run()
	pip := e.create(pod("a"), netv1.WorkloadRef{Kind: netv1.WorkloadVirtualMachine, Name: "vm1"})
	e.ready(pip)

	var claims []netapi.Claim
	for _, restore := range netapi.Restorers() {
		got, err := restore(context.Background(), e.api.Client)
		require.NoError(t, err)
		claims = append(claims, got...)
	}
	require.Contains(t, claims, netapi.Claim{Pool: e.pool, Key: "PrivateIP/" + e.ns + "/v", Addresses: []string{address}, MAC: pip.Status.MAC})

	for name, p := range map[string]*corev1.Pod{
		"pod": {ObjectMeta: metav1.ObjectMeta{Namespace: e.ns, Name: "a"}},
		"vm": {ObjectMeta: metav1.ObjectMeta{Namespace: e.ns, Name: "virt-launcher-vm1-x", OwnerReferences: []metav1.OwnerReference{
			{APIVersion: "kubevirt.io/v1", Kind: "VirtualMachineInstance", Name: "vm1"},
		}}},
	} {
		got, err := privateip.PortVIPs(context.Background(), e.api.Client, p)
		require.NoError(t, err, name)
		require.Equal(t, map[string][]string{e.pool: {address}}, got, name)
	}
	got, err := privateip.PortVIPs(context.Background(), e.api.Client, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: e.ns, Name: "other"}})
	require.NoError(t, err)
	require.Empty(t, got)
}

// The converter writes the addresses before any controller reconciles. A rewrite of port
// security in between must not take them from the holders.
func TestPortVIPsOfAConvertedPrivateIP(t *testing.T) {
	e := newEnv(t)
	pip := e.create(pod("a"))
	pip.Status.Addresses = []string{address}
	require.NoError(t, e.api.Client.Status().Update(context.Background(), pip))
	holder := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: e.ns, Name: "a"}}

	got, err := privateip.PortVIPs(context.Background(), e.api.Client, holder)
	require.NoError(t, err)
	require.Equal(t, map[string][]string{e.pool: {address}}, got)

	netapi.Refuse(&pip.Status.Status, pip.Generation, netv1.ReasonConflict, "taken")
	require.NoError(t, e.api.Client.Status().Update(context.Background(), pip))
	got, err = privateip.PortVIPs(context.Background(), e.api.Client, holder)
	require.NoError(t, err)
	require.Empty(t, got)
}

func TestHandoffRejectsVirtualPorts(t *testing.T) {
	e := newEnv(t)
	t.Setenv("FABRIC_HANDOFF_TRANSIT_SWITCH", e.pool)
	e.run()
	pip := e.create(pod("web"))
	e.api.Eventually(t, pip, func() bool {
		c := meta.FindStatusCondition(pip.Status.Conditions, netv1.ConditionAccepted)
		return c != nil && c.Status == metav1.ConditionFalse && c.Reason == netv1.ReasonNotPermitted
	})
	require.Empty(t, pip.Status.Addresses)
	require.Empty(t, e.virtualPorts())
}
