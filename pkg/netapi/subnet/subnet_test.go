package subnet_test

import (
	"context"
	"fmt"
	"net/netip"
	"slices"
	"sync"
	"testing"
	"time"

	nadv1 "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/feature/rangepolicy"
	"github.com/cloudyfolks-io/fabric/pkg/internal"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/netapitest"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/subnet"
	"github.com/cloudyfolks-io/fabric/pkg/ovs"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

func TestMain(m *testing.M) { netapitest.Main(m) }

// libraries stands in for the packages of other owners. Its range policy refuses what
// the contract of rangepolicy.Check says.
type libraries struct {
	mu       sync.Mutex
	isolated map[string]isolation
	checked  map[netip.Prefix]int
}

// checks counts the reconciles that came to the range policy with this range.
func (l *libraries) checks(cidr string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.checked[netip.MustParsePrefix(cidr)]
}

type isolation struct {
	owner      netapi.Owner
	gateways   []netip.Addr
	exceptions netv1.IsolationExceptions
}

func (l *libraries) of(name string) (isolation, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	i, ok := l.isolated[name]
	return i, ok
}

func (l *libraries) setup() subnet.Libraries {
	return subnet.Libraries{
		CheckRange: func(cidr netip.Prefix, p rangepolicy.Policy, others []rangepolicy.Named) *netapi.Refusal {
			l.mu.Lock()
			if l.checked == nil {
				l.checked = map[netip.Prefix]int{}
			}
			l.checked[cidr]++
			l.mu.Unlock()
			for _, r := range p.Reserved {
				if r.Overlaps(cidr) {
					return &netapi.Refusal{Reason: netv1.ReasonCIDRReserved, Message: r.String()}
				}
			}
			if len(p.Allowed) != 0 && !slices.ContainsFunc(p.Allowed, func(a netip.Prefix) bool { return a.Overlaps(cidr) }) {
				return &netapi.Refusal{Reason: netv1.ReasonCIDROutsideAllowed, Message: cidr.String()}
			}
			for _, o := range others {
				if o.CIDR.Overlaps(cidr) {
					return &netapi.Refusal{Reason: netv1.ReasonCIDROverlap, Message: o.Name}
				}
			}
			return nil
		},
		SyncIsolation: func(_ ovs.NbClient, owner netapi.Owner, name string, gateways []netip.Addr, e netv1.IsolationExceptions) error {
			l.mu.Lock()
			defer l.mu.Unlock()
			if l.isolated == nil {
				l.isolated = map[string]isolation{}
			}
			l.isolated[name] = isolation{owner, gateways, e}
			return nil
		},
		DeleteIsolation: func(_ ovs.NbClient, _ netapi.Owner, name string) error {
			l.mu.Lock()
			defer l.mu.Unlock()
			delete(l.isolated, name)
			return nil
		},
		ConfigureIPv6: func(*fabricv1.SubnetSpec) error { return netapi.NotBuilt("ipv6.ConfigureRecord") },
	}
}

type harness struct {
	*netapitest.API
	f    *netapitest.Fixture
	libs *libraries
	ns   string
}

// start runs the controller with a Network "n" of 10.0.0.0/16 whose router is there.
func start(t *testing.T) *harness {
	t.Helper()
	api := netapitest.Start(t)
	h := &harness{API: api, f: netapitest.NewDeps(t), libs: &libraries{}, ns: api.Namespace(t)}
	api.Run(t, h.f.Deps, subnet.SetupWith(h.libs.setup()))
	h.network(t, h.ns, "n", "10.0.0.0/16")
	return h
}

func (h *harness) network(t *testing.T, namespace, name string, cidrs ...string) *netv1.Network {
	t.Helper()
	n := netapitest.Network(namespace, name, cidrs...)
	h.Create(t, n)
	n.Status.OVNName = netv1.NetworkRecordName(namespace, name)
	n.Status.AcceptedCIDRs = cidrs
	require.NoError(t, h.Client.Status().Update(context.Background(), n))
	return n
}

func accepted(s *netv1.Subnet) *metav1.Condition {
	return meta.FindStatusCondition(s.Status.Conditions, netv1.ConditionAccepted)
}

// refused waits until the Subnet is refused for this reason and checks that it has no record.
func (h *harness) refused(t *testing.T, s *netv1.Subnet, reason string) {
	t.Helper()
	h.Eventually(t, s, func() bool { c := accepted(s); return c != nil && c.Reason == reason })
	require.Empty(t, s.Status.OVNName)
	err := h.Client.Get(context.Background(), client.ObjectKey{Name: netv1.RecordName(s.Namespace, s.Name)}, &fabricv1.Subnet{})
	require.True(t, k8serrors.IsNotFound(err), "record of a refused Subnet: %v", err)
}

func (h *harness) record(t *testing.T, name string) *fabricv1.Subnet {
	t.Helper()
	r := &fabricv1.Subnet{ObjectMeta: metav1.ObjectMeta{Name: name}}
	h.Eventually(t, r, func() bool { return true })
	return r
}

// engine does what the engine does for a record: the switch, the counters and Ready.
func (h *harness) engine(t *testing.T, name string, used, available int64) {
	t.Helper()
	exists, err := h.f.OVN.LogicalSwitchExists(name)
	require.NoError(t, err)
	if !exists {
		require.NoError(t, h.f.OVN.CreateBareLogicalSwitch(name))
	}
	r := h.record(t, name)
	r.Status.V4UsingIPs, r.Status.V4AvailableIPs = internal.NewBigInt(used), internal.NewBigInt(available)
	r.Status.Conditions = []fabricv1.Condition{{Type: fabricv1.Ready, Status: corev1.ConditionTrue, LastTransitionTime: metav1.Now(), LastUpdateTime: metav1.Now()}}
	require.NoError(t, h.Client.Status().Update(context.Background(), r))
}

func (h *harness) update(t *testing.T, s *netv1.Subnet, change func()) {
	t.Helper()
	require.Eventually(t, func() bool {
		if h.Client.Get(context.Background(), client.ObjectKeyFromObject(s), s) != nil {
			return false
		}
		change()
		return h.Client.Update(context.Background(), s) == nil
	}, 5*time.Second, 50*time.Millisecond)
}

func ready(s *netv1.Subnet) bool {
	return meta.IsStatusConditionTrue(s.Status.Conditions, netv1.ConditionReady)
}

func TestSubnet(t *testing.T) {
	h := start(t)
	cfg := netapi.DefaultConfig()
	cfg.DefaultSubnetMTU, cfg.DefaultDNSServers = 1400, []string{"1.1.1.1", "8.8.8.8"}
	h.f.SetConfig(cfg)

	s := netapitest.Subnet(h.ns, "s", "n", "10.0.1.0/24")
	s.Spec.DHCP = &netv1.DHCP{Enabled: true}
	s.Spec.ExcludeIPs = []string{"10.0.1.20..10.0.1.30", "10.0.1.25..10.0.1.40", "10.0.1.9"}
	h.Create(t, s)
	name := netv1.RecordName(h.ns, "s")
	h.Eventually(t, s, func() bool { return s.Status.OVNName == name })
	require.False(t, ready(s), "ready before the engine made the switch")

	r := h.record(t, name)
	require.Equal(t, netv1.NetworkRecordName(h.ns, "n"), r.Spec.Vpc)
	require.Equal(t, "10.0.1.0/24", r.Spec.CIDRBlock)
	require.Equal(t, "10.0.1.1", r.Spec.Gateway)
	require.Equal(t, []string{"10.0.1.1", "10.0.1.20..10.0.1.40", "10.0.1.9"}, r.Spec.ExcludeIps)
	require.True(t, r.Spec.EnableDHCP)
	require.Equal(t, "mtu=1400,dns_server=1.1.1.1;8.8.8.8", r.Spec.DHCPv4Options)
	require.EqualValues(t, 1400, r.Spec.Mtu)
	require.Equal(t, "s."+h.ns+".fabric", r.Spec.Provider)
	require.Equal(t, string(s.UID), r.Labels[netv1.LabelOwnerUID])

	nad := &nadv1.NetworkAttachmentDefinition{ObjectMeta: metav1.ObjectMeta{Namespace: h.ns, Name: "s"}}
	h.Eventually(t, nad, func() bool { return true })
	require.JSONEq(t, fmt.Sprintf(`{"cniVersion":"0.3.0","type":"fabric","server_socket":"/run/openvswitch/fabric-daemon.sock","provider":"s.%s.fabric"}`, h.ns), nad.Spec.Config)

	h.engine(t, name, 3, 200)
	h.Eventually(t, s, func() bool { return ready(s) })
	require.Equal(t, "s", s.Status.Attachment)
	require.Equal(t, []netv1.AddressUsage{{Family: "IPv4", Total: 203, Used: 3}}, s.Status.Addresses)
	_, isolated := h.libs.of(name)
	require.False(t, isolated)

	h.update(t, s, func() { s.Spec.DHCP = &netv1.DHCP{MTU: 1300}; s.Spec.Gateway = "10.0.1.254" })
	h.Eventually(t, r, func() bool { return r.Spec.Mtu == 1300 && !r.Spec.EnableDHCP })
	require.Empty(t, r.Spec.DHCPv4Options)
	require.Equal(t, "10.0.1.254", r.Spec.Gateway)
}

func TestRefusals(t *testing.T) {
	h := start(t)
	cfg := netapi.DefaultConfig()
	cfg.ReservedCIDRs = []string{"10.0.9.0/24"}
	cfg.SubnetAllowedRanges = []string{"10.0.0.0/20"}
	h.f.SetConfig(cfg)

	for name, c := range map[string]struct {
		change func(*netv1.Subnet)
		reason string
	}{
		"no-network":  {func(s *netv1.Subnet) { s.Spec.NetworkRef.Name = "none" }, netv1.ReasonRefNotFound},
		"outside":     {func(s *netv1.Subnet) { s.Spec.CIDRs = []string{"10.1.0.0/24"} }, netv1.ReasonInvalid},
		"reserved":    {func(s *netv1.Subnet) { s.Spec.CIDRs = []string{"10.0.9.0/24"} }, netv1.ReasonCIDRReserved},
		"not-allowed": {func(s *netv1.Subnet) { s.Spec.CIDRs = []string{"10.0.32.0/24"} }, netv1.ReasonCIDROutsideAllowed},
		"excluded":    {func(s *netv1.Subnet) { s.Spec.ExcludeIPs = []string{"10.0.3.1"} }, netv1.ReasonInvalid},
		"no-zone":     {func(s *netv1.Subnet) { s.Spec.DNSZoneRefs = []netv1.LocalRef{{Name: "z"}} }, netv1.ReasonRefNotFound},
	} {
		s := netapitest.Subnet(h.ns, name, "n", "10.0.2.0/24")
		c.change(s)
		h.Create(t, s)
		h.refused(t, s, c.reason)
		require.NoError(t, h.Client.Delete(context.Background(), s))
	}

	// A DNSZone that appears accepts the Subnet.
	s := netapitest.Subnet(h.ns, "zoned", "n", "10.0.3.0/24")
	s.Spec.DNSZoneRefs = []netv1.LocalRef{{Name: "z"}}
	h.Create(t, s)
	h.refused(t, s, netv1.ReasonRefNotFound)
	h.Create(t, netapitest.DNSZone(h.ns, "z", "example.internal"))
	h.Eventually(t, s, func() bool { return s.Status.OVNName != "" })
}

func TestOverlapOlderWins(t *testing.T) {
	h := start(t)
	first := netapitest.Subnet(h.ns, "first", "n", "10.0.1.0/24")
	h.Create(t, first)
	h.Eventually(t, first, func() bool { return first.Status.OVNName != "" })
	second := netapitest.Subnet(h.ns, "second", "n", "10.0.1.128/25")
	h.Create(t, second)
	h.refused(t, second, netv1.ReasonCIDROverlap)

	require.NoError(t, h.Client.Delete(context.Background(), first))
	h.Eventually(t, second, func() bool { return second.Status.OVNName != "" })
}

func TestCountersDoNotWakeSiblings(t *testing.T) {
	h := start(t)
	first := netapitest.Subnet(h.ns, "first", "n", "10.0.1.0/24")
	h.Create(t, first)
	name := netv1.RecordName(h.ns, "first")
	h.engine(t, name, 0, 200)
	h.Eventually(t, first, func() bool { return ready(first) })
	// A refused Subnet comes back only by events, or after resync.
	second := netapitest.Subnet(h.ns, "second", "n", "10.0.1.128/25")
	h.Create(t, second)
	h.refused(t, second, netv1.ReasonCIDROverlap)

	var before int
	require.Eventually(t, func() bool {
		last := before
		before = h.libs.checks("10.0.1.128/25")
		return before == last
	}, 10*time.Second, 500*time.Millisecond)

	h.engine(t, name, 7, 193)
	h.Eventually(t, first, func() bool { return len(first.Status.Addresses) == 1 && first.Status.Addresses[0].Used == 7 })
	require.Never(t, func() bool { return h.libs.checks("10.0.1.128/25") != before }, time.Second, 50*time.Millisecond)
}

func TestPermission(t *testing.T) {
	h := start(t)
	ctx := context.Background()
	other := h.Namespace(t)
	s := netapitest.Subnet(other, "s", "n", "10.0.1.0/24")
	s.Spec.NetworkRef.Namespace = h.ns
	h.Create(t, s)
	h.refused(t, s, netv1.ReasonNotPermitted)

	n := &netv1.Network{}
	require.NoError(t, h.Client.Get(ctx, client.ObjectKey{Namespace: h.ns, Name: "n"}, n))
	n.Spec.AllowedNamespaces = netv1.AllowedNamespaces{From: netv1.NamespacesFromSelector, Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"team": h.ns}}}
	require.NoError(t, h.Client.Update(ctx, n))
	ns := &corev1.Namespace{}
	require.NoError(t, h.Client.Get(ctx, client.ObjectKey{Name: other}, ns))
	ns.Labels["team"] = h.ns
	require.NoError(t, h.Client.Update(ctx, ns))
	h.Eventually(t, s, func() bool { return s.Status.OVNName != "" })
}

