package bgpconfiguration_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/bgpconfiguration"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/netapitest"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

func TestMain(m *testing.M) { netapitest.Main(m) }

var ctx = context.Background()

// object is a BGPConfiguration with a name of its own: cluster objects share the API server.
func object(t *testing.T, api *netapitest.API, suffix string) *netv1.BGPConfiguration {
	t.Helper()
	return netapitest.BGPConfiguration(api.Namespace(t)+suffix, "10.0.0.1")
}

func record(name string) *fabricv1.BgpConf {
	return &fabricv1.BgpConf{ObjectMeta: metav1.ObjectMeta{Name: name}}
}

func run(t *testing.T) (*netapitest.API, *netapitest.Fixture) {
	t.Helper()
	api := netapitest.Start(t)
	f := netapitest.NewDeps(t)
	api.Run(t, f.Deps, bgpconfiguration.Setup)
	return api, f
}

func cleanup(t *testing.T, api *netapitest.API, objs ...client.Object) {
	t.Cleanup(func() {
		for _, obj := range objs {
			require.NoError(t, client.IgnoreNotFound(api.Client.Delete(ctx, obj)))
			require.Eventually(t, func() bool {
				return k8serrors.IsNotFound(api.Client.Get(ctx, client.ObjectKeyFromObject(obj), obj))
			}, 10*time.Second, 50*time.Millisecond)
		}
	})
}

func condition(o *netv1.BGPConfiguration, conditionType string) metav1.Condition {
	if c := meta.FindStatusCondition(o.Status.Conditions, conditionType); c != nil && c.ObservedGeneration == o.Generation {
		return *c
	}
	return metav1.Condition{}
}

func TestRecordFollowsTheObject(t *testing.T) {
	api, _ := run(t)
	obj := object(t, api, "")
	obj.Spec.Peers[0].BFD = true
	obj.Spec.PasswordRef = &netv1.SecretKeyRef{Namespace: "kube-system", Name: "bgp"}
	obj.Spec.NodeSelector = map[string]string{"gw": "true"}
	obj.Spec.HoldTime = &metav1.Duration{Duration: 30 * time.Second}
	obj.Spec.EBGPMultiHop = true
	obj.Spec.BFD = &netv1.BFDTimers{DetectMultiplier: 5}
	obj.Spec.AdvertiseFilter = []string{"10.1.0.0/16"}
	obj.Spec.RedistributeTables = []int64{100}
	api.Create(t, obj)
	cleanup(t, api, obj)

	rec := record(obj.Name)
	api.Eventually(t, rec, func() bool { return rec.Spec.LocalASN != 0 })
	require.Equal(t, fabricv1.BgpConfSpec{
		LocalASN:           64512,
		Peers:              []fabricv1.BgpPeer{{Address: "10.0.0.1", ASN: 64513, BFD: true}},
		PasswordSecretRef:  &fabricv1.BgpSecretKeyRef{Namespace: "kube-system", Name: "bgp", Key: "password"},
		NodeSelector:       map[string]string{"gw": "true"},
		HoldTime:           metav1.Duration{Duration: 30 * time.Second},
		EbgpMultiHop:       true,
		BFD:                &fabricv1.BgpBFD{DetectMultiplier: 5},
		AdvertiseFilter:    []string{"10.1.0.0/16"},
		RedistributeTables: []uint32{100},
	}, rec.Spec)
	require.Equal(t, "BGPConfiguration", rec.Labels[netv1.LabelOwnerKind])
	require.Equal(t, string(obj.UID), rec.Labels[netv1.LabelOwnerUID])

	require.Eventually(t, func() bool {
		if err := api.Client.Get(ctx, client.ObjectKeyFromObject(obj), obj); err != nil {
			return false
		}
		obj.Spec.HoldTime, obj.Spec.PasswordRef, obj.Spec.BFD, obj.Spec.AdvertiseFilter = nil, nil, nil, nil
		obj.Spec.EBGPMultiHop = false
		return api.Client.Update(ctx, obj) == nil
	}, 10*time.Second, 50*time.Millisecond)
	api.Eventually(t, rec, func() bool { return rec.Spec.PasswordSecretRef == nil })
	require.Zero(t, rec.Spec.HoldTime)
	require.Nil(t, rec.Spec.BFD)
	require.Empty(t, rec.Spec.AdvertiseFilter)
	require.False(t, rec.Spec.EbgpMultiHop)

	require.NoError(t, api.Client.Delete(ctx, obj))
	require.Eventually(t, func() bool {
		return k8serrors.IsNotFound(api.Client.Get(ctx, client.ObjectKeyFromObject(obj), obj)) &&
			k8serrors.IsNotFound(api.Client.Get(ctx, client.ObjectKeyFromObject(rec), rec))
	}, 10*time.Second, 50*time.Millisecond)
}

