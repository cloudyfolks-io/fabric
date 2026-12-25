package netapi_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

func TestOwner(t *testing.T) {
	owner := netapi.Owner{Kind: "ElasticIP", Namespace: "ns", Name: "ip", UID: "u1"}
	value := owner.Value(netapi.WriterProgram)
	require.Equal(t, "program/ElasticIP/ns/ip/u1", value)
	writer, got, err := netapi.ParseOwner(value)
	require.NoError(t, err)
	require.Equal(t, netapi.WriterProgram, writer)
	require.Equal(t, owner, got)

	_, got, err = netapi.ParseOwner("gateway/Gateway//gw/")
	require.NoError(t, err)
	require.Equal(t, netapi.Owner{Kind: "Gateway", Name: "gw"}, got)

	for _, bad := range []string{"", "a/b/c/d", "a/b/c//e", "/b/c/d/e", "a/b/c/d/e/f"} {
		_, _, err := netapi.ParseOwner(bad)
		require.Error(t, err, bad)
	}
	require.True(t, netapi.Owned(owner.ExternalIDs(netapi.WriterProgram)))
	require.False(t, netapi.Owned(map[string]string{"vendor": util.VendorTag}))
}

func TestACLPriorities(t *testing.T) {
	first := netapi.SecurityGroupRulePriority(1000, false)
	last := netapi.SecurityGroupRulePriority(1, true)
	require.Equal(t, netapi.ACLPrioritySecurityGroupRuleFirst, first)
	require.Equal(t, netapi.ACLPrioritySecurityGroupRuleLast, last)
	require.Greater(t, netapi.SecurityGroupRulePriority(10, false), netapi.SecurityGroupRulePriority(11, true))
	require.Greater(t, netapi.SecurityGroupRulePriority(10, true), netapi.SecurityGroupRulePriority(10, false))
	require.Greater(t, netapi.ACLPriorityPlatformAllow, netapi.ACLPriorityIsolationBase)
}

func TestParseConfig(t *testing.T) {
	cfg, err := netapi.ParseConfig(nil)
	require.NoError(t, err)
	require.Equal(t, netapi.DefaultConfig(), cfg)

	cfg, err = netapi.ParseConfig(map[string]string{
		"reserved-cidrs": "10.96.0.0/12, 100.64.0.0/16", "platform-namespaces": "kube-system,platform",
		"vrf-range": "2000-3000", "reserved-vrf-ids": "2001,2002", "default-subnet-mtu": "1400",
		"default-dns-servers": "1.1.1.1", "xds-port": "19000", "dry-run": "true", "transit-cidr": "100.100.0.0/16",
	})
	require.NoError(t, err)
	require.Equal(t, []string{"10.96.0.0/12", "100.64.0.0/16", "100.100.0.0/16", "100.96.0.0/16"}, cfg.ReservedCIDRs)
	require.Equal(t, []uint32{2001, 2002}, cfg.ReservedVRFs)
	require.EqualValues(t, 2000, cfg.VRFFirst)
	require.EqualValues(t, 3000, cfg.VRFLast)
	require.True(t, cfg.DryRun)

	for key, value := range map[string]string{
		"reserved-cidrs": "10.0.0.1/8", "transit-cidr": "x", "vrf-range": "3000-2000", "reserved-vrf-ids": "a",
		"default-subnet-mtu": "100", "default-dns-servers": "x", "xds-port": "0", "dry-run": "maybe",
	} {
		_, err := netapi.ParseConfig(map[string]string{key: value})
		require.ErrorContains(t, err, key)
	}
}

func TestMayAttach(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(clientgoscheme.Scheme).WithObjects(
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "team", Labels: map[string]string{"a": "b"}}},
	).Build()
	cfg := netapi.DefaultConfig()
	subnet := func(a netv1.AllowedNamespaces) *netv1.Subnet {
		return &netv1.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "s", Namespace: "own"}, Spec: netv1.SubnetSpec{AllowedNamespaces: a}}
	}
	selected := netv1.AllowedNamespaces{From: "Selector", Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"a": "b"}}}
	for _, tc := range []struct {
		namespace string
		allowed   netv1.AllowedNamespaces
		want      bool
	}{
		{"own", netv1.AllowedNamespaces{}, true},
		{"team", netv1.AllowedNamespaces{From: "Same"}, false},
		{"team", netv1.AllowedNamespaces{From: "All"}, true},
		{"team", selected, true},
		{"gone", selected, false},
		{"kube-system", netv1.AllowedNamespaces{}, true},
	} {
		got, err := netapi.MayAttach(t.Context(), c, cfg, tc.namespace, subnet(tc.allowed))
		require.NoError(t, err)
		require.Equal(t, tc.want, got, "%s %+v", tc.namespace, tc.allowed)
	}
}
