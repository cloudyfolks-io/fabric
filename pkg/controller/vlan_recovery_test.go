package controller

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

func TestConflictingVlansAreRecheckedWhenAPeerChanges(t *testing.T) {
	vlan := func(name string, id int) *fabricv1.Vlan {
		return &fabricv1.Vlan{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: fabricv1.VlanSpec{ID: id, Provider: "net"}}
	}
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Vlans: []*fabricv1.Vlan{vlan("peer", 10), vlan("other", 11)}})
	require.NoError(t, err)
	c := fc.fakeController
	c.addVlanQueue = newTypedRateLimitingQueue[string]("AddVlan", nil)
	c.updateVlanQueue = newTypedRateLimitingQueue[string]("UpdateVlan", nil)
	c.delVlanQueue = newTypedRateLimitingQueue[string]("DelVlan", nil)

	for name, change := range map[string]func(){
		"delete":    func() { c.enqueueDelVlan(vlan("gone", 10)) },
		"id change": func() { c.enqueueUpdateVlan(vlan("moved", 10), vlan("moved", 12)) },
	} {
		change()
		require.Equal(t, 1, c.addVlanQueue.Len(), name)
		key, _ := c.addVlanQueue.Get()
		require.Equal(t, "peer", key, name)
		c.addVlanQueue.Done(key)
	}
}

func TestVlanConflictClearsOnIDZero(t *testing.T) {
	vlan := &fabricv1.Vlan{ObjectMeta: metav1.ObjectMeta{Name: "a"}, Status: fabricv1.VlanStatus{Conflict: true}}
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Vlans: []*fabricv1.Vlan{vlan}})
	require.NoError(t, err)

	got := vlan.DeepCopy()
	require.NoError(t, fc.fakeController.checkVlanConflict(got))
	require.False(t, got.Status.Conflict)
}

func TestDeletingSubnetReleasesADisabledMcastQuerier(t *testing.T) {
	now := metav1.Now()
	subnet := &fabricv1.Subnet{
		ObjectMeta: metav1.ObjectMeta{Name: "s", DeletionTimestamp: &now, Finalizers: []string{util.FabricControllerFinalizer}},
		Status:     fabricv1.SubnetStatus{McastQuerierIP: "10.0.0.2", McastQuerierMAC: "02:00:00:00:00:02"},
	}
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Subnets: []*fabricv1.Subnet{subnet}})
	require.NoError(t, err)
	c := fc.fakeController
	ips := c.config.FabricClient.FabricV1().IPs()
	name := fmt.Sprintf(util.McastQuerierName, "s")
	_, err = ips.Create(context.Background(), &fabricv1.IP{ObjectMeta: metav1.ObjectMeta{Name: name}}, metav1.CreateOptions{})
	require.NoError(t, err)
	fc.mockOvnClient.EXPECT().ListLogicalSwitch(false, gomock.Any()).Return(nil, nil)

	require.NoError(t, c.handleAddOrUpdateSubnet("s"))
	_, err = ips.Get(context.Background(), name, metav1.GetOptions{})
	require.True(t, k8serrors.IsNotFound(err), "querier IP kept: %v", err)

	c.delIPQueue = newTypedRateLimitingQueue[*fabricv1.IP]("DelIP", nil)
	c.enqueueDelIP(&fabricv1.IP{ObjectMeta: metav1.ObjectMeta{Name: name}})
	require.Equal(t, 1, c.delIPQueue.Len())
}