// node creates a Node with a name and the label "gw" of its own.
func node(t *testing.T, api *netapitest.API, name, gw string) *corev1.Node {
	t.Helper()
	n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{"gw": gw}}}
	api.Create(t, n)
	t.Cleanup(func() { require.NoError(t, client.IgnoreNotFound(api.Client.Delete(ctx, n))) })
	return n
}

func setNodeStatus(t *testing.T, api *netapitest.API, name string, nodes ...fabricv1.BgpNodeStatus) {
	t.Helper()
	rec := record(name)
	require.NoError(t, api.Client.Get(ctx, client.ObjectKeyFromObject(rec), rec))
	rec.Status.Nodes = nodes
	require.NoError(t, api.Client.Status().Update(ctx, rec))
}

func TestStatusReportsTheNodes(t *testing.T) {
	api, _ := run(t)
	obj := object(t, api, "")
	a, b := obj.Name+"-a", obj.Name+"-b"
	node(t, api, a, obj.Name)
	node(t, api, b, obj.Name)
	obj.Spec.NodeSelector = map[string]string{"gw": obj.Name}
	api.Create(t, obj)
	cleanup(t, api, obj)
	api.Eventually(t, obj, func() bool {
		return condition(obj, netv1.ConditionAccepted).Status == metav1.ConditionTrue &&
			condition(obj, netv1.ConditionReady).Reason == netv1.ReasonPending
	})

	applied := fabricv1.BgpNodeStatus{Node: a, Serial: "1", State: fabricv1.BgpNodeStateApplied}
	setNodeStatus(t, api, obj.Name, applied, fabricv1.BgpNodeStatus{Node: b, State: fabricv1.BgpNodeStateFailed, Message: "no secret"})
	api.Eventually(t, obj, func() bool {
		ready := condition(obj, netv1.ConditionReady)
		return len(obj.Status.Nodes) == 2 && ready.Reason == netv1.ReasonNotProgrammed && ready.Message == "node "+b+": no secret"
	})

	setNodeStatus(t, api, obj.Name, applied)
	api.Eventually(t, obj, func() bool {
		return condition(obj, netv1.ConditionReady).Status == metav1.ConditionTrue && len(obj.Status.Nodes) == 1
	})
	require.Equal(t, "1", obj.Status.Nodes[0].Serial)
}

// The speaker of a node that is not selected any more leaves its entry in the record.
func TestStatusCountsOnlySelectedNodes(t *testing.T) {
	api, _ := run(t)
	obj := object(t, api, "")
	n := node(t, api, obj.Name+"-a", obj.Name)
	obj.Spec.NodeSelector = map[string]string{"gw": obj.Name}
	api.Create(t, obj)
	cleanup(t, api, obj)
	api.Eventually(t, record(obj.Name), func() bool { return true })
	setNodeStatus(t, api, obj.Name, fabricv1.BgpNodeStatus{Node: n.Name, State: fabricv1.BgpNodeStateApplied})
	ready := func() bool { return condition(obj, netv1.ConditionReady).Status == metav1.ConditionTrue }
	pending := func() bool {
		return condition(obj, netv1.ConditionReady).Reason == netv1.ReasonPending && len(obj.Status.Nodes) == 0
	}
	api.Eventually(t, obj, ready)

	label := func(value string) {
		require.NoError(t, api.Client.Patch(ctx, n, client.RawPatch(types.MergePatchType,
			[]byte(`{"metadata":{"labels":{"gw":"`+value+`"}}}`))))
	}
	label("other")
	api.Eventually(t, obj, pending)
	label(obj.Name)
	api.Eventually(t, obj, ready)

	for _, selector := range []map[string]string{{"gw": "none"}, nil} {
		require.Eventually(t, func() bool {
			if err := api.Client.Get(ctx, client.ObjectKeyFromObject(obj), obj); err != nil {
				return false
			}
			obj.Spec.NodeSelector = selector
			return api.Client.Update(ctx, obj) == nil
		}, 10*time.Second, 50*time.Millisecond)
		api.Eventually(t, obj, pending)
	}
}

