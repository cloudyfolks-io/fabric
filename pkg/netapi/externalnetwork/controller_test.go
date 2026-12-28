package externalnetwork_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/internal"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/externalnetwork"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/netapitest"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/providernetwork"
)

func TestMain(m *testing.M) { netapitest.Main(m) }

// The cluster objects of all tests stay in one API server: each test has names, ranges
// and VLAN ids of its own.
func start(t *testing.T) *netapitest.API {
	t.Helper()
	api := netapitest.Start(t)
	api.Run(t, netapitest.NewDeps(t).Deps, providernetwork.Setup, externalnetwork.Setup)
	return api
}

const (
	wait = 10 * time.Second
	tick = 50 * time.Millisecond
)

func gone(api *netapitest.API, obj client.Object) bool {
	copied := obj.DeepCopyObject().(client.Object)
	return k8serrors.IsNotFound(api.Client.Get(context.Background(), client.ObjectKeyFromObject(obj), copied))
}

func subnet(name string) *fabricv1.Subnet {
	return &fabricv1.Subnet{ObjectMeta: metav1.ObjectMeta{Name: name}}
}

func vlan(name string) *fabricv1.Vlan {
	return &fabricv1.Vlan{ObjectMeta: metav1.ObjectMeta{Name: name}}
}

func external(name, provider, cidr, gateway string, vlanID int32) *netv1.ExternalNetwork {
	en := netapitest.ExternalNetwork(name, provider, cidr, gateway)
	en.Spec.VlanID = vlanID
	return en
}

func reason(en *netv1.ExternalNetwork, condition, want string) func() bool {
	return func() bool {
		c := meta.FindStatusCondition(en.Status.Conditions, condition)
		return c != nil && c.Reason == want && c.ObservedGeneration == en.Generation
	}
}

func get(t *testing.T, api *netapitest.API, obj client.Object) {
	t.Helper()
	require.NoError(t, api.Client.Get(context.Background(), client.ObjectKeyFromObject(obj), obj))
}

func TestRecords(t *testing.T) {
	ctx := context.Background()
	api := start(t)
	en := external("rec-public", "rec-pn", "198.19.1.0/24", "198.19.1.1", 10)
	en.Spec.ExcludeIPs = []string{"198.19.1.200..198.19.1.210", "198.19.1.205..198.19.1.220", "198.19.1.9"}
	api.Create(t, netapitest.ProviderNetwork("rec-pn"), en)

	s := subnet("rec-public")
	api.Eventually(t, s, func() bool { return s.Spec.CIDRBlock != "" })
	require.Equal(t, "198.19.1.0/24", s.Spec.CIDRBlock)
	require.Equal(t, "198.19.1.1", s.Spec.Gateway)
	require.Equal(t, []string{"198.19.1.1", "198.19.1.200..198.19.1.220", "198.19.1.9"}, s.Spec.ExcludeIps, "the form that the engine writes")
	require.Equal(t, fabricv1.GWDistributedType, s.Spec.GatewayType)
	require.True(t, s.Spec.DisableGatewayCheck)
	require.False(t, s.Spec.NatOutgoing)
	require.Empty(t, s.Spec.Acls)
	require.Equal(t, "rec-public", s.Spec.Vlan)
	require.Equal(t, "ExternalNetwork", s.Labels[netv1.LabelOwnerKind])
	v := vlan("rec-public")
	get(t, api, v)
	require.Equal(t, 10, v.Spec.ID)
	require.Equal(t, "rec-pn", v.Spec.Provider)

	api.Eventually(t, en, func() bool { return en.Status.OVNName == "rec-public" })
	require.True(t, meta.IsStatusConditionTrue(en.Status.Conditions, netv1.ConditionAccepted))
	require.False(t, meta.IsStatusConditionTrue(en.Status.Conditions, netv1.ConditionReady))

	get(t, api, s)
	s.Status.SetCondition(fabricv1.Ready, "Ready", "")
	s.Status.V4AvailableIPs, s.Status.V4UsingIPs = internal.NewBigInt(200), internal.NewBigInt(3)
	require.NoError(t, api.Client.Status().Update(ctx, s))
	api.Eventually(t, en, func() bool { return meta.IsStatusConditionTrue(en.Status.Conditions, netv1.ConditionReady) })
	require.EqualValues(t, 200, en.Status.Available)
	require.EqualValues(t, 3, en.Status.InUse)
}

