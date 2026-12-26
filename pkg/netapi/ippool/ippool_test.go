package ippool_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/internal"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/ippool"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/netapitest"
)

func TestMain(m *testing.M) { netapitest.Main(m) }

// subnet creates a Subnet and the record that the Subnet controller makes for it.
func subnet(t *testing.T, a *netapitest.API, namespace, name, cidr string) string {
	t.Helper()
	s := netapitest.Subnet(namespace, name, "net", cidr)
	a.Create(t, s)
	record := netv1.RecordName(namespace, name)
	require.NoError(t, netapi.ApplyRecord(context.Background(), a.Client,
		netapi.Owner{Kind: "Subnet", Namespace: namespace, Name: name, UID: s.UID},
		&fabricv1.Subnet{ObjectMeta: metav1.ObjectMeta{Name: record}, Spec: fabricv1.SubnetSpec{CIDRBlock: cidr}}))
	return record
}

func record(name string) *fabricv1.IPPool {
	return &fabricv1.IPPool{ObjectMeta: metav1.ObjectMeta{Name: name}}
}

func ready(pool *netv1.IPPool, status metav1.ConditionStatus, reason string) func() bool {
	return func() bool {
		c := meta.FindStatusCondition(pool.Status.Conditions, netv1.ConditionReady)
		return c != nil && c.Status == status && c.Reason == reason && c.ObservedGeneration == pool.Generation
	}
}

func gone(t *testing.T, a *netapitest.API, obj client.Object) {
	t.Helper()
	require.Eventually(t, func() bool {
		return apierrors.IsNotFound(a.Client.Get(context.Background(), client.ObjectKeyFromObject(obj), obj))
	}, 10*time.Second, 50*time.Millisecond)
}

func setRecordStatus(t *testing.T, a *netapitest.API, name string, status corev1.ConditionStatus, message string) {
	t.Helper()
	r := record(name)
	require.NoError(t, a.Client.Get(context.Background(), client.ObjectKeyFromObject(r), r))
	before := r.DeepCopy()
	r.Status.V4AvailableIPs = internal.NewBigInt(3)
	r.Status.V4UsingIPs = internal.NewBigInt(1)
	r.Status.Conditions = []fabricv1.Condition{{Type: fabricv1.Ready, Status: status, Message: message}}
	require.NoError(t, a.Client.Status().Patch(context.Background(), r, client.MergeFrom(before)))
}

func TestPoolHasARecordOfItsSubnet(t *testing.T) {
	a := netapitest.Start(t)
	f := netapitest.NewDeps(t)
	ns := a.Namespace(t)
	subnetRecord := subnet(t, a, ns, "s1", "10.0.1.0/24")
	a.Run(t, f.Deps, ippool.Setup)

	pool := netapitest.IPPool(ns, "p1", "s1", "10.0.1.5..10.0.1.8")
	a.Create(t, pool)
	a.Eventually(t, pool, ready(pool, metav1.ConditionFalse, netv1.ReasonPending))

	r := record(netv1.RecordName(ns, "p1"))
	a.Eventually(t, r, func() bool { return true })
	require.Equal(t, fabricv1.IPPoolSpec{Subnet: subnetRecord, IPs: []string{"10.0.1.5..10.0.1.8"}}, r.Spec)
	require.Equal(t, "IPPool", r.Labels[netv1.LabelOwnerKind])
	require.Equal(t, ns, r.Labels[netv1.LabelOwnerNamespace])
	require.Equal(t, "p1", r.Labels[netv1.LabelOwnerName])
	require.Equal(t, string(pool.UID), r.Labels[netv1.LabelOwnerUID])

	setRecordStatus(t, a, r.Name, corev1.ConditionTrue, "")
	a.Eventually(t, pool, ready(pool, metav1.ConditionTrue, netv1.ReasonReady))
	require.Equal(t, []netv1.AddressUsage{{Family: "IPv4", Total: 4, Used: 1}}, pool.Status.Addresses)

	setRecordStatus(t, a, r.Name, corev1.ConditionFalse, "ippool a has conflict IPs with ippool b")
	a.Eventually(t, pool, ready(pool, metav1.ConditionFalse, netv1.ReasonNotProgrammed))

	require.NoError(t, a.Client.Delete(context.Background(), pool))
	gone(t, a, pool)
	gone(t, a, r)
}

