package controller

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/netapitest"
)

func TestPortVIPsFor(t *testing.T) {
	scheme, err := netapi.NewScheme()
	require.NoError(t, err)
	pip := &netv1.PrivateIP{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "v"},
		Spec:       netv1.PrivateIPSpec{SubnetRef: netv1.LocalRef{Name: "s"}, Holders: []netv1.WorkloadRef{{Kind: netv1.WorkloadPod, Name: "a"}}},
		Status:     netv1.PrivateIPStatus{Addresses: []string{"10.0.1.10"}},
	}
	netapi.Accept(&pip.Status.Status, 0)
	var failure error
	reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		&netv1.Subnet{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "s"}, Status: netv1.SubnetStatus{OVNName: "sw"}},
		pip,
	).WithInterceptorFuncs(interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if failure != nil {
				return failure
			}
			return c.List(ctx, list, opts...)
		},
	}).Build()

	// The programmed state has another address than the object, to tell them apart.
	nb := netapitest.NewDeps(t).OVN
	require.NoError(t, nb.CreateBareLogicalSwitch("sw"))
	require.NoError(t, nb.CreateVirtualLogicalSwitchPort("pip:ns:v", "sw", "10.0.1.11"))
	require.NoError(t, nb.SetVirtualLogicalSwitchPortVirtualParents("pip:ns:v", "a.ns.net1.ns.ovn"))
	owner := netapi.Owner{Kind: "PrivateIP", Namespace: "ns", Name: "v", UID: "u"}
	require.NoError(t, nb.SetLogicalSwitchPortExternalIDs("pip:ns:v", owner.ExternalIDs(netapi.WriterPrivateIP)))

	config := netapi.DefaultConfig()
	c := &Controller{config: &Configuration{}, OVNNbClient: nb, publicAPI: publicAPI{reader: reader, config: func() netapi.Config { return config }}}
	pod := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "a"}}
	nets := []*fabricNet{
		{ProviderName: "ovn", Subnet: &fabricv1.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "ovn-default"}}},
		{ProviderName: "net1.ns.ovn", Subnet: &fabricv1.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "sw"}}},
	}
	read := map[string][]string{"sw.net1.ns.ovn": {"10.0.1.10"}}
	programmed := map[string][]string{"sw.net1.ns.ovn": {"10.0.1.11"}}

	require.Equal(t, read, c.portVIPsFor(pod, nets))

	config.DryRun = true
	require.Equal(t, programmed, c.portVIPsFor(pod, nets))

	config.DryRun = false
	failure = errors.New("no API server")
	require.Equal(t, programmed, c.portVIPsFor(pod, nets))

	require.Empty(t, (&Controller{}).portVIPsFor(pod, nets))
}
