package controller

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

func TestEnqueueAddTerminatingIPPoolGoesToDelete(t *testing.T) {
	fc, err := newFakeControllerWithOptions(t, nil)
	require.NoError(t, err)
	c := fc.fakeController
	c.addOrUpdateIPPoolQueue = newTypedRateLimitingQueue[string]("AddIPPool", nil)
	c.deleteIPPoolQueue = newTypedRateLimitingQueue[*fabricv1.IPPool]("DeleteIPPool", nil)
	now := metav1.Now()

	c.enqueueAddIPPool(&fabricv1.IPPool{ObjectMeta: metav1.ObjectMeta{Name: "p", DeletionTimestamp: &now}})

	require.Equal(t, 1, c.deleteIPPoolQueue.Len())
	require.Zero(t, c.addOrUpdateIPPoolQueue.Len())
}

func TestUnchangedIPCRStillRefreshesSubnetStatus(t *testing.T) {
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{IPs: []*fabricv1.IP{{
		ObjectMeta: metav1.ObjectMeta{Name: "a.default", Labels: map[string]string{
			util.SubnetNameLabel: "s", util.NodeNameLabel: "", "s": "",
		}},
		Spec: fabricv1.IPSpec{
			PodName: "a", Namespace: "default", Subnet: "s", IPAddress: "10.0.0.2", V4IPAddress: "10.0.0.2",
			AttachIPs: []string{}, AttachMacs: []string{}, AttachSubnets: []string{},
		},
	}}})
	require.NoError(t, err)
	c := fc.fakeController

	require.NoError(t, c.createOrUpdateIPCR("a.default", "a", "10.0.0.2", "", "s", "default", "", ""))

	require.Eventually(t, func() bool { return c.updateSubnetStatusQueue.Len() == 1 }, time.Second, 10*time.Millisecond)
}