func TestIsolated(t *testing.T) {
	h := start(t)
	s := netapitest.Subnet(h.ns, "s", "n", "10.0.1.0/24")
	s.Spec.Isolated = true
	s.Spec.IsolationExceptions = &netv1.IsolationExceptions{From: []string{"192.0.2.0/24"}}
	h.Create(t, s)
	name := netv1.RecordName(h.ns, "s")
	h.engine(t, name, 0, 200)
	h.Eventually(t, s, func() bool { return ready(s) })
	got, ok := h.libs.of(name)
	require.True(t, ok, "Ready without isolation")
	require.Equal(t, netapi.Owner{Kind: "Subnet", Namespace: h.ns, Name: "s", UID: s.UID}, got.owner)
	require.Equal(t, []netip.Addr{netip.MustParseAddr("10.0.1.1")}, got.gateways)
	require.Equal(t, []string{"192.0.2.0/24"}, got.exceptions.From)

	h.update(t, s, func() { s.Spec.Isolated, s.Spec.IsolationExceptions = false, nil })
	require.Eventually(t, func() bool { _, ok := h.libs.of(name); return !ok }, 5*time.Second, 50*time.Millisecond)
}

func TestDeleteLetsTheEngineReleaseTheHealthCheckSource(t *testing.T) {
	h := start(t)
	ctx := context.Background()
	s := netapitest.Subnet(h.ns, "checked", "n", "10.0.1.0/24")
	h.Create(t, s)
	name := netv1.RecordName(h.ns, s.Name)
	h.engine(t, name, 1, 200)
	h.Eventually(t, s, func() bool { return ready(s) })
	record := h.record(t, name)
	before := record.DeepCopy()
	metav1.SetMetaDataAnnotation(&record.ObjectMeta, util.HealthCheckSourceAnnotation, "10.0.1.6")
	require.NoError(t, h.Client.Patch(ctx, record, client.MergeFrom(before)))

	// The engine's asynchronous counter does not yet include this pod.
	ip := &fabricv1.IP{
		ObjectMeta: metav1.ObjectMeta{Name: "pod." + h.ns},
		Spec:       fabricv1.IPSpec{Subnet: name, PodName: "pod", Namespace: h.ns},
	}
	h.Create(t, ip)
	require.NoError(t, h.Client.Delete(ctx, s))
	h.Eventually(t, s, func() bool {
		c := meta.FindStatusCondition(s.Status.Conditions, netv1.ConditionReady)
		return c != nil && c.Reason == netv1.ReasonInUse
	})
	h.record(t, name)
	require.NoError(t, h.Client.Delete(ctx, ip))
	require.Eventually(t, func() bool {
		return k8serrors.IsNotFound(h.Client.Get(ctx, client.ObjectKeyFromObject(record), record))
	}, 20*time.Second, 100*time.Millisecond, "the engine releases its health check source only when its record is deleted")
}

