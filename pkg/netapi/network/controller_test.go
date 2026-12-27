package network

import (
	"context"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/feature/rangepolicy"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/netapitest"
)

func TestMain(m *testing.M) { netapitest.Main(m) }

type harness struct {
	api *netapitest.API
	f   *netapitest.Fixture
	ns  string
}

// start runs the controller. alloc and rangepolicy are libraries of their own, so the
// tests stand in for them.
func start(t *testing.T, configure ...func(*netapi.Config)) harness {
	t.Helper()
	api := netapitest.Start(t)
	h := harness{api: api, f: netapitest.NewDeps(t), ns: api.Namespace(t)}
	cfg := netapi.DefaultConfig()
	for _, change := range configure {
		change(&cfg)
	}
	h.f.SetConfig(cfg)
	api.Run(t, h.f.Deps, func(mgr manager.Manager, d *netapi.Deps) error {
		r := newReconciler(mgr.GetClient(), mgr.GetAPIReader(), d)
		r.vrf = func(low, high uint32, used map[uint32]bool) (uint32, error) {
			for id := low; id <= high; id++ {
				if !used[id] {
					return id, nil
				}
			}
			return 0, &netapi.Refusal{Reason: netv1.ReasonRangeExhausted}
		}
		r.checkRange = func(cidr netip.Prefix, policy rangepolicy.Policy, _ []rangepolicy.Named) *netapi.Refusal {
			for _, reserved := range policy.Reserved {
				if reserved.Overlaps(cidr) {
					return &netapi.Refusal{Reason: netv1.ReasonCIDRReserved, Message: cidr.String() + " is reserved"}
				}
			}
			return nil
		}
		return add(mgr, r)
	})
	return h
}

func (h harness) record(t *testing.T, network *netv1.Network) *fabricv1.Vpc {
	t.Helper()
	vpc := &fabricv1.Vpc{ObjectMeta: metav1.ObjectMeta{Name: netapi.OVNName(network, "", netv1.NetworkRecordName)}}
	h.api.Eventually(t, vpc, func() bool { return true })
	return vpc
}

// externalNetwork creates a programmed ExternalNetwork and its Subnet record.
func (h harness) externalNetwork(t *testing.T, name, cidr, gateway string, change ...func(*netv1.ExternalNetwork)) *netv1.ExternalNetwork {
	t.Helper()
	external := netapitest.ExternalNetwork(h.ns+"-"+name, "pn", cidr, gateway)
	for _, c := range change {
		c(external)
	}
	record := &fabricv1.Subnet{ObjectMeta: metav1.ObjectMeta{Name: external.Name}, Spec: fabricv1.SubnetSpec{CIDRBlock: cidr, Gateway: gateway}}
	h.api.Create(t, external, record)
	t.Cleanup(func() {
		require.NoError(t, client.IgnoreNotFound(h.api.Client.Delete(context.Background(), external)))
		require.NoError(t, client.IgnoreNotFound(h.api.Client.Delete(context.Background(), record)))
	})
	external.Status.OVNName = external.Name
	require.NoError(t, h.api.Client.Status().Update(context.Background(), external))
	return external
}

// program does for the router what the engine does.
func (h harness) program(t *testing.T, vpc *fabricv1.Vpc, ports map[string]string) {
	t.Helper()
	require.NoError(t, h.f.OVN.CreateLogicalRouter(vpc.Name))
	for subnet, address := range ports {
		require.NoError(t, h.f.OVN.CreateLogicalRouterPort(vpc.Name, vpc.Name+"-"+subnet, "00:00:00:00:00:01", []string{address}))
	}
	require.NoError(t, h.api.Client.Get(context.Background(), client.ObjectKeyFromObject(vpc), vpc))
	vpc.Status.Standby = true
	require.NoError(t, h.api.Client.Status().Update(context.Background(), vpc))
}

func condition(status netv1.Status, conditionType string) metav1.Condition {
	if c := meta.FindStatusCondition(status.Conditions, conditionType); c != nil {
		return *c
	}
	return metav1.Condition{}
}

func (h harness) waitReason(t *testing.T, network *netv1.Network, conditionType, reason string) {
	t.Helper()
	h.api.Eventually(t, network, func() bool { return condition(network.Status.Status, conditionType).Reason == reason })
}