// old is a record as an administrator wrote it before the public API.
func old(t *testing.T, api *netapitest.API, name string) *fabricv1.BgpConf {
	t.Helper()
	rec := record(name)
	rec.Spec = fabricv1.BgpConfSpec{
		LocalASN: 64512, PeerASN: 64513, RouterID: "192.0.2.1",
		Neighbours: []string{"10.0.0.1"}, Password: "old-secret",
	}
	api.Create(t, rec)
	t.Cleanup(func() { require.NoError(t, client.IgnoreNotFound(api.Client.Delete(ctx, rec))) })
	return rec
}

func TestAdoptedRecordLosesThePassword(t *testing.T) {
	api, _ := run(t)
	rec := old(t, api, api.Namespace(t)+"-old")
	obj := object(t, api, "")
	obj.Annotations = map[string]string{netv1.AnnotationRecordName: rec.Name}
	obj.Spec.PasswordRef = &netv1.SecretKeyRef{Namespace: "kube-system", Name: "bgp"}
	api.Create(t, obj)
	cleanup(t, api, obj)

	api.Eventually(t, rec, func() bool { return rec.Spec.PasswordSecretRef != nil && rec.Spec.Password == "" })
	require.Empty(t, rec.Spec.Neighbours)
	require.Zero(t, rec.Spec.PeerASN)
	require.Equal(t, []fabricv1.BgpPeer{{Address: "10.0.0.1", ASN: 64513}}, rec.Spec.Peers)
	// A changed router id resets the sessions of the node that owns it.
	require.Equal(t, "192.0.2.1", rec.Spec.RouterID)
	require.Equal(t, string(obj.UID), rec.Labels[netv1.LabelOwnerUID])
	require.True(t, k8serrors.IsNotFound(api.Client.Get(ctx, client.ObjectKey{Name: obj.Name}, record(obj.Name))))
}

func TestRecordWithAPasswordNeedsAPasswordRef(t *testing.T) {
	api, _ := run(t)
	obj := object(t, api, "")
	rec := old(t, api, obj.Name)
	api.Create(t, obj)
	cleanup(t, api, obj)

	api.Eventually(t, obj, func() bool { return condition(obj, netv1.ConditionAccepted).Reason == netv1.ReasonInvalid })
	require.NotContains(t, condition(obj, netv1.ConditionAccepted).Message, "old-secret")
	require.NoError(t, api.Client.Get(ctx, client.ObjectKeyFromObject(rec), rec))
	require.Equal(t, "old-secret", rec.Spec.Password)
	require.Empty(t, rec.Labels)
}

func TestAdoptionKeepsTheNodeSelector(t *testing.T) {
	api, _ := run(t)
	rec := record(api.Namespace(t) + "-transit")
	rec.Spec = fabricv1.BgpConfSpec{LocalASN: 64512, NodeSelector: map[string]string{"gw": rec.Name}}
	api.Create(t, rec)
	t.Cleanup(func() { require.NoError(t, client.IgnoreNotFound(api.Client.Delete(ctx, rec))) })
	setNodeStatus(t, api, rec.Name, fabricv1.BgpNodeStatus{Node: "a", State: fabricv1.BgpNodeStateApplied})

	obj := object(t, api, "")
	obj.Annotations = map[string]string{netv1.AnnotationRecordName: rec.Name}
	api.Create(t, obj)
	cleanup(t, api, obj)

	api.Eventually(t, obj, func() bool { return condition(obj, netv1.ConditionAccepted).Reason == netv1.ReasonInvalid })
	require.Contains(t, condition(obj, netv1.ConditionAccepted).Message, "spec.nodeSelector")
	require.Equal(t, metav1.ConditionFalse, condition(obj, netv1.ConditionReady).Status)
	require.NoError(t, api.Client.Get(ctx, client.ObjectKeyFromObject(rec), rec))
	require.Equal(t, map[string]string{"gw": rec.Name}, rec.Spec.NodeSelector)
	require.Empty(t, rec.Labels)
}