func TestDeleteWaitsForAddresses(t *testing.T) {
	h := start(t)
	ctx := context.Background()
	s := netapitest.Subnet(h.ns, "s", "n", "10.0.1.0/24")
	h.Create(t, s)
	name := netv1.RecordName(h.ns, "s")
	h.engine(t, name, 0, 200)
	h.Eventually(t, s, func() bool { return ready(s) })
	ip := &fabricv1.IP{
		ObjectMeta: metav1.ObjectMeta{Name: "pod." + h.ns},
		Spec:       fabricv1.IPSpec{Subnet: name, PodName: "pod", Namespace: h.ns},
	}
	h.Create(t, ip)

	require.NoError(t, h.Client.Delete(ctx, s))
	h.Eventually(t, s, func() bool {
		c := meta.FindStatusCondition(s.Status.Conditions, netv1.ConditionReady)
		return c != nil && c.Reason == netv1.ReasonInUse
	})
	h.record(t, name)

	require.NoError(t, h.Client.Delete(ctx, ip))
	for _, obj := range []client.Object{s, &fabricv1.Subnet{ObjectMeta: metav1.ObjectMeta{Name: name}}, &nadv1.NetworkAttachmentDefinition{ObjectMeta: metav1.ObjectMeta{Namespace: h.ns, Name: "s"}}} {
		require.Eventually(t, func() bool {
			return k8serrors.IsNotFound(h.Client.Get(ctx, client.ObjectKeyFromObject(obj), obj))
		}, 20*time.Second, 100*time.Millisecond, "%T is still there", obj)
	}
}