func TestNetworkAndSubnetOfOneName(t *testing.T) {
	h := start(t)
	network := netapitest.Network(h.ns, "default", "10.0.0.0/16")
	h.api.Create(t, network, netapitest.Subnet(h.ns, "default", "default", "10.0.1.0/24"))

	vpc := h.record(t, network)
	require.NotEqual(t, netv1.RecordName(h.ns, "default"), vpc.Name, "the engine refuses a router with the name of its switch")
}

func TestNetworkWritesItsRecord(t *testing.T) {
	h := start(t)
	network := netapitest.Network(h.ns, "n", "10.0.0.0/16")
	network.Spec.StaticRoutes = []netv1.StaticRoute{{CIDR: "192.168.0.0/24", NextHop: "10.0.0.5"}}
	h.api.Create(t, network, netapitest.Subnet(h.ns, "s", "n", "10.0.1.0/24"))

	vpc := h.record(t, network)
	require.Equal(t, "Network", vpc.Labels[netv1.LabelOwnerKind])
	require.Equal(t, h.ns, vpc.Labels[netv1.LabelOwnerNamespace])
	require.False(t, vpc.Spec.EnableExternal, "nothing needs the external network")
	require.Equal(t, "192.168.0.0/24", vpc.Spec.StaticRoutes[0].CIDR)
	h.waitReason(t, network, netv1.ConditionReady, netv1.ReasonPending)

	h.program(t, vpc, nil)
	h.waitReason(t, network, netv1.ConditionReady, netv1.ReasonReady)
	require.Equal(t, vpc.Name, network.Status.OVNName)
	require.Equal(t, netv1.EgressNone, network.Status.Egress)
	require.Zero(t, network.Status.VRFID)
	h.api.Eventually(t, network, func() bool { return len(network.Status.Subnets) == 1 })
	require.Equal(t, netv1.NetworkSubnet{Namespace: h.ns, Name: "s", CIDR: "10.0.1.0/24"}, network.Status.Subnets[0])
}

func TestNetworkAttachesWhenAGatewayNeedsIt(t *testing.T) {
	h := start(t)
	external := h.externalNetwork(t, "public", "203.0.113.0/24", "203.0.113.1", func(e *netv1.ExternalNetwork) { e.Spec.Default = true })
	network := netapitest.Network(h.ns, "n", "10.0.0.0/16")
	h.api.Create(t, network)
	require.False(t, h.record(t, network).Spec.EnableExternal)

	h.api.Create(t, netapitest.ElasticIP(h.ns, "e"), netapitest.InternetGateway(h.ns, "g", "n", "e"))
	vpc := h.record(t, network)
	h.api.Eventually(t, vpc, func() bool { return vpc.Spec.EnableExternal })
	require.Equal(t, []string{external.Name}, vpc.Spec.ExtraExternalSubnets)
	require.Equal(t, "203.0.113.1", vpc.Spec.StaticRoutes[0].NextHopIP)

	h.program(t, vpc, map[string]string{external.Name: "203.0.113.7/24"})
	h.waitReason(t, network, netv1.ConditionReady, netv1.ReasonReady)
	require.Equal(t, []netv1.ExternalAddress{{ExternalNetwork: external.Name, Address: "203.0.113.7", MAC: "00:00:00:00:00:01"}}, network.Status.ExternalAddresses)
}

func TestNetworkAttachesForTheTargetOfAnElasticIP(t *testing.T) {
	h := start(t)
	external := h.externalNetwork(t, "public", "203.0.113.0/24", "203.0.113.1", func(e *netv1.ExternalNetwork) { e.Spec.Default = true })
	network := netapitest.Network(h.ns, "n", "10.0.0.0/16")
	h.api.Create(t, network)
	record := h.record(t, network)

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: h.ns, Name: "p", Annotations: map[string]string{
			"fabric.cloudyfolks.io/logical_router": record.Name,
			"fabric.cloudyfolks.io/ip_address":     "10.0.1.9",
		}},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "i"}}},
	}
	eip := netapitest.ElasticIP(h.ns, "e")
	eip.Spec.Target = &netv1.WorkloadRef{Kind: netv1.WorkloadPod, Name: "p"}
	h.api.Create(t, pod, eip)
	vpc := h.record(t, network)
	h.api.Eventually(t, vpc, func() bool { return vpc.Spec.EnableExternal })
	require.Equal(t, []string{external.Name}, vpc.Spec.ExtraExternalSubnets)

	netapi.Ready(&eip.Status.Status, eip.Generation)
	require.NoError(t, h.api.Client.Status().Update(context.Background(), eip))
	h.api.Eventually(t, network, func() bool { return len(network.Status.DedicatedSources) == 1 })
	require.Equal(t, []string{"10.0.1.9"}, network.Status.DedicatedSources)
}

