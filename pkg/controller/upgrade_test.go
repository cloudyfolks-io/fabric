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
