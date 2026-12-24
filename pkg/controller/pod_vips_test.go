package controller

import (
	"testing"

	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
)

func TestPortVIPsFor(t *testing.T) {
	scheme, err := netapi.NewScheme()
	require.NoError(t, err)
	reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		&netv1.Subnet{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "s"}, Status: netv1.SubnetStatus{OVNName: "sw"}},
		&netv1.PrivateIP{
			ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "v"},
			Spec:       netv1.PrivateIPSpec{SubnetRef: netv1.LocalRef{Name: "s"}, Holders: []netv1.WorkloadRef{{Kind: netv1.WorkloadPod, Name: "a"}}},
			Status:     netv1.PrivateIPStatus{Addresses: []string{"10.0.1.10"}},
		},
	).Build()
	config := netapi.DefaultConfig()
	c := &Controller{publicAPI: publicAPI{reader: reader, config: func() netapi.Config { return config }}}
	pod := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "a"}}
	nets := []*fabricNet{
		{ProviderName: "ovn", Subnet: &fabricv1.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "ovn-default"}}},
		{ProviderName: "net1.ns.ovn", Subnet: &fabricv1.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "sw"}}},
	}

	require.Equal(t, map[string][]string{"sw.net1.ns.ovn": {"10.0.1.10"}}, c.portVIPsFor(pod, nets))

	config.DryRun = true
	require.Empty(t, c.portVIPsFor(pod, nets))

	require.Empty(t, (&Controller{}).portVIPsFor(pod, nets))
}