func TestSharedVlan(t *testing.T) {
	ctx := context.Background()
	api := start(t)
	first := external("share-a", "share-pn", "198.19.2.0/25", "198.19.2.1", 11)
	second := external("share-b", "share-pn", "198.19.2.128/25", "198.19.2.129", 11)
	api.Create(t, netapitest.ProviderNetwork("share-pn"), first)
	sa := subnet("share-a")
	api.Eventually(t, sa, func() bool { return sa.Spec.Vlan == "share-a" })
	api.Create(t, second)
	sb := subnet("share-b")
	api.Eventually(t, sb, func() bool { return sb.Spec.Vlan != "" })
	require.Equal(t, "share-a", sb.Spec.Vlan)
	require.True(t, gone(api, vlan("share-b")))

	require.NoError(t, api.Client.Delete(ctx, first))
	require.Eventually(t, func() bool { return gone(api, first) && gone(api, sa) }, wait, tick)
	v := vlan("share-a")
	get(t, api, v)
	require.Equal(t, "share-b", v.Labels[netv1.LabelOwnerName], "the other user owns the Vlan now")

	require.NoError(t, api.Client.Delete(ctx, second))
	require.Eventually(t, func() bool { return gone(api, second) && gone(api, sb) && gone(api, v) }, wait, tick)
}

func TestVlanIsSharedOnlyBetweenTheSameWiring(t *testing.T) {
	api := start(t)
	rackA := netapitest.ProviderNetwork("wire-a")
	rackB := netapitest.ProviderNetwork("wire-b")
	twin := netapitest.ProviderNetwork("wire-twin")
	for _, pn := range []*netv1.ProviderNetwork{rackA, rackB, twin} {
		pn.Spec.DefaultInterface = "bond7"
		pn.Spec.NodeSelector = &metav1.LabelSelector{MatchLabels: map[string]string{"rack": "a"}}
	}
	rackB.Spec.NodeSelector = &metav1.LabelSelector{MatchLabels: map[string]string{"rack": "b"}}
	api.Create(t, rackA, rackB, twin, external("wire-net-a", "wire-a", "198.19.20.0/24", "198.19.20.1", 30))
	first := subnet("wire-net-a")
	api.Eventually(t, first, func() bool { return first.Spec.Vlan == "wire-net-a" })

	api.Create(t, external("wire-net-b", "wire-b", "198.19.21.0/24", "198.19.21.1", 30))
	other := subnet("wire-net-b")
	api.Eventually(t, other, func() bool { return other.Spec.Vlan != "" })
	require.Equal(t, "wire-net-b", other.Spec.Vlan)
	v := vlan("wire-net-b")
	get(t, api, v)
	require.Equal(t, "wire-b", v.Spec.Provider)

	api.Create(t, external("wire-net-t", "wire-twin", "198.19.22.0/24", "198.19.22.1", 30))
	same := subnet("wire-net-t")
	api.Eventually(t, same, func() bool { return same.Spec.Vlan != "" })
	require.Equal(t, "wire-net-a", same.Spec.Vlan)
}

func loadBalancer(t *testing.T, api *netapitest.API, ns, name, ip string) *corev1.Service {
	t.Helper()
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
		Spec:       corev1.ServiceSpec{Type: corev1.ServiceTypeLoadBalancer, Ports: []corev1.ServicePort{{Port: 80}}},
	}
	api.Create(t, svc)
	svc.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{IP: ip}}
	require.NoError(t, api.Client.Status().Update(context.Background(), svc))
	return svc
}

