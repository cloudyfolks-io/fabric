package controller

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	corelisters "k8s.io/client-go/listers/core/v1"

	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

func TestDeletePolicyRouteForNodeSelectsByOwner(t *testing.T) {
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{})
	require.NoError(t, err)
	c := fc.fakeController

	fc.mockOvnClient.EXPECT().ListLogicalRouterPolicies(c.config.ClusterRouter, util.NodeRouterPolicyPriority,
		map[string]string{"vendor": util.VendorTag, "node": "gone"}, false).
		Return([]*ovnnb.LogicalRouterPolicy{{UUID: "gone-v4"}}, nil)
	fc.mockOvnClient.EXPECT().DeleteLogicalRouterPolicyByUUID(c.config.ClusterRouter, "gone-v4").Return(nil)

	require.NoError(t, c.deletePolicyRouteForNode("gone"))
}

type staleNodeList struct{ corelisters.NodeLister }

func (staleNodeList) List(labels.Selector) ([]*corev1.Node, error) { return nil, nil }

func TestGcNodeKeepsPoliciesOfANodeThatJoinedSinceTheList(t *testing.T) {
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Nodes: []*corev1.Node{{ObjectMeta: metav1.ObjectMeta{Name: "joined"}}},
	})
	require.NoError(t, err)
	c := fc.fakeController
	c.nodesLister = staleNodeList{c.nodesLister}

	policies := []*ovnnb.LogicalRouterPolicy{
		{UUID: "joined", ExternalIDs: map[string]string{"node": "joined"}},
		{UUID: "gone", ExternalIDs: map[string]string{"node": "gone"}},
		{UUID: "unowned"},
	}
	fc.mockOvnClient.EXPECT().ListLogicalRouterPolicies(c.config.ClusterRouter, util.NodeRouterPolicyPriority, gomock.Any(), false).Return(policies, nil)
	fc.mockOvnClient.EXPECT().ListLogicalRouterPolicies(c.config.ClusterRouter, util.GatewayRouterPolicyPriority, gomock.Any(), false).Return(nil, nil)
	fc.mockOvnClient.EXPECT().DeleteLogicalRouterPolicyByUUID(c.config.ClusterRouter, "gone").Return(nil)

	require.NoError(t, c.gcNode())
}
