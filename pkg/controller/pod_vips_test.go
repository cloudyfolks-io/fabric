package controller

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clienttesting "k8s.io/client-go/testing"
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

	// The port of a Vip has no owner until its PrivateIP takes it, and a port of
	// spec.vips of the Subnet is not one.
	require.NoError(t, nb.CreateVirtualLogicalSwitchPort("lb", "sw", "10.0.1.20"))
	require.NoError(t, nb.SetVirtualLogicalSwitchPortVirtualParents("lb", "a.ns.net1.ns.ovn,b.ns.net1.ns.ovn"))
	require.NoError(t, nb.CreateVirtualLogicalSwitchPort("sw-vip-10.0.1.21", "sw", "10.0.1.21"))
	require.NoError(t, nb.SetVirtualLogicalSwitchPortVirtualParents("sw-vip-10.0.1.21", "a.ns.net1.ns.ovn"))
	vips := vipObjects(t, &testVip{ObjectMeta: metav1.ObjectMeta{Name: "lb"}})

	config := netapi.DefaultConfig()
	c := &Controller{config: &Configuration{DynamicClient: vips}, OVNNbClient: nb, publicAPI: publicAPI{reader: reader, config: func() netapi.Config { return config }}}
	pod := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "a"}}
	nets := []*fabricNet{
		{ProviderName: "ovn", Subnet: &fabricv1.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "ovn-default"}}},
		{ProviderName: "net1.ns.ovn", Subnet: &fabricv1.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "sw"}}},
	}
	read := map[string][]string{"sw.net1.ns.ovn": {"10.0.1.10"}}
	programmed := map[string][]string{"sw.net1.ns.ovn": {"10.0.1.11", "10.0.1.20"}}

	got, err := c.portVIPsFor(pod, nets)
	require.NoError(t, err)
	require.Equal(t, read, got)

	config.DryRun = true
	got, err = c.portVIPsFor(pod, nets)
	require.NoError(t, err)
	require.Equal(t, programmed, got)

	config.DryRun = false
	failure = errors.New("no API server")
	got, err = c.portVIPsFor(pod, nets)
	require.NoError(t, err)
	require.Equal(t, programmed, got)

	// If neither API is available, postpone the port-security rewrite.
	// Including every virtual parent grants unrelated addresses, while
	// ignoring legacy ports would drop the active load-balancer address.
	vips.PrependReactor("get", "vips", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, failure
	})
	partial, err := c.getVirtualIPs(pod, nets)
	require.ErrorIs(t, err, failure)
	require.Nil(t, partial)

	got, err = (&Controller{}).portVIPsFor(pod, nets)
	require.NoError(t, err)
	require.Empty(t, got)
}
