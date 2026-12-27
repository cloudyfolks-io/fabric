package subnet

import (
	"net/netip"
	"testing"

	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/netapitest"
)

func TestSubnetWaitsForAnAcceptedRange(t *testing.T) {
	n := netapitest.Network("tenant", "n", "10.0.0.0/16", "10.1.0.0/16")
	s := netapitest.Subnet("tenant", "s", "n", "10.1.1.0/24")
	require.Equal(t, "10.1.1.0/24", outside(s, n))
	n.Status.AcceptedCIDRs = []string{"10.0.0.0/16"}
	require.Equal(t, "10.1.1.0/24", outside(s, n))
	n.Status.AcceptedCIDRs = n.Spec.CIDRs
	require.Empty(t, outside(s, n))
}

func TestDualStack(t *testing.T) {
	s := &netv1.Subnet{
		Spec:   netv1.SubnetSpec{CIDRs: []string{"fd00:1::/64", "10.0.0.0/24"}, DHCP: &netv1.DHCP{Enabled: true, MTU: 1400, DNSServers: []string{"1.1.1.1", "fd00::53"}}},
		Status: netv1.SubnetStatus{},
	}
	prefixes := ranges(s)
	require.Equal(t, []netip.Prefix{netip.MustParsePrefix("10.0.0.0/24"), netip.MustParsePrefix("fd00:1::/64")}, prefixes)
	require.Equal(t, []netip.Addr{netip.MustParseAddr("10.0.0.1"), netip.MustParseAddr("fd00:1::1")}, gateways(s, prefixes))
	dhcp := dhcpOf(s, netapi.DefaultConfig(), prefixes)
	require.Equal(t, "mtu=1400,dns_server=1.1.1.1", dhcp.v4)
	require.Equal(t, "dns_server=fd00::53", dhcp.v6)

	// A delegated public range is the IPv6 range of the Subnet.
	s.Spec.CIDRs = []string{"10.0.0.0/24"}
	s.Status.PublicCIDR, s.Status.PublicGateway = "2001:db8::/64", "2001:db8::fe"
	prefixes = ranges(s)
	require.Len(t, prefixes, 2)
	require.Equal(t, netip.MustParseAddr("2001:db8::fe"), gateways(s, prefixes)[1])
}

func TestAdoptedMTU(t *testing.T) {
	for _, tc := range []struct {
		name    string
		mtu     uint32
		options string
	}{
		{"node interface MTU", 0, "mtu=1400"},
		{"separate interface MTU", 1500, "mtu=1400"},
		{"DHCP inherits interface MTU", 1400, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			have := &fabricv1.Subnet{Spec: fabricv1.SubnetSpec{EnableDHCP: true, Mtu: tc.mtu, DHCPv4Options: tc.options}}
			want := &fabricv1.Subnet{Spec: fabricv1.SubnetSpec{EnableDHCP: true, Mtu: 1400, DHCPv4Options: "mtu=1400"}}
			ordinary := want.DeepCopy()
			keepDHCPOptions(&have.Spec, &ordinary.Spec, false)
			require.Equal(t, want.Spec, ordinary.Spec)

			keepDHCPOptions(&have.Spec, &want.Spec, true)
			require.Empty(t, adoptionChanges(have, want))
			changes, err := pending(have, want)
			require.NoError(t, err)
			require.Empty(t, changes)
			require.Equal(t, tc.mtu, want.Spec.Mtu)
			require.Equal(t, tc.options, want.Spec.DHCPv4Options)
		})
	}

	// A genuine change must still fail the takeover check.
	have := &fabricv1.Subnet{Spec: fabricv1.SubnetSpec{EnableDHCP: true, DHCPv4Options: "mtu=1400"}}
	want := &fabricv1.Subnet{Spec: fabricv1.SubnetSpec{EnableDHCP: true, Mtu: 1300, DHCPv4Options: "mtu=1300"}}
	keepDHCPOptions(&have.Spec, &want.Spec, true)
	require.Equal(t, []string{"dhcpV4Options", "mtu"}, adoptionChanges(have, want))
}

func TestLoadBalancerClaimers(t *testing.T) {
	subnet := netapitest.Subnet("tenant", "s", "n", "10.0.1.0/24")
	balancer := func(namespace string) *netv1.LoadBalancer {
		b := netapitest.LoadBalancer(namespace, "lb", "")
		b.Spec.Frontend = netv1.Frontend{Internal: &netv1.InternalFrontend{
			SubnetRef: netv1.ObjectRef{Namespace: subnet.Namespace, Name: subnet.Name},
			Address:   "10.0.1.5",
		}}
		return b
	}
	// A requested fixed address is not a claim. A previously permitted
	// frontend keeps its allocated address even when it is now refused.
	refused := balancer("foreign")
	netapi.Refuse(&refused.Status.Status, 1, netv1.ReasonNotPermitted, "not a platform namespace")
	held := refused.DeepCopy()
	held.Namespace, held.Status.Address = "former", "10.0.1.5"

	scheme, err := netapi.NewScheme()
	require.NoError(t, err)
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		refused, held, balancer("unprocessed"), balancer("platform"), balancer("tenant"),
	).Build()
	r := &reconciler{client: c}
	cfg := netapi.DefaultConfig()
	cfg.PlatformNamespaces = []string{"platform"}
	got, err := r.claimers(t.Context(), cfg, subnet)
	require.NoError(t, err)
	require.Equal(t, "LoadBalancer former/lb, LoadBalancer platform/lb, LoadBalancer tenant/lb", got)
}
