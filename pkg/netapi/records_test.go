package netapi_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/netapitest"
)

// blind is a cache that has not seen the record yet.
type blind struct{ client.Client }

func (blind) Get(_ context.Context, key client.ObjectKey, _ client.Object, _ ...client.GetOption) error {
	return k8serrors.NewNotFound(schema.GroupResource{}, key.Name)
}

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
		enableLb := true
		got.Spec.Protocol, got.Spec.Provider, got.Spec.Vpc = fabricv1.ProtocolIPv4, "ovn", "ovn-cluster"
		got.Spec.Gateway, got.Spec.GatewayType, got.Spec.EnableLb = "10.1.0.1", "distributed", &enableLb
		got.Spec.ExcludeIps = []string{"10.1.0.1"}
		got.Annotations = map[string]string{"other": "kept"}
		require.NoError(t, api.Client.Update(ctx, got))

		require.NoError(t, netapi.ApplyRecord(ctx, api.Client, owner, record(1300)))
		require.NoError(t, api.Client.Get(ctx, client.ObjectKeyFromObject(got), got))
		require.EqualValues(t, 1300, got.Spec.Mtu)
		require.Equal(t, "10.1.0.1", got.Spec.Gateway)
		require.Equal(t, "ovn-cluster", got.Spec.Vpc)
		require.Equal(t, "ovn", got.Spec.Provider)
		require.Equal(t, "distributed", got.Spec.GatewayType)
		require.Equal(t, &enableLb, got.Spec.EnableLb)
		require.Equal(t, []string{"10.1.0.1"}, got.Spec.ExcludeIps)
		require.Equal(t, "kept", got.Annotations["other"])

		// Nothing to change is no write.
		version := got.ResourceVersion
		require.NoError(t, netapi.ApplyRecord(ctx, api.Client, owner, record(1300)))
		require.NoError(t, api.Client.Get(ctx, client.ObjectKeyFromObject(got), got))
		require.Equal(t, version, got.ResourceVersion)
	})

	t.Run("switches off and empties what another writer set", func(t *testing.T) {
		record := func() *fabricv1.Subnet {
			return &fabricv1.Subnet{
				ObjectMeta: metav1.ObjectMeta{Name: "records-adopted"},
				Spec:       fabricv1.SubnetSpec{CIDRBlock: "10.3.0.0/24", Gateway: "10.3.0.1"},
			}
		}
		old := record()
		old.TypeMeta = metav1.TypeMeta{APIVersion: fabricv1.SchemeGroupVersion.String(), Kind: "Subnet"}
		old.Spec.NatOutgoing, old.Spec.Private, old.Spec.Default = true, true, true
		old.Spec.AllowSubnets = []string{"10.2.0.0/24"}
		old.Spec.ExcludeIps = []string{"10.3.0.1", "10.3.0.9"}
		require.NoError(t, api.Client.Patch(ctx, old, client.Apply, client.FieldOwner("bedrock"))) //nolint:staticcheck // the writer of the adopted record
		t.Cleanup(func() { require.NoError(t, netapi.DeleteRecord(ctx, api.Client, owner, record())) })

		require.NoError(t, netapi.ApplyRecord(ctx, api.Client, owner, record()))
		got := record()
		require.NoError(t, api.Client.Get(ctx, client.ObjectKeyFromObject(got), got))
		require.False(t, got.Spec.NatOutgoing, "natOutgoing")
		require.False(t, got.Spec.Private, "private")
		require.False(t, got.Spec.Default, "default")
		require.Empty(t, got.Spec.AllowSubnets)
		require.Equal(t, []string{"10.3.0.1"}, got.Spec.ExcludeIps)

		want := record()
		want.Spec.ExcludeIps = []string{"10.3.0.5"}
		require.NoError(t, netapi.ApplyRecord(ctx, api.Client, owner, want))
		require.NoError(t, api.Client.Get(ctx, client.ObjectKeyFromObject(got), got))
		require.Equal(t, []string{"10.3.0.1", "10.3.0.5"}, got.Spec.ExcludeIps)
	})

	t.Run("keeps what others write in a record with owned fields", func(t *testing.T) {
		record := func(mtu uint32) *fabricv1.Subnet {
			return &fabricv1.Subnet{
				ObjectMeta: metav1.ObjectMeta{Name: "records-shared"},
				Spec:       fabricv1.SubnetSpec{CIDRBlock: "10.4.0.0/24", Gateway: "10.4.0.1", Mtu: mtu},
			}
		}
		old := record(1400)
		old.Spec.Namespaces, old.Spec.NatOutgoing = []string{"a"}, true
		require.NoError(t, api.Client.Create(ctx, old))
		t.Cleanup(func() { require.NoError(t, netapi.DeleteRecord(ctx, api.Client, owner, record(0))) })

		require.NoError(t, netapi.ApplyRecordFields(ctx, api.Client, owner, record(0), "mtu"))
		got := record(0)
		require.NoError(t, api.Client.Get(ctx, client.ObjectKeyFromObject(got), got))
		require.Zero(t, got.Spec.Mtu, "an owned field that is left empty")
		require.Equal(t, []string{"a"}, got.Spec.Namespaces)
		require.True(t, got.Spec.NatOutgoing)
		require.Equal(t, "u1", got.Labels[netv1.LabelOwnerUID])
	})

	t.Run("never takes a record over on a stale read", func(t *testing.T) {
		record := func() *fabricv1.Vpc {
			return &fabricv1.Vpc{ObjectMeta: metav1.ObjectMeta{Name: "records-stale"}}
		}
		require.NoError(t, netapi.ApplyRecord(ctx, api.Client, owner, record()))
		t.Cleanup(func() { require.NoError(t, netapi.DeleteRecord(ctx, api.Client, owner, record())) })

		other := netapi.Owner{Kind: "Subnet", Namespace: "b", Name: "s", UID: "u2"}
		err := netapi.ApplyRecord(ctx, blind{api.Client}, other, record())
		require.True(t, k8serrors.IsAlreadyExists(err), "%v", err)
		got := record()
		require.NoError(t, api.Client.Get(ctx, client.ObjectKeyFromObject(got), got))
		require.Equal(t, "u1", got.Labels[netv1.LabelOwnerUID])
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
