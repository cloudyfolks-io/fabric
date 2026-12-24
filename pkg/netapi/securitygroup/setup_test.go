package securitygroup

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/feature/secgroup"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/netapitest"
	"github.com/cloudyfolks-io/fabric/pkg/ovs"
)

func TestMain(m *testing.M) { netapitest.Main(m) }

// fakeCompiler stands for the compiler of pkg/feature/secgroup.
type fakeCompiler struct {
	mu      sync.Mutex
	err     error
	delErr  error
	synced  map[string]netapi.Owner
	remotes map[string]map[string]string // port group to referenced group to its port group
	deleted map[string]bool
}

func newFake() *fakeCompiler {
	return &fakeCompiler{synced: map[string]netapi.Owner{}, remotes: map[string]map[string]string{}, deleted: map[string]bool{}}
}

func (f *fakeCompiler) compiler() compiler {
	return compiler{
		sync: func(_ ovs.NbClient, owner netapi.Owner, portGroup string, spec netv1.SecurityGroupSpec, remote secgroup.Remote) error {
			found := map[string]string{}
			for _, name := range referenced(spec) {
				if pg, ok := remote(name); ok {
					found[name] = pg
				}
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			f.synced[portGroup] = owner
			f.remotes[portGroup] = found
			return f.err
		},
		delete: func(_ ovs.NbClient, portGroup string) error {
			f.mu.Lock()
			defer f.mu.Unlock()
			if f.delErr != nil {
				return f.delErr
			}
			f.deleted[portGroup] = true
			return nil
		},
	}
}

func (f *fakeCompiler) set(change func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change()
}

func (f *fakeCompiler) wasSynced(portGroup string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.synced[portGroup]
	return ok
}

func (f *fakeCompiler) wasDeleted(portGroup string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.deleted[portGroup]
}

func run(t *testing.T, fake *fakeCompiler) (*netapitest.API, *netapitest.Fixture) {
	t.Helper()
	api := netapitest.Start(t)
	f := netapitest.NewDeps(t)
	api.Run(t, f.Deps, func(mgr manager.Manager, d *netapi.Deps) error { return add(mgr, d, fake.compiler()) })
	return api, f
}

func recordName(g *netv1.SecurityGroup) string {
	return netv1.SecurityGroupRecordName(g.Namespace, g.Name)
}

func portGroupOf(g *netv1.SecurityGroup) string { return ovs.GetSgPortGroupName(recordName(g)) }

func has(g *netv1.SecurityGroup, conditionType string, status metav1.ConditionStatus, reason string) bool {
	c := meta.FindStatusCondition(g.Status.Conditions, conditionType)
	return c != nil && c.Status == status && c.Reason == reason && c.ObservedGeneration == g.Generation
}

// engineSyncs does what the SecurityGroup controller of the engine does to a record.
func engineSyncs(t *testing.T, api *netapitest.API, name string) {
	t.Helper()
	require.Eventually(t, func() bool {
		record := &fabricv1.SecurityGroup{}
		if err := api.Client.Get(context.Background(), client.ObjectKey{Name: name}, record); err != nil {
			return false
		}
		record.Status = fabricv1.SecurityGroupStatus{
			ObservedGeneration: record.Generation, PortGroup: ovs.GetSgPortGroupName(name),
			IngressLastSyncSuccess: true, EgressLastSyncSuccess: true,
		}
		return api.Client.Status().Update(context.Background(), record) == nil
	}, 10*time.Second, 50*time.Millisecond)
}

func TestKeepsRecordAndGroup(t *testing.T) {
	fake := newFake()
	api, _ := run(t, fake)
	group := netapitest.SecurityGroup(api.Namespace(t), "web")
	api.Create(t, group)

	api.Eventually(t, group, func() bool {
		return has(group, netv1.ConditionAccepted, metav1.ConditionTrue, netv1.ReasonAccepted) &&
			has(group, netv1.ConditionReady, metav1.ConditionFalse, netv1.ReasonPending)
	})
	require.Equal(t, recordName(group), group.Status.OVNName)
	require.Contains(t, group.Finalizers, netv1.Finalizer)
	require.True(t, fake.wasSynced(portGroupOf(group)))

	record := &fabricv1.SecurityGroup{}
	require.NoError(t, api.Client.Get(context.Background(), client.ObjectKey{Name: recordName(group)}, record))
	require.Equal(t, group.Namespace, record.Labels[netv1.LabelOwnerNamespace])
	require.Equal(t, string(group.UID), record.Labels[netv1.LabelOwnerUID])
	require.Empty(t, record.Spec.IngressRules)
	require.Empty(t, record.Spec.EgressRules)

	engineSyncs(t, api, recordName(group))
	api.Eventually(t, group, func() bool { return has(group, netv1.ConditionReady, metav1.ConditionTrue, netv1.ReasonReady) })
}

func TestReferences(t *testing.T) {
	fake := newFake()
	api, _ := run(t, fake)
	ns := api.Namespace(t)
	group := netapitest.SecurityGroup(ns, "web")
	group.Spec.Ingress = []netv1.IngressRule{
		{From: netv1.Peer{SecurityGroupRef: &netv1.LocalRef{Name: "lb"}}},
		{From: netv1.Peer{SecurityGroupRef: &netv1.LocalRef{Name: "web"}}},
	}
	api.Create(t, group)
	api.Eventually(t, group, func() bool {
		return has(group, netv1.ConditionAccepted, metav1.ConditionFalse, netv1.ReasonRefNotFound) &&
			has(group, netv1.ConditionReady, metav1.ConditionFalse, netv1.ReasonRefNotFound)
	})

	lb := netapitest.SecurityGroup(ns, "lb")
	api.Create(t, lb)
	api.Eventually(t, group, func() bool {
		return has(group, netv1.ConditionAccepted, metav1.ConditionTrue, netv1.ReasonAccepted)
	})
	fake.set(func() {
		require.Equal(t, map[string]string{"lb": portGroupOf(lb), "web": portGroupOf(group)}, fake.remotes[portGroupOf(group)])
	})

	require.NoError(t, api.Client.Delete(context.Background(), lb))
	api.Eventually(t, group, func() bool {
		return has(group, netv1.ConditionAccepted, metav1.ConditionFalse, netv1.ReasonRefNotFound)
	})
}

// legacy creates a record of an earlier release, and a SecurityGroup that adopts it.
// The record has the namespace in its name, which makes it unique.
func legacy(t *testing.T, api *netapitest.API) *netv1.SecurityGroup {
	t.Helper()
	ns := api.Namespace(t)
	name := "legacy-" + ns
	api.Create(t, &fabricv1.SecurityGroup{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: fabricv1.SecurityGroupSpec{AllowSameGroupTraffic: true, IngressRules: []fabricv1.SecurityGroupRule{{
			IPVersion: "ipv4", Priority: 1, RemoteType: fabricv1.SgRemoteTypeAddress, RemoteAddress: "10.0.0.0/8", Policy: fabricv1.SgPolicyAllow,
		}}},
	})
	group := netapitest.SecurityGroup(ns, "old")
	group.Annotations = map[string]string{netv1.AnnotationRecordName: name}
	return group
}

func TestAdoptsRecord(t *testing.T) {
	fake := newFake()
	fake.err = errors.New("no database")
	api, _ := run(t, fake)
	group := legacy(t, api)
	name := group.Annotations[netv1.AnnotationRecordName]
	api.Create(t, group)

	api.Eventually(t, group, func() bool {
		return has(group, netv1.ConditionReady, metav1.ConditionFalse, netv1.ReasonPending) && group.Status.OVNName == name
	})
	record := &fabricv1.SecurityGroup{ObjectMeta: metav1.ObjectMeta{Name: name}}
	api.Eventually(t, record, func() bool { return record.Labels[netv1.LabelOwnerUID] == string(group.UID) })
	require.NotEmpty(t, record.Spec.IngressRules, "the rules stay until the new ones are programmed")

	fake.set(func() { fake.err = nil })
	api.Eventually(t, record, func() bool {
		return len(record.Spec.IngressRules) == 0 && !record.Spec.AllowSameGroupTraffic
	})
	engineSyncs(t, api, name)
	api.Eventually(t, group, func() bool { return has(group, netv1.ConditionReady, metav1.ConditionTrue, netv1.ReasonReady) })
}

func TestRecordOfAnotherObject(t *testing.T) {
	fake := newFake()
	api, _ := run(t, fake)
	first := netapitest.SecurityGroup(api.Namespace(t), "web")
	api.Create(t, first)
	api.Eventually(t, first, func() bool { return first.Status.OVNName != "" })

	second := netapitest.SecurityGroup(api.Namespace(t), "thief")
	second.Annotations = map[string]string{netv1.AnnotationRecordName: recordName(first)}
	api.Create(t, second)
	api.Eventually(t, second, func() bool {
		return has(second, netv1.ConditionAccepted, metav1.ConditionFalse, netv1.ReasonConflict)
	})
	require.Empty(t, second.Status.OVNName)

	require.NoError(t, api.Client.Delete(context.Background(), second))
	require.Eventually(t, func() bool {
		return k8serrors.IsNotFound(api.Client.Get(context.Background(), client.ObjectKeyFromObject(second), second))
	}, 10*time.Second, 50*time.Millisecond)
	require.False(t, fake.wasDeleted(portGroupOf(first)))
	require.NoError(t, api.Client.Get(context.Background(), client.ObjectKey{Name: recordName(first)}, &fabricv1.SecurityGroup{}))
}

func TestDeletion(t *testing.T) {
	fake := newFake()
	fake.delErr = errors.New("no database")
	api, _ := run(t, fake)
	group := netapitest.SecurityGroup(api.Namespace(t), "web")
	api.Create(t, group)
	api.Eventually(t, group, func() bool { return group.Status.OVNName != "" })
	require.NoError(t, api.Client.Delete(context.Background(), group))

	record := client.ObjectKey{Name: recordName(group)}
	require.Eventually(t, func() bool {
		return k8serrors.IsNotFound(api.Client.Get(context.Background(), record, &fabricv1.SecurityGroup{}))
	}, 10*time.Second, 50*time.Millisecond)
	require.NoError(t, api.Client.Get(context.Background(), client.ObjectKeyFromObject(group), group), "held until the port group is gone")

	fake.set(func() { fake.delErr = nil })
	require.Eventually(t, func() bool {
		return k8serrors.IsNotFound(api.Client.Get(context.Background(), client.ObjectKeyFromObject(group), group))
	}, 30*time.Second, 50*time.Millisecond)
	require.True(t, fake.wasDeleted(portGroupOf(group)))
}

func TestDryRun(t *testing.T) {
	fake := newFake()
	api := netapitest.Start(t)
	f := netapitest.NewDeps(t)
	cfg := netapi.DefaultConfig()
	cfg.DryRun = true
	f.SetConfig(cfg)
	api.Run(t, f.Deps, func(mgr manager.Manager, d *netapi.Deps) error { return add(mgr, d, fake.compiler()) })
	group := netapitest.SecurityGroup(api.Namespace(t), "web")
	api.Create(t, group)

	api.Eventually(t, group, func() bool {
		return has(group, netv1.ConditionReady, metav1.ConditionFalse, netv1.ReasonPending)
	})
	require.Empty(t, group.Finalizers)
	require.Empty(t, group.Status.OVNName)
	require.False(t, fake.wasSynced(portGroupOf(group)))
	require.True(t, k8serrors.IsNotFound(api.Client.Get(context.Background(), client.ObjectKey{Name: recordName(group)}, &fabricv1.SecurityGroup{})))
}