// bedrockRecord is a record and an attachment as the region has them.
func (h *harness) bedrockRecord(t *testing.T, name string) *fabricv1.Subnet {
	t.Helper()
	r := &fabricv1.Subnet{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: fabricv1.SubnetSpec{
			Vpc: netv1.NetworkRecordName(h.ns, "n"), CIDRBlock: "10.0.1.0/24", Gateway: "10.0.1.1", ExcludeIps: []string{"10.0.1.1"},
			Provider: "s." + h.ns + ".fabric", EnableDHCP: true, DHCPv4Options: "mtu=1400", Mtu: 1400,
		},
	}
	h.Create(t, r, &nadv1.NetworkAttachmentDefinition{
		ObjectMeta: metav1.ObjectMeta{Namespace: h.ns, Name: "s"},
		Spec:       nadv1.NetworkAttachmentDefinitionSpec{Config: `{"cniVersion":"0.3.0","type":"fabric","server_socket":"/run/openvswitch/fabric-daemon.sock","provider":"s.` + h.ns + `.fabric"}`},
	})
	return r
}

func adopting(h *harness, record string) *netv1.Subnet {
	s := netapitest.Subnet(h.ns, "s", "n", "10.0.1.0/24")
	s.Annotations = map[string]string{netv1.AnnotationRecordName: record}
	return s
}