func TestPasswordRefOutsideTheNamespaceOfFabric(t *testing.T) {
	t.Setenv(util.EnvPodNamespace, "fabric-system")
	api, _ := run(t)
	rec := old(t, api, api.Namespace(t)+"-old")
	obj := object(t, api, "")
	obj.Annotations = map[string]string{netv1.AnnotationRecordName: rec.Name}
	obj.Spec.PasswordRef = &netv1.SecretKeyRef{Namespace: "kube-system", Name: "bgp"}
	api.Create(t, obj)
	cleanup(t, api, obj)

	api.Eventually(t, obj, func() bool { return condition(obj, netv1.ConditionAccepted).Reason == netv1.ReasonInvalid })
	require.Contains(t, condition(obj, netv1.ConditionAccepted).Message, "fabric-system")
	require.NoError(t, api.Client.Get(ctx, client.ObjectKeyFromObject(rec), rec))
	require.Equal(t, "old-secret", rec.Spec.Password)
	require.Empty(t, rec.Labels)
}

func TestRecordOfAnotherObjectIsAConflict(t *testing.T) {
	api, _ := run(t)
	first := object(t, api, "")
	api.Create(t, first)
	cleanup(t, api, first)
	api.Eventually(t, record(first.Name), func() bool { return true })

	second := object(t, api, "-second")
	second.Annotations = map[string]string{netv1.AnnotationRecordName: first.Name}
	second.Spec.LocalASN = 65000
	api.Create(t, second)
	cleanup(t, api, second)
	api.Eventually(t, second, func() bool { return condition(second, netv1.ConditionAccepted).Reason == netv1.ReasonConflict })

	rec := record(first.Name)
	require.NoError(t, api.Client.Get(ctx, client.ObjectKeyFromObject(rec), rec))
	require.EqualValues(t, 64512, rec.Spec.LocalASN)
}

func TestDryRunReportsARecordOfAnotherObject(t *testing.T) {
	api, f := run(t)
	first := object(t, api, "")
	api.Create(t, first)
	cleanup(t, api, first)
	api.Eventually(t, record(first.Name), func() bool { return true })

	cfg := netapi.DefaultConfig()
	cfg.DryRun = true
	f.SetConfig(cfg)
	second := object(t, api, "-second")
	second.Annotations = map[string]string{netv1.AnnotationRecordName: first.Name}
	api.Create(t, second)
	cleanup(t, api, second)
	// A dry run deletes nothing, the finalizer of first included.
	t.Cleanup(func() { f.SetConfig(netapi.DefaultConfig()) })
	api.Eventually(t, second, func() bool { return condition(second, netv1.ConditionAccepted).Reason == netv1.ReasonConflict })
}

func TestDryRunWritesNoRecord(t *testing.T) {
	api, f := run(t)
	cfg := netapi.DefaultConfig()
	cfg.DryRun = true
	f.SetConfig(cfg)
	obj := object(t, api, "")
	api.Create(t, obj)
	cleanup(t, api, obj)

	api.Eventually(t, obj, func() bool { return condition(obj, netv1.ConditionReady).Reason == netv1.ReasonPending })
	require.Contains(t, condition(obj, netv1.ConditionReady).Message, "dry run")
	require.True(t, k8serrors.IsNotFound(api.Client.Get(ctx, client.ObjectKey{Name: obj.Name}, record(obj.Name))))
}