func TestNetworkRoutesByBGPAndPinsTheVRF(t *testing.T) {
	h := start(t, func(c *netapi.Config) { c.VRFFirst, c.ReservedVRFs = 2000, []uint32{2000} })
	transit := h.externalNetwork(t, "transit", "100.65.0.0/24", "100.65.0.1", func(e *netv1.ExternalNetwork) { e.Spec.Purpose = netv1.PurposeTransit })
	public := netapitest.ExternalNetwork(h.ns+"-bgp", "pn", "203.0.113.0/24", "203.0.113.1")
	public.Spec.Announce, public.Spec.BGPTransitRef = netv1.AnnounceBGP, &netv1.LocalRef{Name: transit.Name}
	h.api.Create(t, public)
	t.Cleanup(func() { require.NoError(t, h.api.Client.Delete(context.Background(), public)) })

	// The FRR agent redistributes this table, so no VRF may have it.
	speaker := netapitest.BGPConfiguration(h.ns+"-speaker", "100.65.0.1")
	speaker.Spec.RedistributeTables = []int64{2001}
	h.api.Create(t, speaker)
	t.Cleanup(func() { require.NoError(t, h.api.Client.Delete(context.Background(), speaker)) })

	network := netapitest.Network(h.ns, "n", "10.0.0.0/16")
	network.Spec.ExternalNetworkRefs = []netv1.LocalRef{{Name: public.Name}}
	h.api.Create(t, network)

	vpc := h.record(t, network)
	require.Equal(t, []string{transit.Name}, vpc.Spec.ExtraExternalSubnets)
	require.True(t, vpc.Spec.EnableBfd)
	id := vpc.Spec.DynamicRouting.VrfID
	require.Greater(t, id, uint32(2001), "2000 is reserved and 2001 redistributed")
	h.api.Eventually(t, network, func() bool { return network.Status.VRFID == int32(id) })

	second := netapitest.Network(h.ns, "second", "10.0.0.0/16")
	second.Spec.ExternalNetworkRefs = network.Spec.ExternalNetworkRefs
	h.api.Create(t, second)
	h.api.Eventually(t, second, func() bool { return second.Status.VRFID > 2000 })
	require.NotEqual(t, network.Status.VRFID, second.Status.VRFID)
}

func TestNetworkAdoptsARecordWithoutACut(t *testing.T) {
	h := start(t)
	external := h.externalNetwork(t, "public", "203.0.113.0/24", "203.0.113.1", func(e *netv1.ExternalNetwork) { e.Spec.Default = true })
	name := h.ns + "-old"
	old := &fabricv1.Vpc{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: fabricv1.VpcSpec{
			Namespaces:           []string{h.ns},
			EnableExternal:       true,
			ExtraExternalSubnets: []string{external.Name},
			StaticRoutes: []*fabricv1.StaticRoute{
				{Policy: fabricv1.PolicyDst, CIDR: "0.0.0.0/0", NextHopIP: "203.0.113.254"},
				{Policy: fabricv1.PolicyDst, CIDR: "192.168.0.0/24", NextHopIP: "10.0.0.5"},
			},
		},
	}
	h.api.Create(t, old)
	network := netapitest.Network(h.ns, "n", "10.0.0.0/16")
	network.Annotations = map[string]string{netv1.AnnotationRecordName: name}
	h.api.Create(t, network)

	vpc := &fabricv1.Vpc{ObjectMeta: metav1.ObjectMeta{Name: name}}
	h.api.Eventually(t, vpc, func() bool { return vpc.Labels[netv1.LabelOwnerName] == "n" && len(vpc.Spec.StaticRoutes) == 1 })
	require.Equal(t, []string{h.ns}, vpc.Spec.Namespaces)
	require.Equal(t, []string{external.Name}, vpc.Spec.ExtraExternalSubnets)
	require.Equal(t, "203.0.113.254", vpc.Spec.StaticRoutes[0].NextHopIP, "the next hop of the record stays")
}