func TestRangesStayWhileAddressesAreClaimed(t *testing.T) {
	ctx := context.Background()
	api := start(t)
	ns := api.Namespace(t)
	en := external("chg-net", "chg-pn", "198.19.23.0/24", "198.19.23.1", 31)
	api.Create(t, netapitest.ProviderNetwork("chg-pn"), en)
	s := subnet("chg-net")
	api.Eventually(t, s, func() bool { return s.Spec.CIDRBlock != "" })
	eip := netapitest.ElasticIP(ns, "e")
	api.Create(t, eip)
	eip.Status.ExternalNetwork, eip.Status.Addresses = "chg-net", []string{"198.19.23.5"}
	require.NoError(t, api.Client.Status().Update(ctx, eip))
	svc := loadBalancer(t, api, ns, "lb", "198.19.23.10")

	get(t, api, en)
	en.Spec.CIDRs, en.Spec.Gateways = []string{"198.19.24.0/24"}, []string{"198.19.24.1"}
	require.NoError(t, api.Client.Update(ctx, en))
	api.Eventually(t, en, reason(en, netv1.ConditionAccepted, netv1.ReasonInUse))
	require.Equal(t, "cidrs and gateways cannot change while in use by ElasticIP "+ns+"/e, Service "+ns+"/lb",
		meta.FindStatusCondition(en.Status.Conditions, netv1.ConditionAccepted).Message)
	get(t, api, s)
	require.Equal(t, "198.19.23.0/24", s.Spec.CIDRBlock)

	require.NoError(t, api.Client.Delete(ctx, eip))
	require.NoError(t, api.Client.Delete(ctx, svc))
	// Nothing watches Services, so a change of the object asks again.
	get(t, api, en)
	en.Spec.ExcludeIPs = []string{"198.19.24.9"}
	require.NoError(t, api.Client.Update(ctx, en))
	api.Eventually(t, s, func() bool { return s.Spec.CIDRBlock == "198.19.24.0/24" })
}

func TestDeletionWaitsForServices(t *testing.T) {
	ctx := context.Background()
	api := start(t)
	ns := api.Namespace(t)
	en := external("svc-net", "svc-pn", "198.19.25.0/24", "198.19.25.1", 32)
	api.Create(t, netapitest.ProviderNetwork("svc-pn"), en)
	s := subnet("svc-net")
	api.Eventually(t, s, func() bool { return s.Spec.CIDRBlock != "" })
	svc := loadBalancer(t, api, ns, "lb", "198.19.25.10")
	loadBalancer(t, api, ns, "elsewhere", "198.19.26.10")

	// An object that does not own the record takes no address with it.
	refused := external("svc-other", "svc-pn", "198.19.25.0/24", "198.19.25.1", 33)
	refused.Annotations = map[string]string{netv1.AnnotationRecordName: "svc-net"}
	api.Create(t, refused)
	api.Eventually(t, refused, func() bool { return meta.IsStatusConditionFalse(refused.Status.Conditions, netv1.ConditionAccepted) })
	require.NoError(t, api.Client.Delete(ctx, refused))
	require.Eventually(t, func() bool { return gone(api, refused) }, wait, tick)

	require.NoError(t, api.Client.Delete(ctx, en))
	api.Eventually(t, en, func() bool {
		c := meta.FindStatusCondition(en.Status.Conditions, netv1.ConditionReady)
		return c != nil && c.Reason == netv1.ReasonInUse && c.Message == "waits for Service "+ns+"/lb"
	})
	get(t, api, s)
	require.True(t, s.DeletionTimestamp.IsZero())

	require.NoError(t, api.Client.Delete(ctx, svc))
	require.Eventually(t, func() bool { return gone(api, en) && gone(api, s) }, wait, tick)
}