func TestAdopt(t *testing.T) {
	h := start(t)
	// The range policy came after the record: the Subnet keeps running.
	cfg := netapi.DefaultConfig()
	cfg.ReservedCIDRs = []string{"10.0.1.0/24"}
	h.f.SetConfig(cfg)
	name := h.ns + "-old"
	r := h.bedrockRecord(t, name)
	// The record excludes less than the object, and one range in two adjacent ones.
	r.Spec.ExcludeIps = []string{"10.0.1.1", "10.0.1.50..10.0.1.60"}
	require.NoError(t, h.Client.Update(context.Background(), r))
	s := adopting(h, name)
	s.Spec.DHCP = &netv1.DHCP{Enabled: true, MTU: 1400}
	s.Spec.ExcludeIPs = []string{"10.0.1.50..10.0.1.55", "10.0.1.56..10.0.1.70"}
	h.Create(t, s)
	h.engine(t, name, 1, 200)
	h.Eventually(t, s, func() bool { return ready(s) })
	require.Equal(t, name, s.Status.OVNName)
	h.Eventually(t, r, func() bool { return r.Labels[netv1.LabelOwnerUID] == string(s.UID) })

	// Once it is the record of the Subnet, the object decides.
	h.update(t, s, func() { s.Spec.DHCP = nil })
	h.Eventually(t, r, func() bool { return !r.Spec.EnableDHCP && r.Spec.DHCPv4Options == "" && r.Spec.Mtu == 0 })
}