func TestRetainedRangesOnlyApplyToTheAdoptedSwitch(t *testing.T) {
	const retained = "100.70.1.0/24"
	h := start(t, func(cfg *netapi.Config) {
		cfg.ReservedCIDRs = append(cfg.ReservedCIDRs, "100.64.0.0/10")
		cfg.RetainedSubnetCIDRs = []string{retained, cfg.PeeringRange}
	})
	for _, tc := range []struct {
		name, requested, live string
		adopt, allowed        bool
	}{
		{"existing", retained, retained, true, true},
		{"new", retained, "", false, false},
		{"missing-switch", retained, "", true, false},
		{"smaller", retained, "100.70.1.0/25", true, false},
		{"other", "100.70.2.0/24", "100.70.2.0/24", true, false},
		{"router-link", h.f.Deps.Config().PeeringRange, h.f.Deps.Config().PeeringRange, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := netapitest.Network(h.ns, tc.name, tc.requested)
			if tc.adopt {
				router := h.ns + "-" + tc.name
				n.Annotations = map[string]string{netv1.AnnotationRecordName: router}
				h.api.Create(t, &fabricv1.Vpc{ObjectMeta: metav1.ObjectMeta{Name: router}})
				if tc.live != "" {
					s := &fabricv1.Subnet{ObjectMeta: metav1.ObjectMeta{Name: router + "-s"}, Spec: fabricv1.SubnetSpec{Vpc: router, CIDRBlock: tc.live}}
					h.api.Create(t, s)
					t.Cleanup(func() { require.NoError(t, client.IgnoreNotFound(h.api.Client.Delete(context.Background(), s))) })
				}
			}
			h.api.Create(t, n)
			if tc.allowed {
				h.waitReason(t, n, netv1.ConditionAccepted, netv1.ReasonAccepted)
			} else {
				h.waitReason(t, n, netv1.ConditionAccepted, netv1.ReasonCIDRReserved)
			}
		})
	}
}

func TestNetworkRefusals(t *testing.T) {
	h := start(t, func(c *netapi.Config) { c.ReservedCIDRs = []string{"10.200.0.0/16"} })

	reserved := netapitest.Network(h.ns, "reserved", "10.200.0.0/24")
	h.api.Create(t, reserved)
	h.waitReason(t, reserved, netv1.ConditionAccepted, netv1.ReasonCIDRReserved)
	require.Empty(t, reserved.Status.OVNName)

	missing := netapitest.Network(h.ns, "missing", "10.0.0.0/16")
	missing.Spec.ExternalNetworkRefs = []netv1.LocalRef{{Name: "nowhere"}}
	h.api.Create(t, missing)
	h.waitReason(t, missing, netv1.ConditionAccepted, netv1.ReasonRefNotFound)

	// A programmed router does not make a refused Network Ready.
	h.program(t, h.record(t, missing), nil)
	require.Never(t, func() bool {
		require.NoError(t, h.api.Client.Get(context.Background(), client.ObjectKeyFromObject(missing), missing))
		return condition(missing.Status.Status, netv1.ConditionReady).Status != metav1.ConditionFalse
	}, 2*time.Second, 50*time.Millisecond)

	first := netapitest.Network(h.ns, "first", "10.0.0.0/16")
	first.Annotations = map[string]string{netv1.AnnotationRecordName: h.ns + "-shared"}
	h.api.Create(t, first)
	h.api.Eventually(t, first, func() bool { return first.Status.OVNName != "" })
	later := netapitest.Network(h.ns, "later", "10.0.0.0/16")
	later.Annotations = first.Annotations
	h.api.Create(t, later)
	h.waitReason(t, later, netv1.ConditionAccepted, netv1.ReasonConflict)
	require.Empty(t, later.Status.OVNName)
}

