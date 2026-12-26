package providernetwork_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/netapitest"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/providernetwork"
)

func TestMain(m *testing.M) { netapitest.Main(m) }

func start(t *testing.T) (*netapitest.API, *netapitest.Fixture) {
	t.Helper()
	api := netapitest.Start(t)
	f := netapitest.NewDeps(t)
	api.Run(t, f.Deps, providernetwork.Setup)
	return api, f
}

func record(name string) *fabricv1.ProviderNetwork {
	return &fabricv1.ProviderNetwork{ObjectMeta: metav1.ObjectMeta{Name: name}}
}

func hasReason(pn *netv1.ProviderNetwork, condition, reason string) bool {
	c := meta.FindStatusCondition(pn.Status.Conditions, condition)
	return c != nil && c.Reason == reason && c.ObservedGeneration == pn.Generation
}

func TestRecordAndStatus(t *testing.T) {
	ctx := context.Background()
	api, _ := start(t)

	pn := netapitest.ProviderNetwork("pn-new")
	pn.Spec.ExcludeNodes = []string{"node9"}
	pn.Spec.CustomInterfaces = []netv1.CustomInterface{{Interface: "eth2", Nodes: []string{"node2"}}}
	api.Create(t, pn)
	rec := record("pn-new")
	api.Eventually(t, rec, func() bool { return rec.Labels[netv1.LabelOwnerName] == "pn-new" })
	require.Equal(t, "eth1", rec.Spec.DefaultInterface)
	require.Equal(t, []string{"node9"}, rec.Spec.ExcludeNodes)
	require.Equal(t, []fabricv1.CustomInterface{{Interface: "eth2", Nodes: []string{"node2"}}}, rec.Spec.CustomInterfaces)
	api.Eventually(t, pn, func() bool { return hasReason(pn, netv1.ConditionReady, netv1.ReasonPending) })

	for _, vlan := range []*fabricv1.Vlan{
		{ObjectMeta: metav1.ObjectMeta{Name: "pn-new-30"}, Spec: fabricv1.VlanSpec{ID: 30, Provider: "pn-new"}},
		{ObjectMeta: metav1.ObjectMeta{Name: "pn-new-0"}, Spec: fabricv1.VlanSpec{Provider: "pn-new"}},
	} {
		api.Create(t, vlan)
		t.Cleanup(func() { require.NoError(t, client.IgnoreNotFound(api.Client.Delete(ctx, vlan))) })
	}
	require.NoError(t, api.Client.Get(ctx, client.ObjectKeyFromObject(rec), rec))
	rec.Status.Ready, rec.Status.ReadyNodes, rec.Status.NotReadyNodes = false, []string{"node1"}, []string{"node2"}
	require.NoError(t, api.Client.Status().Update(ctx, rec))
	api.Eventually(t, pn, func() bool { return len(pn.Status.NotReadyNodes) == 1 })
	require.False(t, meta.IsStatusConditionTrue(pn.Status.Conditions, netv1.ConditionReady))

	require.NoError(t, api.Client.Get(ctx, client.ObjectKeyFromObject(rec), rec))
	rec.Status.Ready, rec.Status.ReadyNodes, rec.Status.NotReadyNodes = true, []string{"node1", "node2"}, nil
	require.NoError(t, api.Client.Status().Update(ctx, rec))
	api.Eventually(t, pn, func() bool { return meta.IsStatusConditionTrue(pn.Status.Conditions, netv1.ConditionReady) })
	require.Equal(t, []string{"node1", "node2"}, pn.Status.ReadyNodes)
	require.Equal(t, []int32{0, 30}, pn.Status.VLANs)
	require.True(t, meta.IsStatusConditionTrue(pn.Status.Conditions, netv1.ConditionAccepted))
}