// What the region has: a Vlan and a Subnet with acls, made by another writer.
func TestAdoption(t *testing.T) {
	ctx := context.Background()
	api := start(t)
	pn := &fabricv1.ProviderNetwork{ObjectMeta: metav1.ObjectMeta{Name: "ad-pn"}, Spec: fabricv1.ProviderNetworkSpec{DefaultInterface: "eth1"}}
	v := vlan("ad-platform")
	v.Spec = fabricv1.VlanSpec{ID: 12, Provider: "ad-pn"}
	s := subnet("provider-ad")
	acl := fabricv1.ACL{Direction: "to-lport", Priority: 2000, Match: "ip4.src == 198.19.3.0/24", Action: "drop"}
	s.Spec = fabricv1.SubnetSpec{CIDRBlock: "198.19.3.0/24", Gateway: "198.19.3.1", ExcludeIps: []string{"198.19.3.1"}, Vlan: "ad-platform", Protocol: fabricv1.ProtocolIPv4, Acls: []fabricv1.ACL{acl}}
	api.Create(t, pn, v, s)

	en := external("ad-public", "ad-pn", "198.19.3.0/24", "198.19.3.1", 12)
	en.Annotations = map[string]string{netv1.AnnotationRecordName: "provider-ad"}
	api.Create(t, netapitest.ProviderNetwork("ad-pn"), en)

	api.Eventually(t, en, func() bool { return en.Status.OVNName == "provider-ad" })
	get(t, api, s)
	require.Equal(t, "ad-public", s.Labels[netv1.LabelOwnerName])
	require.Equal(t, "ad-platform", s.Spec.Vlan)
	require.Equal(t, []fabricv1.ACL{acl}, s.Spec.Acls, "the rules that are live stay")
	get(t, api, v)
	require.Equal(t, "ad-public", v.Labels[netv1.LabelOwnerName])
	require.True(t, gone(api, vlan("ad-public")))
	require.True(t, gone(api, subnet("ad-public")))

	require.NoError(t, api.Client.Delete(ctx, en))
	require.Eventually(t, func() bool { return gone(api, s) && gone(api, v) }, wait, tick)
}

func TestNeverTakesAnotherRecord(t *testing.T) {
	ctx := context.Background()
	api := start(t)
	def := subnet("no-default")
	def.Spec = fabricv1.SubnetSpec{Default: true, CIDRBlock: "198.19.4.0/24"}
	joinLike := subnet("no-join")
	joinLike.Spec = fabricv1.SubnetSpec{CIDRBlock: "198.19.5.0/24"}
	api.Create(t, def, joinLike)
	t.Cleanup(func() {
		require.NoError(t, api.Client.Delete(ctx, def))
		require.NoError(t, api.Client.Delete(ctx, joinLike))
	})

	a := external("no-default", "no-pn", "198.19.4.0/24", "198.19.4.1", 13)
	b := external("no-join", "no-pn", "198.19.6.0/24", "198.19.6.1", 13)
	api.Create(t, netapitest.ProviderNetwork("no-pn"), a, b)
	api.Eventually(t, a, reason(a, netv1.ConditionAccepted, netv1.ReasonConflict))
	api.Eventually(t, b, reason(b, netv1.ConditionAccepted, netv1.ReasonConflict))
	get(t, api, joinLike)
	require.Equal(t, "198.19.5.0/24", joinLike.Spec.CIDRBlock)
	require.Empty(t, joinLike.Labels)
}

