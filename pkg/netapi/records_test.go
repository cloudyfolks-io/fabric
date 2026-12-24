package netapi_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/netapitest"
)

func TestRecords(t *testing.T) {
	api := netapitest.Start(t)
	ctx := context.Background()
	owner := netapi.Owner{Kind: "Subnet", Namespace: "a", Name: "s", UID: "u1"}

	t.Run("keeps what the engine wrote", func(t *testing.T) {
		record := func(mtu uint32) *fabricv1.Subnet {
			return &fabricv1.Subnet{
				ObjectMeta: metav1.ObjectMeta{Name: "records-s"},
				Spec:       fabricv1.SubnetSpec{CIDRBlock: "10.1.0.0/24", Mtu: mtu},
			}
		}
		require.NoError(t, netapi.ApplyRecord(ctx, api.Client, owner, record(1400)))
		t.Cleanup(func() { require.NoError(t, netapi.DeleteRecord(ctx, api.Client, owner, record(0))) })

		got := record(0)
		require.NoError(t, api.Client.Get(ctx, client.ObjectKeyFromObject(got), got))
		require.Equal(t, "u1", got.Labels[netv1.LabelOwnerUID])
		got.Spec.Default, got.Spec.NatOutgoing, got.Spec.Private, got.Spec.GatewayNode = true, true, true, "node1"
		require.NoError(t, api.Client.Update(ctx, got))

		require.NoError(t, netapi.ApplyRecord(ctx, api.Client, owner, record(1300)))
		require.NoError(t, api.Client.Get(ctx, client.ObjectKeyFromObject(got), got))
		require.EqualValues(t, 1300, got.Spec.Mtu)
		require.True(t, got.Spec.Default, "default")
		require.True(t, got.Spec.NatOutgoing, "natOutgoing")
		require.True(t, got.Spec.Private, "private")
		require.Equal(t, "node1", got.Spec.GatewayNode)
	})

	t.Run("takes over a record without an owner, never one of another object", func(t *testing.T) {
		record := func() *fabricv1.Vpc {
			return &fabricv1.Vpc{ObjectMeta: metav1.ObjectMeta{Name: "records-taken"}}
		}
		require.NoError(t, api.Client.Create(ctx, record()))
		t.Cleanup(func() { require.NoError(t, client.IgnoreNotFound(api.Client.Delete(ctx, record()))) })
		require.NoError(t, netapi.ApplyRecord(ctx, api.Client, owner, record()))

		thief := netapi.Owner{Kind: "Subnet", Namespace: "b", Name: "s", UID: "u2"}
		require.ErrorIs(t, netapi.ApplyRecord(ctx, api.Client, thief, record()), netapi.ErrRecordTaken)
		got := record()
		require.NoError(t, api.Client.Get(ctx, client.ObjectKeyFromObject(got), got))
		require.Equal(t, "u1", got.Labels[netv1.LabelOwnerUID])

		// The same object, made again from a backup, has another UID.
		restored := owner
		restored.UID = "u3"
		require.NoError(t, netapi.ApplyRecord(ctx, api.Client, restored, record()))
		require.NoError(t, api.Client.Get(ctx, client.ObjectKeyFromObject(got), got))
		require.Equal(t, "u3", got.Labels[netv1.LabelOwnerUID])
	})

	t.Run("writes a Vpc without a BFD port and takes a field back", func(t *testing.T) {
		record := func(external bool) *fabricv1.Vpc {
			return &fabricv1.Vpc{
				ObjectMeta: metav1.ObjectMeta{Name: "records-v"},
				Spec:       fabricv1.VpcSpec{EnableExternal: external},
			}
		}
		require.NoError(t, netapi.ApplyRecord(ctx, api.Client, owner, record(true)))
		require.NoError(t, netapi.ApplyRecord(ctx, api.Client, owner, record(false)))
		got := record(true)
		require.NoError(t, api.Client.Get(ctx, client.ObjectKeyFromObject(got), got))
		require.False(t, got.Spec.EnableExternal)

		require.NoError(t, netapi.DeleteRecord(ctx, api.Client, netapi.Owner{UID: "other"}, record(false)))
		require.NoError(t, api.Client.Get(ctx, client.ObjectKeyFromObject(got), got))
		require.NoError(t, netapi.DeleteRecord(ctx, api.Client, owner, record(false)))
		require.Error(t, api.Client.Get(ctx, client.ObjectKeyFromObject(got), got))
	})
}
