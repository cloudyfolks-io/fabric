package controller

import (
	"testing"

	"github.com/ovn-kubernetes/libovsdb/model"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/utils/set"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/ipam"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/netapitest"
	ovsclient "github.com/cloudyfolks-io/fabric/pkg/ovsdb/client"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

// A cluster may still hold objects of the kinds that are gone when the controller starts.
// Their rows stay until a person removes the objects.

func TestGCKeepsLoadBalancersThatTheEngineDoesNotName(t *testing.T) {
	for _, enableLb := range []bool{true, false} {
		c, nb := gcController(t)
		c.config.EnableLb = enableLb
		c.config.ClusterTCPLoadBalancer = "cluster-tcp-loadbalancer"
		transact(t, nb,
			// the row of an OvnDnatRule is named like the rule
			&ovnnb.LoadBalancer{Name: "ssh", ExternalIDs: ids(false)},
			&ovnnb.LoadBalancer{Name: "vpc-gone-tcp-load", ExternalIDs: ids(false)},
			&ovnnb.LoadBalancer{Name: "vpc-gone-udp-sess-load", ExternalIDs: ids(false)},
		)
		require.NoError(t, c.gcLoadBalancer())
		require.Equal(t, []string{"ssh"}, rowNames(t, nb, func(r ovnnb.LoadBalancer) string { return r.Name }), "enable-lb=%v", enableLb)
	}
}

func oldEipObject(name, subnet, kind string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": fabricv1.SchemeGroupVersion.String(), "kind": "OvnEip",
		"metadata": map[string]any{"name": name},
		"spec":     map[string]any{"externalSubnet": subnet, "type": kind},
	}}
}

func TestInitIPAMRestoresLegacyLspUntilGC(t *testing.T) {
	const name, address = "vpc1-public", "192.0.2.2"
	fc := newExternalPortController(t, &fabricv1.Vpc{ObjectMeta: metav1.ObjectMeta{Name: "vpc1"}})
	c, nb := fc.fakeController, netapitest.NewNB(t)
	c.OVNNbClient = nb
	require.NoError(t, nb.CreateBareLogicalSwitch("public"))
	require.NoError(t, nb.CreateBareLogicalSwitchPort("public", name, address, externalPortMAC))
	// A stale spec and an absent type label do not change the assigned address.
	eip := legacyEip(name, "public", util.OvnEipTypeLSP, "192.0.2.77", externalPortMAC)
	eip.SetLabels(nil)
	eip.Object["status"] = map[string]any{"v4Ip": address, "macAddress": externalPortMAC}
	createLegacyEip(t, c, eip)
	require.NoError(t, c.InitIPAM())

	subnet, err := c.subnetsLister.Get("public")
	require.NoError(t, err)
	usage := func() string {
		t.Helper()
		count, err := c.calculateUsingIPs(subnet, nil, nil)
		require.NoError(t, err)
		return count.String()
	}
	require.Equal(t, "1", usage())
	checkHeld := func() {
		t.Helper()
		_, _, _, err := c.ipam.GetStaticAddress("tenant", "tenant", address, nil, "public", true)
		require.ErrorIs(t, err, ipam.ErrConflict)
	}
	checkHeld()
	got, _, _, err := c.ipam.GetRandomAddress("another", "another", nil, "public", "", nil, true)
	require.NoError(t, err)
	require.NotEqual(t, address, got)
	c.ipam.ReleaseAddressByPod("another", "public")
	// Removing a router port with the same name must not free the switch port.
	require.NoError(t, c.handleDelVpcExternalSubnet("vpc1", "public"))
	checkHeld()

	lastNoPodLSP.Clear()
	require.NoError(t, c.markAndCleanLSP())
	require.NoError(t, c.config.DynamicClient.Resource(ovnEipResource).Delete(t.Context(), name, metav1.DeleteOptions{}))
	require.NoError(t, c.markAndCleanLSP())
	checkHeld() // GC has marked the orphan but its port is still live.
	require.NoError(t, c.markAndCleanLSP())
	port, err := nb.GetLogicalSwitchPort(name, true)
	require.NoError(t, err)
	require.Nil(t, port)
	require.Equal(t, "0", usage())
	_, _, _, err = c.ipam.GetStaticAddress("tenant", "tenant", address, nil, "public", true)
	require.NoError(t, err)
}