func TestRefusals(t *testing.T) {
	api := start(t)
	old := external("ref-old", "ref-pn", "198.19.7.0/24", "198.19.7.1", 14)
	old.Spec.Default = true
	api.Create(t, netapitest.ProviderNetwork("ref-pn"), old)
	api.Eventually(t, old, func() bool { return old.Status.OVNName != "" })
	// Creation times have a second of precision.
	time.Sleep(1100 * time.Millisecond)

	second := external("ref-default", "ref-pn", "198.19.8.0/24", "198.19.8.1", 15)
	second.Spec.Default = true
	overlap := external("ref-overlap", "ref-pn", "198.19.7.0/25", "198.19.7.2", 16)
	reserved := external("ref-reserve", "ref-pn", "100.112.4.0/24", "100.112.4.1", 17)
	lost := external("ref-lost", "ref-nothing", "198.19.9.0/24", "198.19.9.1", 18)
	two := external("ref-two", "ref-pn", "198.19.10.0/24", "198.19.10.1", 19)
	two.Spec.CIDRs = append(two.Spec.CIDRs, "198.19.11.0/24")
	backwards := external("ref-range", "ref-pn", "198.19.12.0/24", "198.19.12.1", 20)
	backwards.Spec.ExcludeIPs = []string{"198.19.12.9..198.19.12.3"}
	want := map[*netv1.ExternalNetwork]string{
		second: netv1.ReasonConflict, overlap: netv1.ReasonCIDROverlap, reserved: netv1.ReasonCIDRReserved,
		lost: netv1.ReasonRefNotFound, two: netv1.ReasonUnsupported, backwards: netv1.ReasonInvalid,
	}
	for en := range want {
		api.Create(t, en)
	}
	for en, r := range want {
		api.Eventually(t, en, reason(en, netv1.ConditionAccepted, r))
		require.True(t, gone(api, subnet(en.Name)), en.Name)
	}
}

func TestSharedServicesAndDualStack(t *testing.T) {
	api := start(t)
	en := external("dual-svc", "dual-pn", "198.19.13.0/24", "198.19.13.1", 21)
	en.Spec.CIDRs = []string{"2001:db8:13::/64", "198.19.13.0/24"}
	en.Spec.Gateways = []string{"2001:db8:13::1", "198.19.13.1"}
	en.Spec.Purpose = netv1.PurposeSharedServices
	en.Spec.SharedServices = &netv1.SharedServices{IdentityRange: "198.19.13.128/25", ReachableCIDRs: []string{"198.19.13.0/28"}}
	api.Create(t, netapitest.ProviderNetwork("dual-pn"), en)
	s := subnet("dual-svc")
	api.Eventually(t, s, func() bool { return s.Spec.CIDRBlock != "" })
	require.Equal(t, "198.19.13.0/24,2001:db8:13::/64", s.Spec.CIDRBlock)
	require.Equal(t, "198.19.13.1,2001:db8:13::1", s.Spec.Gateway)
	require.Equal(t, []string{"198.19.13.1", "2001:db8:13::1"}, s.Spec.ExcludeIps)
	// The controller of shared services closes the network between its members.
	require.Empty(t, s.Spec.Acls)
}

func TestOverlayPoolWithBGP(t *testing.T) {
	api := start(t)
	transit := external("bgp-transit", "bgp-pn", "198.19.14.0/24", "198.19.14.1", 22)
	transit.Spec.Purpose = netv1.PurposeTransit
	pool := external("bgp-pool", "bgp-pn", "198.19.15.0/24", "198.19.15.1", 0)
	pool.Spec.ProviderNetworkRef, pool.Spec.Gateways = nil, nil
	pool.Spec.Announce, pool.Spec.BGPTransitRef = netv1.AnnounceBGP, &netv1.LocalRef{Name: "bgp-transit"}
	api.Create(t, netapitest.ProviderNetwork("bgp-pn"), pool)
	api.Eventually(t, pool, reason(pool, netv1.ConditionAccepted, netv1.ReasonRefNotFound))

	api.Create(t, transit)
	s := subnet("bgp-pool")
	api.Eventually(t, s, func() bool { return s.Spec.CIDRBlock != "" })
	require.Empty(t, s.Spec.Vlan)
	require.Equal(t, "198.19.15.1", s.Spec.Gateway)
	require.Equal(t, []string{"198.19.15.1"}, s.Spec.ExcludeIps)
	require.True(t, gone(api, vlan("bgp-pool")))
}