func TestAdoptRefusesAChange(t *testing.T) {
	h := start(t)
	ctx := context.Background()
	name := h.ns + "-old"
	r := h.bedrockRecord(t, name)
	r.Spec.Gateway = "10.0.1.254"
	r.Spec.ExcludeIps = []string{"10.0.1.254", "10.0.1.50..10.0.1.60"}
	r.Spec.DHCPv4Options = "mtu=1400,dns_server=10.0.1.53,lease_time=600"
	require.NoError(t, h.Client.Update(ctx, r))
	live := r.Spec

	s := adopting(h, name)
	s.Spec.ExcludeIPs = []string{"10.0.1.50..10.0.1.59"}
	h.Create(t, s)
	h.Eventually(t, s, func() bool { c := accepted(s); return c != nil && c.Reason == netv1.ReasonConflict })
	require.Equal(t, "taking over the record "+name+" would change gateway, excludeIps, enableDHCP, dhcpV4Options, mtu", accepted(s).Message)
	require.Empty(t, s.Status.OVNName)
	h.Eventually(t, r, func() bool { return true })
	require.Equal(t, live, r.Spec)
	require.Empty(t, r.Labels[netv1.LabelOwnerUID])
}

func TestAdoptRefusesAnotherSwitch(t *testing.T) {
	h := start(t)
	name := h.ns + "-old"
	r := h.bedrockRecord(t, name)
	r.Spec.CIDRBlock = "10.0.7.0/24"
	require.NoError(t, h.Client.Update(context.Background(), r))
	s := adopting(h, name)
	h.Create(t, s)
	h.Eventually(t, s, func() bool { c := accepted(s); return c != nil && c.Reason == netv1.ReasonConflict })
	require.Empty(t, s.Status.OVNName)
	h.Eventually(t, r, func() bool { return true })
	require.Empty(t, r.Labels[netv1.LabelOwnerUID])

	require.NoError(t, h.Client.Delete(context.Background(), s))
	require.Eventually(t, func() bool {
		return k8serrors.IsNotFound(h.Client.Get(context.Background(), client.ObjectKeyFromObject(s), s))
	}, 5*time.Second, 50*time.Millisecond)
	h.record(t, name)
}

func TestDryRun(t *testing.T) {
	h := start(t)
	cfg := netapi.DefaultConfig()
	cfg.DryRun, cfg.DefaultSubnetMTU = true, 1400
	h.f.SetConfig(cfg)

	s := netapitest.Subnet(h.ns, "new", "n", "10.0.2.0/24")
	h.Create(t, s)
	h.Eventually(t, s, func() bool {
		c := meta.FindStatusCondition(s.Status.Conditions, netv1.ConditionReady)
		return c != nil && c.Reason == netv1.ReasonNotProgrammed
	})
	require.Empty(t, s.Status.OVNName)
	require.Empty(t, s.Finalizers)
	err := h.Client.Get(context.Background(), client.ObjectKey{Name: netv1.RecordName(h.ns, "new")}, &fabricv1.Subnet{})
	require.True(t, k8serrors.IsNotFound(err), "dry run wrote a record: %v", err)

	// An object that matches its record has nothing to report.
	name := h.ns + "-old"
	r := h.bedrockRecord(t, name)
	same := adopting(h, name)
	same.Spec.DHCP = &netv1.DHCP{Enabled: true}
	h.engine(t, name, 1, 200)
	h.Create(t, same)
	h.Eventually(t, same, func() bool { return ready(same) })
	h.Eventually(t, r, func() bool { return true })
	require.Empty(t, r.Labels[netv1.LabelOwnerUID])
}

// A PrivateIP or an IPAllocation releases its claim against the pool of the record.
func TestDeleteWaitsForClaimers(t *testing.T) {
	h := start(t)
	ctx := context.Background()
	balancer := netapitest.LoadBalancer(h.ns, "internal", "")
	balancer.Spec.Frontend = netv1.Frontend{Internal: &netv1.InternalFrontend{SubnetRef: netv1.ObjectRef{Name: "balancer"}}}
	cidrs := map[string]string{"private": "10.0.1.0/24", "allocation": "10.0.2.0/24", "balancer": "10.0.3.0/24"}
	for name, claimer := range map[string]client.Object{
		"private":    netapitest.PrivateIP(h.ns, "held", "private"),
		"allocation": netapitest.IPAllocation(h.ns, "shown", "allocation", "10.0.2.5"),
		"balancer":   balancer,
	} {
		cidr := cidrs[name]
		s := netapitest.Subnet(h.ns, name, "n", cidr)
		h.Create(t, s, claimer)
		record := netv1.RecordName(h.ns, name)
		h.engine(t, record, 0, 200)
		h.Eventually(t, s, func() bool { return ready(s) })

		require.NoError(t, h.Client.Delete(ctx, s))
		h.Eventually(t, s, func() bool {
			c := meta.FindStatusCondition(s.Status.Conditions, netv1.ConditionReady)
			return c != nil && c.Reason == netv1.ReasonInUse
		})
		h.record(t, record)

		require.NoError(t, h.Client.Delete(ctx, claimer))
		require.Eventually(t, func() bool {
			return k8serrors.IsNotFound(h.Client.Get(ctx, client.ObjectKeyFromObject(s), s))
		}, 30*time.Second, 100*time.Millisecond, "%s is still there", name)
	}
}