func TestNetworkMergesContributorsAndFollowsTheirObjects(t *testing.T) {
	// The registry is shared, so the contributor acts on one namespace only.
	var ns string
	var unnamed atomic.Bool
	netapi.RegisterContributor("test", func(ctx context.Context, c client.Reader, n *netv1.Network) (netapi.RouterParts, error) {
		var zones netv1.DNSZoneList
		if n.Namespace == ns && n.Status.OVNName == "" {
			unnamed.Store(true)
		}
		if n.Namespace != ns || c.List(ctx, &zones, client.InNamespace(n.Namespace)) != nil || len(zones.Items) == 0 {
			return netapi.RouterParts{}, nil
		}
		return netapi.RouterParts{Peerings: []fabricv1.VpcPeering{{RemoteVpc: "other", LocalConnectIP: "100.96.0.1/30"}}}, nil
	}, &netv1.DNSZone{})
	h := start(t)
	ns = h.ns
	network := netapitest.Network(h.ns, "n", "10.0.0.0/16")
	h.api.Create(t, network)
	require.Empty(t, h.record(t, network).Spec.VpcPeerings)

	zone := netapitest.DNSZone(h.ns, "z", "example.internal")
	h.api.Create(t, zone)
	vpc := h.record(t, network)
	h.api.Eventually(t, vpc, func() bool { return len(vpc.Spec.VpcPeerings) == 1 })

	require.NoError(t, h.api.Client.Delete(context.Background(), zone))
	h.api.Eventually(t, vpc, func() bool { return len(vpc.Spec.VpcPeerings) == 0 })
	require.False(t, unnamed.Load(), "a contributor knows the router")
}

func TestNetworkDeletionWaitsForSubnets(t *testing.T) {
	h := start(t)
	network := netapitest.Network(h.ns, "n", "10.0.0.0/16")
	subnet := netapitest.Subnet(h.ns, "s", "n", "10.0.1.0/24")
	h.api.Create(t, network, subnet)
	vpc := h.record(t, network)

	h.api.Eventually(t, network, func() bool { return len(network.Finalizers) == 1 })
	setFinalizers := func(finalizers ...string) {
		before := network.DeepCopy()
		network.Finalizers = finalizers
		require.NoError(t, h.api.Client.Patch(context.Background(), network, client.MergeFrom(before)))
	}
	// No finalizer can be added once the object is being deleted.
	setFinalizers(netv1.Finalizer, netv1.FinalizerSharedServices)

	require.NoError(t, h.api.Client.Delete(context.Background(), network))
	h.waitReason(t, network, netv1.ConditionReady, netv1.ReasonInUse)
	require.Contains(t, condition(network.Status.Status, netv1.ConditionReady).Message, h.ns+"/s")

	require.NoError(t, h.api.Client.Delete(context.Background(), subnet))
	h.api.Eventually(t, network, func() bool {
		return strings.Contains(condition(network.Status.Status, netv1.ConditionReady).Message, "shared services")
	})
	require.NoError(t, h.api.Client.Get(context.Background(), client.ObjectKeyFromObject(vpc), vpc), "the router stays")

	require.NoError(t, h.api.Client.Get(context.Background(), client.ObjectKeyFromObject(network), network))
	setFinalizers(netv1.Finalizer)
	require.Eventually(t, func() bool {
		return k8serrors.IsNotFound(h.api.Client.Get(context.Background(), client.ObjectKeyFromObject(network), network)) &&
			k8serrors.IsNotFound(h.api.Client.Get(context.Background(), client.ObjectKeyFromObject(vpc), vpc))
	}, 10*time.Second, 50*time.Millisecond)
}

func TestNetworkDryRunWritesNothing(t *testing.T) {
	h := start(t, func(c *netapi.Config) { c.DryRun = true })
	network := netapitest.Network(h.ns, "n", "10.0.0.0/16")
	h.api.Create(t, network)
	h.waitReason(t, network, netv1.ConditionReady, netv1.ReasonNotProgrammed)
	require.Contains(t, condition(network.Status.Status, netv1.ConditionReady).Message, "would be created")
	require.Empty(t, network.Finalizers)
	err := h.api.Client.Get(context.Background(), client.ObjectKey{Name: network.Status.OVNName}, &fabricv1.Vpc{})
	require.True(t, k8serrors.IsNotFound(err), "%v", err)
}

func TestNetworkAdoptsAnImplicitRecordAndAddsASwitch(t *testing.T) {
	h := start(t)
	other := h.externalNetwork(t, "other", "198.51.100.0/24", "198.51.100.1")
	record := &fabricv1.Subnet{ObjectMeta: metav1.ObjectMeta{Name: engineExternalSubnet}, Spec: fabricv1.SubnetSpec{CIDRBlock: "203.0.113.0/24", Gateway: "203.0.113.1"}}
	h.api.Create(t, record)
	t.Cleanup(func() { require.NoError(t, h.api.Client.Delete(context.Background(), record)) })
	name := h.ns + "-old"
	h.api.Create(t, &fabricv1.Vpc{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: fabricv1.VpcSpec{
			EnableExternal: true,
			StaticRoutes:   []*fabricv1.StaticRoute{{Policy: fabricv1.PolicyDst, CIDR: "0.0.0.0/0", NextHopIP: "203.0.113.254"}},
		},
	})
	network := netapitest.Network(h.ns, "n", "10.0.0.0/16")
	network.Annotations = map[string]string{netv1.AnnotationRecordName: name}
	network.Spec.ExternalNetworkRefs = []netv1.LocalRef{{Name: other.Name}}
	h.api.Create(t, network)

	vpc := &fabricv1.Vpc{ObjectMeta: metav1.ObjectMeta{Name: name}}
	h.api.Eventually(t, vpc, func() bool { return len(vpc.Spec.ExtraExternalSubnets) != 0 })
	require.Equal(t, []string{engineExternalSubnet, other.Name}, vpc.Spec.ExtraExternalSubnets)
	require.Equal(t, "203.0.113.254", vpc.Spec.StaticRoutes[0].NextHopIP)
}