func TestDeletionWaitsForAddresses(t *testing.T) {
	ctx := context.Background()
	api := start(t)
	ns := api.Namespace(t)
	en := external("del-net", "del-pn", "198.19.16.0/24", "198.19.16.1", 23)
	api.Create(t, netapitest.ProviderNetwork("del-pn"), en)
	s := subnet("del-net")
	api.Eventually(t, s, func() bool { return s.Spec.CIDRBlock != "" })
	s.Status.V4UsingIPs = internal.NewBigInt(2)
	require.NoError(t, api.Client.Status().Update(ctx, s))
	eip := netapitest.ElasticIP(ns, "e")
	api.Create(t, eip)
	eip.Status.ExternalNetwork, eip.Status.Addresses = "del-net", []string{"198.19.16.5"}
	require.NoError(t, api.Client.Status().Update(ctx, eip))

	shared := netapitest.Network(ns, "n", "10.0.0.0/16")
	api.Create(t, shared)
	shared.Status.SharedServices = []netv1.SharedServicesAttachment{{ExternalNetwork: "del-net", Identity: "198.19.16.9"}}
	require.NoError(t, api.Client.Status().Update(ctx, shared))

	require.NoError(t, api.Client.Delete(ctx, en))
	message := func(want string) func() bool {
		return func() bool {
			c := meta.FindStatusCondition(en.Status.Conditions, netv1.ConditionReady)
			return c != nil && c.Reason == netv1.ReasonInUse && c.Message == want
		}
	}
	api.Eventually(t, en, message("waits for ElasticIP "+ns+"/e, Network "+ns+"/n, 2 addresses of the Subnet del-net"))

	require.NoError(t, api.Client.Delete(ctx, eip))
	require.NoError(t, api.Client.Delete(ctx, shared))
	api.Eventually(t, en, message("waits for 2 addresses of the Subnet del-net"))
	get(t, api, s)
	require.True(t, s.DeletionTimestamp.IsZero())

	// The engine holds the record until it has removed the switch.
	s.Finalizers = []string{"test.cloudyfolks.io/engine"}
	require.NoError(t, api.Client.Update(ctx, s))
	s.Status.V4UsingIPs = internal.NewBigInt(0)
	require.NoError(t, api.Client.Status().Update(ctx, s))
	api.Eventually(t, s, func() bool { return !s.DeletionTimestamp.IsZero() })
	get(t, api, vlan("del-net"))
	get(t, api, en)
	s.Finalizers = nil
	require.NoError(t, api.Client.Update(ctx, s))
	require.Eventually(t, func() bool { return gone(api, en) && gone(api, vlan("del-net")) }, wait, tick)
}