func TestAdoption(t *testing.T) {
	ctx := context.Background()
	api, _ := start(t)
	existing := record("pn-adopt")
	existing.Spec.DefaultInterface = "bond0"
	existing.Spec.ExcludeNodes = []string{"node3"}
	other := record("pn-wrong")
	other.Spec.DefaultInterface = "bond1"
	api.Create(t, existing, other)

	pn := netapitest.ProviderNetwork("pn-adopt")
	pn.Spec.DefaultInterface = "bond0"
	wrong := netapitest.ProviderNetwork("pn-wrong")
	api.Create(t, pn, wrong)

	// The object states the whole spec, so one that leaves out an excluded node is refused.
	api.Eventually(t, pn, func() bool { return hasReason(pn, netv1.ConditionAccepted, netv1.ReasonConflict) })
	rec := record("pn-adopt")
	require.NoError(t, api.Client.Get(ctx, client.ObjectKeyFromObject(rec), rec))
	require.Empty(t, rec.Labels)
	require.Equal(t, []string{"node3"}, rec.Spec.ExcludeNodes)
	require.Eventually(t, func() bool {
		if api.Client.Get(ctx, client.ObjectKeyFromObject(pn), pn) != nil {
			return false
		}
		pn.Spec.ExcludeNodes = []string{"node3"}
		return api.Client.Update(ctx, pn) == nil
	}, wait, tick)
	api.Eventually(t, rec, func() bool { return rec.Labels[netv1.LabelOwnerName] == "pn-adopt" })
	require.Equal(t, []string{"node3"}, rec.Spec.ExcludeNodes)
	api.Eventually(t, wrong, func() bool { return hasReason(wrong, netv1.ConditionAccepted, netv1.ReasonConflict) })
	untouched := record("pn-wrong")
	require.NoError(t, api.Client.Get(ctx, client.ObjectKeyFromObject(untouched), untouched))
	require.Equal(t, "bond1", untouched.Spec.DefaultInterface)
	require.Empty(t, untouched.Labels)

	// The Vlans of a record that the object never owned do not keep it.
	vlan := &fabricv1.Vlan{ObjectMeta: metav1.ObjectMeta{Name: "pn-wrong-vlan"}, Spec: fabricv1.VlanSpec{ID: 6, Provider: "pn-wrong"}}
	api.Create(t, vlan)
	t.Cleanup(func() { require.NoError(t, client.IgnoreNotFound(api.Client.Delete(ctx, vlan))) })
	require.NoError(t, api.Client.Delete(ctx, wrong))
	require.Eventually(t, func() bool { return gone(api, wrong) }, wait, tick)
	require.NoError(t, api.Client.Get(ctx, client.ObjectKeyFromObject(untouched), untouched))
}

func TestNameTooLongForABridge(t *testing.T) {
	api, _ := start(t)
	pn := netapitest.ProviderNetwork("pn-much-too-long")
	api.Create(t, pn)
	api.Eventually(t, pn, func() bool { return hasReason(pn, netv1.ConditionAccepted, netv1.ReasonInvalid) })
	require.True(t, gone(api, record("pn-much-too-long")))
}

func TestDeletionWaitsForUsers(t *testing.T) {
	ctx := context.Background()
	api, _ := start(t)
	pn := netapitest.ProviderNetwork("pn-used")
	en := netapitest.ExternalNetwork("pn-used-net", "pn-used", "198.18.10.0/24", "198.18.10.1")
	api.Create(t, pn, en)
	rec := record("pn-used")
	api.Eventually(t, rec, func() bool { return rec.Labels[netv1.LabelOwnerName] == "pn-used" })

	require.NoError(t, api.Client.Delete(ctx, pn))
	api.Eventually(t, pn, func() bool { return hasReason(pn, netv1.ConditionReady, netv1.ReasonInUse) })
	require.Contains(t, meta.FindStatusCondition(pn.Status.Conditions, netv1.ConditionReady).Message, "ExternalNetwork pn-used-net")

	vlan := &fabricv1.Vlan{ObjectMeta: metav1.ObjectMeta{Name: "pn-used-vlan"}, Spec: fabricv1.VlanSpec{ID: 5, Provider: "pn-used"}}
	api.Create(t, vlan)
	require.NoError(t, api.Client.Delete(ctx, en))
	api.Eventually(t, pn, func() bool {
		c := meta.FindStatusCondition(pn.Status.Conditions, netv1.ConditionReady)
		return c != nil && c.Message == "waits for Vlan pn-used-vlan"
	})
	require.NoError(t, api.Client.Delete(ctx, vlan))
	require.Eventually(t, func() bool { return gone(api, pn) && gone(api, rec) }, wait, tick)
}

func TestDryRun(t *testing.T) {
	ctx := context.Background()
	api := netapitest.Start(t)
	f := netapitest.NewDeps(t)
	cfg := netapi.DefaultConfig()
	cfg.DryRun = true
	f.SetConfig(cfg)

	existing := record("pn-dry")
	existing.Spec.DefaultInterface = "eth1"
	api.Create(t, existing)
	require.NoError(t, api.Client.Get(ctx, client.ObjectKeyFromObject(existing), existing))
	existing.Status.Ready, existing.Status.ReadyNodes = true, []string{"node1"}
	require.NoError(t, api.Client.Status().Update(ctx, existing))
	api.Run(t, f.Deps, providernetwork.Setup)

	same := netapitest.ProviderNetwork("pn-dry")
	missing := netapitest.ProviderNetwork("pn-dry-new")
	api.Create(t, same, missing)
	api.Eventually(t, same, func() bool { return meta.IsStatusConditionTrue(same.Status.Conditions, netv1.ConditionReady) })
	api.Eventually(t, missing, func() bool { return hasReason(missing, netv1.ConditionReady, netv1.ReasonPending) })
	require.Contains(t, meta.FindStatusCondition(missing.Status.Conditions, netv1.ConditionReady).Message, "dry run: would create")
	require.True(t, gone(api, record("pn-dry-new")))
	require.NoError(t, api.Client.Get(ctx, client.ObjectKeyFromObject(existing), existing))
	require.Empty(t, existing.Labels)
	require.Empty(t, same.Finalizers)

	require.NoError(t, api.Client.Delete(ctx, missing))
	require.Eventually(t, func() bool { return gone(api, missing) }, wait, tick)
}