func TestPoolWaitsForItsSubnet(t *testing.T) {
	a := netapitest.Start(t)
	f := netapitest.NewDeps(t)
	ns := a.Namespace(t)
	a.Run(t, f.Deps, ippool.Setup)

	pool := netapitest.IPPool(ns, "p1", "s1", "10.0.1.5")
	a.Create(t, pool)
	a.Eventually(t, pool, ready(pool, metav1.ConditionFalse, netv1.ReasonRefNotFound))
	require.True(t, meta.IsStatusConditionFalse(pool.Status.Conditions, netv1.ConditionAccepted))

	s := netapitest.Subnet(ns, "s1", "net", "10.0.1.0/24")
	a.Create(t, s)
	a.Eventually(t, pool, ready(pool, metav1.ConditionFalse, netv1.ReasonPending))
	require.True(t, apierrors.IsNotFound(a.Client.Get(context.Background(),
		client.ObjectKey{Name: netv1.RecordName(ns, "p1")}, &fabricv1.IPPool{})), "no record before the Subnet has one")

	require.NoError(t, netapi.ApplyRecord(context.Background(), a.Client,
		netapi.Owner{Kind: "Subnet", Namespace: ns, Name: "s1", UID: s.UID},
		&fabricv1.Subnet{ObjectMeta: metav1.ObjectMeta{Name: netv1.RecordName(ns, "s1")}, Spec: fabricv1.SubnetSpec{CIDRBlock: "10.0.1.0/24"}}))
	a.Eventually(t, record(netv1.RecordName(ns, "p1")), func() bool { return true })
}

func TestPoolAdoptsARecord(t *testing.T) {
	a := netapitest.Start(t)
	f := netapitest.NewDeps(t)
	ns := a.Namespace(t)
	subnetRecord := subnet(t, a, ns, "s1", "10.0.1.0/24")

	old := record(ns + "-old")
	old.Spec = fabricv1.IPPoolSpec{Subnet: subnetRecord, IPs: []string{"10.0.1.5"}, Namespaces: []string{ns}}
	foreign := record(ns + "-foreign")
	foreign.Spec = fabricv1.IPPoolSpec{Subnet: "another-subnet", IPs: []string{"10.9.0.5"}}
	a.Create(t, old, foreign)
	a.Run(t, f.Deps, ippool.Setup)

	pool := netapitest.IPPool(ns, "p1", "s1", "10.0.1.5")
	pool.Annotations = map[string]string{netv1.AnnotationRecordName: old.Name}
	wrong := netapitest.IPPool(ns, "p2", "s1", "10.0.1.6")
	wrong.Annotations = map[string]string{netv1.AnnotationRecordName: foreign.Name}
	a.Create(t, pool, wrong)

	uid := old.UID
	a.Eventually(t, old, func() bool { return old.Labels[netv1.LabelOwnerName] == "p1" })
	require.Equal(t, uid, old.UID)
	require.Equal(t, []string{ns}, old.Spec.Namespaces)

	a.Eventually(t, wrong, ready(wrong, metav1.ConditionFalse, netv1.ReasonConflict))
	require.NoError(t, a.Client.Get(context.Background(), client.ObjectKeyFromObject(foreign), foreign))
	require.Equal(t, "another-subnet", foreign.Spec.Subnet)
	require.Empty(t, foreign.Labels)

	taken := netapitest.IPPool(ns, "p3", "s1", "10.0.1.7")
	taken.Annotations = map[string]string{netv1.AnnotationRecordName: old.Name}
	a.Create(t, taken)
	a.Eventually(t, taken, ready(taken, metav1.ConditionFalse, netv1.ReasonConflict))
}