// The records of an earlier release name the router and the lease time, which the engine
// fills in by itself.
func TestAdoptKeepsTheDHCPOptions(t *testing.T) {
	h := start(t)
	name := h.ns + "-old"
	r := h.bedrockRecord(t, name)
	const options = "router=10.0.1.1,lease_time=3600,mtu=1400"
	require.Eventually(t, func() bool {
		if h.Client.Get(context.Background(), client.ObjectKeyFromObject(r), r) != nil {
			return false
		}
		r.Spec.DHCPv4Options = options
		return h.Client.Update(context.Background(), r) == nil
	}, 10*time.Second, 100*time.Millisecond)
	s := adopting(h, name)
	s.Spec.DHCP = &netv1.DHCP{Enabled: true, MTU: 1400}
	h.Create(t, s)

	h.Eventually(t, r, func() bool { return r.Labels[netv1.LabelOwnerName] == "s" })
	require.Equal(t, options, r.Spec.DHCPv4Options)
}

func TestAdoptKeepsDHCPOnlyMTU(t *testing.T) {
	h := start(t)
	name := h.ns + "-old"
	r := h.bedrockRecord(t, name)
	// As on blue-subnet in the conversion dump, only DHCP specifies an MTU.
	const options = "dns_server={10.240.1.53;10.240.1.54},mtu=1400"
	r.Spec.Mtu, r.Spec.DHCPv4Options = 0, options
	require.NoError(t, h.Client.Update(t.Context(), r))
	h.engine(t, name, 1, 200)

	s := adopting(h, name)
	s.Spec.DHCP = &netv1.DHCP{Enabled: true, MTU: 1400, DNSServers: []string{"10.240.1.53", "10.240.1.54"}}
	h.Create(t, s)
	h.Eventually(t, s, func() bool { return ready(s) })
	h.Eventually(t, r, func() bool { return r.Labels[netv1.LabelOwnerUID] == string(s.UID) })
	require.Zero(t, r.Spec.Mtu)
	require.Equal(t, options, r.Spec.DHCPv4Options)

	// Rewriting the options after adoption must still leave the interface MTU alone.
	h.update(t, s, func() { s.Spec.DHCP.DNSServers = []string{"10.240.1.55"} })
	h.Eventually(t, r, func() bool { return r.Spec.DHCPv4Options == "mtu=1400,dns_server=10.240.1.55" })
	require.Zero(t, r.Spec.Mtu)

	// An explicit change of the public MTU controls both values as usual.
	h.update(t, s, func() { s.Spec.DHCP.MTU = 1300 })
	h.Eventually(t, r, func() bool { return r.Spec.DHCPv4Options == "mtu=1300,dns_server=10.240.1.55" })
	require.EqualValues(t, 1300, r.Spec.Mtu)
}

func TestRangesOfThePlatform(t *testing.T) {
	h := start(t)
	platform := h.Namespace(t)
	cfg := netapi.DefaultConfig()
	cfg.PlatformNamespaces = []string{platform}
	cfg.ReservedCIDRs = []string{"10.0.9.0/24", cfg.TransitCIDR}
	cfg.PlatformCIDRs = []string{"10.0.10.0/24"}
	h.f.SetConfig(cfg)
	external := netapitest.ExternalNetwork(h.ns+"-out", "pn", "10.0.11.0/24", "10.0.11.1")
	h.Create(t, external)
	t.Cleanup(func() { require.NoError(t, client.IgnoreNotFound(h.Client.Delete(context.Background(), external))) })

	for name, cidr := range map[string]string{"reserved": "10.0.9.0/24", "platform": "10.0.10.0/24", "external": "10.0.11.0/25"} {
		s := netapitest.Subnet(h.ns, name, "n", cidr)
		h.Create(t, s)
		h.refused(t, s, netv1.ReasonCIDRReserved)
		require.NoError(t, h.Client.Delete(context.Background(), s))
	}

	h.network(t, platform, "n", "10.0.0.0/16")
	for name, cidr := range map[string]string{"reserved": "10.0.9.0/24", "external": "10.0.11.0/25"} {
		s := netapitest.Subnet(platform, name, "n", cidr)
		h.Create(t, s)
		h.Eventually(t, s, func() bool { return s.Status.OVNName != "" })
	}
}