func TestNeedsCountOnlyNamespacesThatTheNetworkAllows(t *testing.T) {
	api := netapitest.Start(t)
	ns, other := api.Namespace(t), api.Namespace(t)
	network := netapitest.Network(ns, "n", "10.0.0.0/16")
	subnet := netapitest.Subnet(other, "s", "n", "10.0.1.0/24")
	subnet.Spec.NetworkRef.Namespace = ns
	address := netapitest.ElasticIP(other, "address")
	address.Spec.ExternalNetworkRef = &netv1.LocalRef{Name: "by-address"}
	address.Spec.Target = &netv1.WorkloadRef{Kind: netv1.WorkloadAddress, Address: "10.0.1.5", SubnetRef: &netv1.LocalRef{Name: "s"}}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: other, Name: "p", Labels: map[string]string{"app": "p"}, Annotations: map[string]string{
			"fabric.cloudyfolks.io/logical_router": "record",
		}},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "i"}}},
	}
	forged := netapitest.ElasticIP(other, "pod")
	forged.Spec.ExternalNetworkRef = &netv1.LocalRef{Name: "by-pod"}
	forged.Spec.Target = &netv1.WorkloadRef{Kind: netv1.WorkloadPod, Name: "p"}
	balanced := netapitest.ElasticIP(other, "balanced")
	balanced.Spec.ExternalNetworkRef = &netv1.LocalRef{Name: "by-balancer"}
	balancer := &netv1.LoadBalancer{
		ObjectMeta: metav1.ObjectMeta{Namespace: other, Name: "b"},
		Spec: netv1.LoadBalancerSpec{
			Frontend: netv1.Frontend{ElasticIPRef: &netv1.LocalRef{Name: "balanced"}},
			Listeners: []netv1.Listener{{
				Protocol: "TCP", Port: 80, TargetPort: 80,
				Targets: netv1.Targets{Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "p"}}},
			}},
		},
	}
	api.Create(t, network, subnet, pod, address, forged, balanced, balancer)

	read := func(platform ...string) []string {
		t.Helper()
		used, err := needReader{Reader: api.Client, network: network, record: "record", platform: platform}.needsOf(context.Background())
		require.NoError(t, err)
		return used.externalNetworks
	}
	all := []string{"by-address", "by-balancer", "by-pod"}
	require.Empty(t, read())
	require.Equal(t, all, read(other))
	network.Spec.AllowedNamespaces = netv1.AllowedNamespaces{From: netv1.NamespacesFromAll}
	require.Equal(t, all, read())
}

type countingReader struct {
	client.Reader
	lists int
}

func (c *countingReader) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	c.lists++
	return c.Reader.List(ctx, list, opts...)
}

func TestNetworkReadsPastTheCacheOnlyToClaim(t *testing.T) {
	api := netapitest.Start(t)
	f := netapitest.NewDeps(t)
	ns := api.Namespace(t)
	network := netapitest.Network(ns, "n", "10.0.0.0/16")
	api.Create(t, network)
	live := &countingReader{Reader: api.Client}
	r := newReconciler(api.Client, live, f.Deps)
	r.checkRange = func(netip.Prefix, rangepolicy.Policy, []rangepolicy.Named) *netapi.Refusal { return nil }
	reconcile := func(n *netv1.Network) ctrl.Result {
		t.Helper()
		result, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(n)})
		require.NoError(t, err)
		return result
	}

	reconcile(network)
	require.Positive(t, live.lists)
	live.lists = 0
	require.NoError(t, api.Client.Get(context.Background(), client.ObjectKeyFromObject(network), network))
	require.NotEmpty(t, network.Status.OVNName)
	reconcile(network)
	require.Zero(t, live.lists)

	later := netapitest.Network(ns, "later", "10.0.0.0/16")
	later.Annotations = map[string]string{netv1.AnnotationRecordName: network.Status.OVNName}
	api.Create(t, later)
	require.Equal(t, time.Minute, reconcile(later).RequeueAfter)
}