func TestPoolMovesToAnotherSubnet(t *testing.T) {
	a := netapitest.Start(t)
	f := netapitest.NewDeps(t)
	ns := a.Namespace(t)
	subnet(t, a, ns, "s1", "10.0.1.0/24")
	second := subnet(t, a, ns, "s2", "10.0.2.0/24")
	a.Run(t, f.Deps, ippool.Setup)

	pool := netapitest.IPPool(ns, "p1", "s1", "10.0.1.5")
	a.Create(t, pool)
	r := record(netv1.RecordName(ns, "p1"))
	a.Eventually(t, r, func() bool { return true })
	first := r.UID

	a.Eventually(t, pool, ready(pool, metav1.ConditionFalse, netv1.ReasonPending))
	before := pool.DeepCopy()
	pool.Spec.SubnetRef.Name, pool.Spec.IPs = "s2", []string{"10.0.2.5"}
	require.NoError(t, a.Client.Patch(context.Background(), pool, client.MergeFrom(before)))

	// The engine reads the subnet of a pool only when the pool is made.
	a.Eventually(t, r, func() bool { return r.Spec.Subnet == second && r.UID != first })
}

func TestPoolKeepsARecordThatAMoveWouldEmpty(t *testing.T) {
	a := netapitest.Start(t)
	f := netapitest.NewDeps(t)
	ns := a.Namespace(t)
	first := subnet(t, a, ns, "s1", "10.0.1.0/24")
	subnet(t, a, ns, "s2", "10.0.2.0/24")
	byNamespaces, byAddressSet := record(ns+"-namespaces"), record(ns+"-set")
	byNamespaces.Spec = fabricv1.IPPoolSpec{Subnet: first, IPs: []string{"10.0.1.5"}, Namespaces: []string{ns}}
	byAddressSet.Spec = fabricv1.IPPoolSpec{Subnet: first, IPs: []string{"10.0.1.6"}, EnableAddressSet: true}
	a.Create(t, byNamespaces, byAddressSet)
	a.Run(t, f.Deps, ippool.Setup)

	for i, old := range []*fabricv1.IPPool{byNamespaces, byAddressSet} {
		pool := netapitest.IPPool(ns, fmt.Sprintf("p%d", i), "s1", old.Spec.IPs[0])
		pool.Annotations = map[string]string{netv1.AnnotationRecordName: old.Name}
		a.Create(t, pool)
		a.Eventually(t, old, func() bool { return old.Labels[netv1.LabelOwnerName] == pool.Name })
		a.Eventually(t, pool, ready(pool, metav1.ConditionFalse, netv1.ReasonPending))
		uid, spec := old.UID, old.Spec

		before := pool.DeepCopy()
		pool.Spec.SubnetRef.Name, pool.Spec.IPs = "s2", []string{"10.0.2.5"}
		require.NoError(t, a.Client.Patch(context.Background(), pool, client.MergeFrom(before)))

		a.Eventually(t, pool, ready(pool, metav1.ConditionFalse, netv1.ReasonInvalid))
		require.NoError(t, a.Client.Get(context.Background(), client.ObjectKeyFromObject(old), old))
		require.Equal(t, uid, old.UID)
		require.Equal(t, spec, old.Spec)
	}
}

func TestPoolWritesNothingInADryRun(t *testing.T) {
	a := netapitest.Start(t)
	f := netapitest.NewDeps(t)
	cfg := netapi.DefaultConfig()
	cfg.DryRun = true
	f.SetConfig(cfg)
	ns := a.Namespace(t)
	subnet(t, a, ns, "s1", "10.0.1.0/24")
	a.Run(t, f.Deps, ippool.Setup)

	pool := netapitest.IPPool(ns, "p1", "s1", "10.0.1.5")
	a.Create(t, pool)
	a.Eventually(t, pool, ready(pool, metav1.ConditionFalse, netv1.ReasonPending))
	require.Contains(t, meta.FindStatusCondition(pool.Status.Conditions, netv1.ConditionReady).Message, "dry run")
	require.Empty(t, pool.Finalizers)
	require.True(t, apierrors.IsNotFound(a.Client.Get(context.Background(),
		client.ObjectKey{Name: netv1.RecordName(ns, "p1")}, &fabricv1.IPPool{})))
}