func TestDryRun(t *testing.T) {
	ctx := context.Background()
	api := netapitest.Start(t)
	f := netapitest.NewDeps(t)
	cfg := netapi.DefaultConfig()
	cfg.DryRun = true
	f.SetConfig(cfg)
	pn := &fabricv1.ProviderNetwork{ObjectMeta: metav1.ObjectMeta{Name: "dry-pn"}, Spec: fabricv1.ProviderNetworkSpec{DefaultInterface: "eth1"}}
	v := vlan("dry-vlan")
	v.Spec = fabricv1.VlanSpec{ID: 24, Provider: "dry-pn"}
	s := subnet("dry-net")
	s.Spec = fabricv1.SubnetSpec{
		CIDRBlock: "198.19.17.0/24", Gateway: "198.19.17.1", ExcludeIps: []string{"198.19.17.1"}, Vlan: "dry-vlan",
		GatewayType: fabricv1.GWDistributedType, DisableGatewayCheck: true,
	}
	api.Create(t, pn, v, s)
	t.Cleanup(func() {
		require.NoError(t, api.Client.Delete(ctx, s))
		require.NoError(t, api.Client.Delete(ctx, v))
		require.NoError(t, api.Client.Delete(ctx, pn))
	})
	api.Run(t, f.Deps, externalnetwork.Setup)

	same := external("dry-net", "dry-pn", "198.19.17.0/24", "198.19.17.1", 24)
	changed := external("dry-new", "dry-pn", "198.19.18.0/24", "198.19.18.1", 24)
	api.Create(t, netapitest.ProviderNetwork("dry-pn"), same, changed)

	api.Eventually(t, changed, reason(changed, netv1.ConditionReady, netv1.ReasonPending))
	require.Equal(t, "dry run: would create the Subnet dry-new", meta.FindStatusCondition(changed.Status.Conditions, netv1.ConditionReady).Message)
	require.True(t, gone(api, subnet("dry-new")))
	api.Eventually(t, same, func() bool { return same.Status.OVNName == "dry-net" })
	require.NotContains(t, meta.FindStatusCondition(same.Status.Conditions, netv1.ConditionReady).Message, "dry run")
	get(t, api, s)
	get(t, api, v)
	require.Empty(t, s.Labels)
	require.Empty(t, v.Labels)
	require.Empty(t, same.Finalizers)
}

func TestHandoffRejectsExternalSwitch(t *testing.T) {
	t.Setenv("FABRIC_HANDOFF_TRANSIT_SWITCH", "isolated")
	api := start(t)
	en := external("isolated", "handoff-pn", "100.70.0.0/16", "100.70.0.1", 173)
	api.Create(t, netapitest.ProviderNetwork("handoff-pn"), en)
	api.Eventually(t, en, reason(en, netv1.ConditionAccepted, netv1.ReasonNotPermitted))
	require.Empty(t, en.Status.OVNName)
	require.True(t, gone(api, subnet(en.Name)))
	require.True(t, gone(api, vlan(en.Name)))
}

func TestHandoffExternalCarrier(t *testing.T) {
	t.Setenv("FABRIC_HANDOFF_PROVIDER", "ho-public")
	t.Setenv("FABRIC_HANDOFF_TRANSIT_SWITCH", "public-transit")
	t.Setenv("FABRIC_HANDOFF_TRANSIT_VLAN", "30")
	t.Setenv("FABRIC_HANDOFF_CONTROL_VLAN", "31")
	t.Setenv("FABRIC_HANDOFF_DC_VLAN", "101")
	t.Setenv("FABRIC_HANDOFF_NEXT_HOP", "100.65.0.1")
	api := start(t)
	en := external("public-transit", "ho-public", "100.65.0.0/16", "100.65.0.1", 30)
	en.Spec.Purpose = netv1.PurposeTransit
	provider := netapitest.ProviderNetwork("ho-public")
	provider.Spec.DefaultInterface = "eth-handoff"
	alias := netapitest.ProviderNetwork("ho-alias")
	alias.Spec.DefaultInterface = provider.Spec.DefaultInterface
	api.Create(t, provider, alias, en)
	record := subnet(en.Name)
	api.Eventually(t, record, func() bool { return record.Spec.Vlan != "" })
	require.Equal(t, en.Spec.Gateways[0], record.Spec.Gateway)
	for _, rogue := range []*netv1.ExternalNetwork{
		external("rogue-alias", "ho-alias", "198.18.220.0/24", "198.18.220.1", 31),
		external("rogue-control", "ho-public", "198.18.221.0/24", "198.18.221.1", 31),
		external("rogue-dc", "ho-public", "198.18.222.0/24", "198.18.222.1", 101),
		external("rogue-transit", "ho-public", "198.18.223.0/24", "198.18.223.1", 30),
	} {
		api.Create(t, rogue)
		api.Eventually(t, rogue, reason(rogue, netv1.ConditionAccepted, netv1.ReasonNotPermitted))
		require.True(t, gone(api, subnet(rogue.Name)))
	}
}