func TestExternalChangedIgnoresCounters(t *testing.T) {
	before := netapitest.ExternalNetwork("e", "pn", "203.0.113.0/24", "203.0.113.1")
	passes := func(change func(*netv1.ExternalNetwork)) bool {
		after := before.DeepCopy()
		change(after)
		return externalChanged.Update(event.UpdateEvent{ObjectOld: before, ObjectNew: after})
	}
	require.False(t, passes(func(n *netv1.ExternalNetwork) { n.Status.InUse++ }))
	require.True(t, passes(func(n *netv1.ExternalNetwork) { n.Status.OVNName = "e" }))
	require.True(t, passes(func(n *netv1.ExternalNetwork) { n.Generation++ }))
}

// The Vpc keeps the addresses of its external ports, which is what the Network shows.
func TestNetworkShowsTheExternalPortsOfTheVpc(t *testing.T) {
	h := start(t)
	external := h.externalNetwork(t, "public", "203.0.113.0/24", "203.0.113.1", func(e *netv1.ExternalNetwork) { e.Spec.Default = true })
	network := netapitest.Network(h.ns, "n", "10.0.0.0/16")
	network.Spec.ExternalNetworkRefs = []netv1.LocalRef{{Name: external.Name}}
	h.api.Create(t, network)
	vpc := h.record(t, network)
	h.api.Eventually(t, vpc, func() bool { return vpc.Spec.EnableExternal })

	vpc.Status.Standby = true
	vpc.Status.ExternalPorts = []fabricv1.VpcExternalPort{{Subnet: external.Name, IP: "203.0.113.9,fd00::9", MAC: "00:00:00:00:00:09"}}
	require.NoError(t, h.api.Client.Status().Update(context.Background(), vpc))
	h.waitReason(t, network, netv1.ConditionReady, netv1.ReasonReady)
	require.Equal(t, []netv1.ExternalAddress{
		{ExternalNetwork: external.Name, Address: "203.0.113.9", MAC: "00:00:00:00:00:09"},
		{ExternalNetwork: external.Name, Address: "fd00::9", MAC: "00:00:00:00:00:09"},
	}, network.Status.ExternalAddresses)
}

// Ranges of a gateway that has its rows must not be taken by the shared egress.
func TestNetworkCountsAGatewayWithAnAddress(t *testing.T) {
	h := start(t, func(c *netapi.Config) { c.ReservedCIDRs = []string{"10.200.0.0/16"} })
	network := netapitest.Network(h.ns, "n", "10.0.0.0/16")
	gateway := netapitest.InternetGateway(h.ns, "g", "n", "e")
	h.api.Create(t, network, gateway)
	gateway.Status.Address = "203.0.113.8"
	require.NoError(t, h.api.Client.Status().Update(context.Background(), gateway))
	h.api.Eventually(t, network, func() bool { return len(network.Status.DedicatedSources) == 1 })
	require.Equal(t, []string{"10.0.0.0/16"}, network.Status.DedicatedSources)
	require.Equal(t, network.Spec.CIDRs, network.Status.AcceptedCIDRs)

	// Refusing an append keeps the existing router, without making the
	// refused range part of its dedicated or shared egress.
	before := network.DeepCopy()
	network.Spec.CIDRs = append(network.Spec.CIDRs, "10.200.4.0/24")
	require.NoError(t, h.api.Client.Patch(context.Background(), network, client.MergeFrom(before)))
	h.waitReason(t, network, netv1.ConditionAccepted, netv1.ReasonCIDRReserved)
	require.Equal(t, before.Status.OVNName, network.Status.OVNName)
	require.Equal(t, before.Spec.CIDRs, network.Status.AcceptedCIDRs)
	require.Equal(t, before.Spec.CIDRs, network.Status.DedicatedSources)
}