func TestInitIPAMRestoresLegacyLspCreatedBeforeTheAddressWasRecorded(t *testing.T) {
	fc := newExternalPortController(t, &fabricv1.Vpc{ObjectMeta: metav1.ObjectMeta{Name: "vpc1"}})
	c, nb := fc.fakeController, netapitest.NewNB(t)
	c.OVNNbClient = nb
	for _, subnet := range []string{"public", "unrelated"} {
		require.NoError(t, nb.CreateBareLogicalSwitch(subnet))
		createLegacyEip(t, c, oldEipObject("bfd-"+subnet, "public", util.OvnEipTypeLSP))
	}
	require.NoError(t, nb.CreateBareLogicalSwitchPort("public", "bfd-public", "192.0.2.5", externalPortMAC))
	require.NoError(t, nb.CreateBareLogicalSwitchPort("unrelated", "bfd-unrelated", "192.0.2.6", "00:00:00:00:00:11"))
	require.NoError(t, c.InitIPAM())
	_, _, _, err := c.ipam.GetStaticAddress("tenant", "tenant", "192.0.2.5", nil, "public", true)
	require.ErrorIs(t, err, ipam.ErrConflict)
	_, _, _, err = c.ipam.GetStaticAddress("another", "another", "192.0.2.6", nil, "public", true)
	require.NoError(t, err)
}

func TestInitIPAMReservesDeletingLspOnlyWhileItsPortExists(t *testing.T) {
	fc := newExternalPortController(t, &fabricv1.Vpc{ObjectMeta: metav1.ObjectMeta{Name: "vpc1"}})
	c, nb := fc.fakeController, netapitest.NewNB(t)
	c.OVNNbClient = nb
	c.config.ExternalGatewaySwitch = "public"
	require.NoError(t, nb.CreateBareLogicalSwitch("public"))
	require.NoError(t, nb.CreateBareLogicalSwitchPort("public", "live", "192.0.2.3", externalPortMAC))
	now := metav1.Now()
	for name, ip := range map[string]string{"live": "192.0.2.3", "gone": "192.0.2.4"} {
		eip := legacyEip(name, "", util.OvnEipTypeLSP, ip, externalPortMAC)
		eip.SetDeletionTimestamp(&now)
		createLegacyEip(t, c, eip)
	}
	require.NoError(t, c.InitIPAM())
	_, _, _, err := c.ipam.GetStaticAddress("tenant", "tenant", "192.0.2.3", nil, "public", true)
	require.ErrorIs(t, err, ipam.ErrConflict)
	_, _, _, err = c.ipam.GetStaticAddress("another", "another", "192.0.2.4", nil, "public", true)
	require.NoError(t, err)
	require.NoError(t, nb.DeleteLogicalSwitchPort("live"))
	require.NoError(t, c.markAndCleanLSP())
	_, _, _, err = c.ipam.GetStaticAddress("tenant", "tenant", "192.0.2.3", nil, "public", true)
	require.NoError(t, err)
}

func TestGCKeepsThePortOfAnOldOvnEip(t *testing.T) {
	c, nb := gcController(t)
	_, err := c.config.DynamicClient.Resource(ovnEipResource).Create(t.Context(), oldEipObject("bfd-port", "external", util.OvnEipTypeLSP), metav1.CreateOptions{})
	require.NoError(t, err)
	kept := &ovnnb.LogicalSwitchPort{UUID: ovsclient.NamedUUID(), Name: "bfd-port"}
	stray := &ovnnb.LogicalSwitchPort{UUID: ovsclient.NamedUUID(), Name: "stray"}
	sw := &ovnnb.LogicalSwitch{Name: "external", Ports: []string{kept.UUID, stray.UUID}}
	transact(t, nb, []model.Model{kept, stray, sw}...)

	lastNoPodLSP.Clear()
	require.NoError(t, c.markAndCleanLSP())
	require.NoError(t, c.markAndCleanLSP())
	require.Equal(t, []string{"bfd-port"}, rowNames(t, nb, func(r ovnnb.LogicalSwitchPort) string { return r.Name }))
}

// The headless Service of an old RouterLBRule keeps its address on the load balancers of
// the router until somebody deletes it.
func TestTheLoadBalancersStayOnARouterWhileARuleServiceUsesThem(t *testing.T) {
	rule := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "rlr-web", Annotations: map[string]string{
		util.RouterLBRuleVipsAnnotation: "203.0.113.5", util.LogicalRouterAnnotation: "tenant",
	}}}
	fake, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Services: []*corev1.Service{rule}})
	require.NoError(t, err)
	// the mock expects no call, so a detach fails the test
	require.NoError(t, fake.fakeController.detachVpcLBsFromRouterIfUnused("tenant", "default/gone", set.New("vpc-tenant-tcp-load")))
}
