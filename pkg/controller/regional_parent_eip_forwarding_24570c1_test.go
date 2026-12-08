package controller

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

func TestRegionalEIPParentForwardsOptOut(t *testing.T) {
	lb := makeUnifiedLB("parent", fabricv1.LoadBalancerFrontend{OvnEip: "eip1"})
	lb.Annotations = map[string]string{util.ServiceHealthCheck: "false"}
	fixture, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		LoadBalancers: []*fabricv1.LoadBalancer{lb},
		OvnEips:       []*fabricv1.OvnEip{makeUnifiedLBEip("eip1", "192.0.2.9", util.OvnEipTypeNAT, "pubnet")},
	})
	require.NoError(t, err)
	controller := fixture.fakeController
	require.NoError(t, controller.handleAddOrUpdateLoadBalancer(lb.Name))
	child, err := controller.config.FabricClient.FabricV1().RouterLBRules().Get(context.Background(), lbChildName(lb.Name), metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, "false", child.Annotations[util.ServiceHealthCheck], "EIP router child must receive parent opt-out")
}