// The default Subnet of a namespace is bound to it in the record. Another namespace keeps
// its binding, and taking the field away removes only the own one.
func TestDefault(t *testing.T) {
	h := start(t)
	first := netapitest.Subnet(h.ns, "first", "n", "10.0.1.0/24")
	first.Spec.Default = true
	h.Create(t, first)
	name := netv1.RecordName(h.ns, "first")
	h.engine(t, name, 0, 250)
	h.Eventually(t, first, func() bool { return ready(first) })
	r := h.record(t, name)
	h.Eventually(t, r, func() bool { return slices.Equal(r.Spec.Namespaces, []string{h.ns}) })

	nextSecond()
	second := netapitest.Subnet(h.ns, "second", "n", "10.0.2.0/24")
	second.Spec.Default = true
	h.Create(t, second)
	other := netv1.RecordName(h.ns, "second")
	h.engine(t, other, 0, 250)
	h.Eventually(t, second, func() bool {
		c := meta.FindStatusCondition(second.Status.Conditions, netv1.ConditionReady)
		return c != nil && c.Reason == netv1.ReasonConflict
	})
	require.Empty(t, h.record(t, other).Spec.Namespaces)

	// Another writer binds a namespace of its own to the record.
	require.Eventually(t, func() bool {
		r := h.record(t, name)
		r.Spec.Namespaces = []string{h.ns, "other"}
		return h.Client.Update(context.Background(), r) == nil
	}, 5*time.Second, 50*time.Millisecond)
	h.update(t, first, func() { first.Spec.Default = false })
	h.Eventually(t, r, func() bool { return slices.Equal(r.Spec.Namespaces, []string{"other"}) })
	// The younger one is the default now.
	younger := h.record(t, other)
	h.Eventually(t, younger, func() bool { return slices.Equal(younger.Spec.Namespaces, []string{h.ns}) })
	h.Eventually(t, second, func() bool { return ready(second) })

	h.update(t, second, func() { second.Spec.Default = false })
	h.Eventually(t, younger, func() bool { return len(younger.Spec.Namespaces) == 0 })
}

// A binding that no default made stays.
func TestNotDefaultKeepsTheBindingOfTheRecord(t *testing.T) {
	h := start(t)
	s := netapitest.Subnet(h.ns, "s", "n", "10.0.1.0/24")
	h.Create(t, s)
	name := netv1.RecordName(h.ns, "s")
	h.engine(t, name, 0, 250)
	require.Eventually(t, func() bool {
		r := h.record(t, name)
		r.Spec.Namespaces = []string{h.ns}
		return h.Client.Update(context.Background(), r) == nil
	}, 5*time.Second, 50*time.Millisecond)
	h.update(t, s, func() { s.Spec.DHCP = &netv1.DHCP{Enabled: true} })
	r := h.record(t, name)
	h.Eventually(t, r, func() bool { return r.Spec.EnableDHCP })
	require.Equal(t, []string{h.ns}, r.Spec.Namespaces)
}

// nextSecond makes the next object younger: creation times are whole seconds.
func nextSecond() { time.Sleep(1100 * time.Millisecond) }

func TestHandoffRejectsTenantSwitch(t *testing.T) {
	t.Setenv("FABRIC_HANDOFF_EDGE_ROUTER", "public-edge")
	h := start(t)
	s := netapitest.Subnet(h.ns, "inside", "n", "10.0.1.0/24")
	t.Setenv("FABRIC_HANDOFF_DC_SWITCH", netv1.RecordName(h.ns, "inside"))
	h.Create(t, s)
	h.refused(t, s, netv1.ReasonNotPermitted)
	listener := netapitest.Subnet(h.ns, "public-edge-vip-1", "n", "10.0.2.0/24")
	listener.Annotations = map[string]string{netv1.AnnotationRecordName: listener.Name}
	h.Create(t, listener)
	h.refused(t, listener, netv1.ReasonNotPermitted)
}