func TestNetworkRangesOfThePlatform(t *testing.T) {
	var platform string
	h := start(t, func(c *netapi.Config) {
		c.ReservedCIDRs = []string{"10.200.0.0/16", c.TransitCIDR}
		c.PlatformCIDRs = []string{"10.201.0.0/16"}
	})
	platform = h.api.Namespace(t)
	cfg := h.f.Deps.Config()
	cfg.PlatformNamespaces = []string{platform}
	h.f.SetConfig(cfg)
	h.externalNetwork(t, "out", "203.0.113.0/24", "203.0.113.1")

	refused := func(name, cidr string) {
		network := netapitest.Network(h.ns, name, cidr)
		h.api.Create(t, network)
		h.waitReason(t, network, netv1.ConditionAccepted, netv1.ReasonCIDRReserved)
		require.Empty(t, network.Status.OVNName, name)
	}
	refused("reserved", "10.200.1.0/24")
	refused("platform-range", "10.201.1.0/24")
	refused("over-external", "203.0.113.0/25")

	for name, cidr := range map[string]string{"peering": cfg.PeeringRange, "transit": cfg.TransitCIDR} {
		network := netapitest.Network(platform, name, cidr)
		h.api.Create(t, network)
		h.waitReason(t, network, netv1.ConditionAccepted, netv1.ReasonCIDRReserved)
		require.Empty(t, network.Status.OVNName, name)
	}

	for name, cidr := range map[string]string{"reserved": "10.200.2.0/24", "over-external": "203.0.113.128/25"} {
		network := netapitest.Network(platform, name, cidr)
		h.api.Create(t, network)
		h.api.Eventually(t, network, func() bool { return network.Status.OVNName != "" })
	}

	// A router that has Subnets in such a range keeps it: a converted one stays.
	live := netapitest.Network(h.ns, "live", "203.0.113.0/26")
	router := netv1.NetworkRecordName(h.ns, "live")
	record := &fabricv1.Subnet{ObjectMeta: metav1.ObjectMeta{Name: router + "-s"}, Spec: fabricv1.SubnetSpec{Vpc: router, CIDRBlock: "203.0.113.0/27"}}
	h.api.Create(t, record, &fabricv1.Vpc{ObjectMeta: metav1.ObjectMeta{Name: router}})
	t.Cleanup(func() { require.NoError(t, client.IgnoreNotFound(h.api.Client.Delete(context.Background(), record))) })
	h.api.Create(t, live)
	h.waitReason(t, live, netv1.ConditionAccepted, netv1.ReasonAccepted)
}

// A next hop sends from any address, so its Subnet belongs to the namespace of the
// Network alone.
func TestNetworkRefusesANextHopInASharedSubnet(t *testing.T) {
	h := start(t)
	network := netapitest.Network(h.ns, "n", "10.0.0.0/16")
	network.Spec.StaticRoutes = []netv1.StaticRoute{
		{CIDR: "192.168.0.0/24", NextHop: "10.0.1.5"},
		{CIDR: "192.168.1.0/24", NextHop: "10.0.2.5"},
	}
	own := netapitest.Subnet(h.ns, "own", "n", "10.0.1.0/24")
	shared := netapitest.Subnet(h.ns, "shared", "n", "10.0.2.0/24")
	shared.Spec.AllowedNamespaces.From = netv1.NamespacesFromAll
	h.api.Create(t, own, shared, network)

	h.waitReason(t, network, netv1.ConditionAccepted, netv1.ReasonNotPermitted)
	require.Contains(t, condition(network.Status.Status, netv1.ConditionAccepted).Message, "192.168.1.0/24")
	vpc := h.record(t, network)
	h.api.Eventually(t, vpc, func() bool { return len(vpc.Spec.StaticRoutes) == 1 })
	require.Equal(t, "10.0.1.5", vpc.Spec.StaticRoutes[0].NextHopIP)

	// A live route stays when its Subnet is shared later: the port is closed, not the route.
	require.NoError(t, h.api.Client.Get(context.Background(), client.ObjectKeyFromObject(own), own))
	own.Spec.AllowedNamespaces.From = netv1.NamespacesFromAll
	require.NoError(t, h.api.Client.Update(context.Background(), own))
	h.api.Eventually(t, network, func() bool {
		return strings.Contains(condition(network.Status.Status, netv1.ConditionAccepted).Message, "192.168.0.0/24")
	})
	require.NoError(t, h.api.Client.Get(context.Background(), client.ObjectKeyFromObject(vpc), vpc))
	require.Len(t, vpc.Spec.StaticRoutes, 1)
}
