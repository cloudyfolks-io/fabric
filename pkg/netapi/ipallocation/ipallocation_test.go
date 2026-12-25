package ipallocation_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/ipallocation"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/netapitest"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

func TestMain(m *testing.M) { netapitest.Main(m) }

func subnetRecord(t *testing.T, a *netapitest.API, name, kind, namespace, owner string) {
	t.Helper()
	require.NoError(t, netapi.ApplyRecord(context.Background(), a.Client,
		netapi.Owner{Kind: kind, Namespace: namespace, Name: owner, UID: "u"},
		&fabricv1.Subnet{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: fabricv1.SubnetSpec{CIDRBlock: "10.0.1.0/24"}}))
}

func ipRecord(namespace, pod, subnet, address string) *fabricv1.IP {
	return &fabricv1.IP{
		ObjectMeta: metav1.ObjectMeta{Name: pod + "." + namespace, Labels: map[string]string{util.SubnetNameLabel: subnet}},
		Spec: fabricv1.IPSpec{
			PodName: pod, Namespace: namespace, Subnet: subnet, NodeName: "node1",
			V4IPAddress: address, IPAddress: address, MacAddress: "00:00:00:11:22:33",
			AttachIPs: []string{}, AttachMacs: []string{}, AttachSubnets: []string{},
		},
	}
}

func allocation(namespace, name string) *netv1.IPAllocation {
	return &netv1.IPAllocation{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}}
}

func absent(t *testing.T, a *netapitest.API, obj client.Object) bool {
	t.Helper()
	return apierrors.IsNotFound(a.Client.Get(context.Background(), client.ObjectKeyFromObject(obj), obj))
}

func gone(t *testing.T, a *netapitest.API, obj client.Object) {
	t.Helper()
	require.Eventually(t, func() bool { return absent(t, a, obj) }, 10*time.Second, 50*time.Millisecond)
}

func TestAllocationMirrorsTheRecord(t *testing.T) {
	a := netapitest.Start(t)
	f := netapitest.NewDeps(t)
	ns, owner := a.Namespace(t), a.Namespace(t)
	subnetRecord(t, a, ns+".own", "Subnet", ns, "own")
	subnetRecord(t, a, ns+".shared", "Subnet", owner, "shared")
	a.Run(t, f.Deps, ipallocation.Setup)

	ip := ipRecord(ns, "p1", ns+".own", "10.0.1.3")
	other := ipRecord(ns, "p2", ns+".shared", "10.0.1.4")
	a.Create(t, ip, other)

	got := allocation(ns, ip.Name)
	a.Eventually(t, got, func() bool { return true })
	require.Equal(t, netv1.IPAllocationSpec{
		SubnetRef: netv1.ObjectRef{Name: "own"}, OwnerKind: "Pod", OwnerName: "p1", PodName: "p1",
		Addresses: []string{"10.0.1.3"}, MAC: "00:00:00:11:22:33", NodeName: "node1",
	}, got.Spec)
	require.Empty(t, got.OwnerReferences)
	shared := allocation(ns, other.Name)
	a.Eventually(t, shared, func() bool { return true })
	require.Equal(t, netv1.ObjectRef{Name: "shared", Namespace: owner}, shared.Spec.SubnetRef)

	before := ip.DeepCopy()
	ip.Spec.NodeName = "node2"
	require.NoError(t, a.Client.Patch(context.Background(), ip, client.MergeFrom(before)))
	a.Eventually(t, got, func() bool { return got.Spec.NodeName == "node2" })

	require.NoError(t, a.Client.Delete(context.Background(), got))
	a.Eventually(t, got, func() bool { return got.Spec.NodeName == "node2" })

	require.NoError(t, a.Client.Delete(context.Background(), ip))
	gone(t, a, got)
}

func TestAllocationOnlyOfWorkloadSubnets(t *testing.T) {
	a := netapitest.Start(t)
	f := netapitest.NewDeps(t)
	ns := a.Namespace(t)
	subnetRecord(t, a, ns+".external", "ExternalNetwork", "", "public")
	a.Create(t, &fabricv1.Subnet{ObjectMeta: metav1.ObjectMeta{Name: ns + ".engine"}, Spec: fabricv1.SubnetSpec{CIDRBlock: "10.0.1.0/24"}})

	engine := ipRecord(ns, "engine", ns+".engine", "10.0.1.3")
	external := ipRecord(ns, "external", ns+".external", "10.0.1.4")
	a.Create(t, engine, external)
	stale := netapitest.IPAllocation(ns, "stale."+ns, "s1", "10.0.1.9")
	stale.Labels = map[string]string{netv1.LabelOwnerKind: "IP"}
	foreign := netapitest.IPAllocation(ns, "foreign", "s1", "10.0.1.9")
	a.Create(t, stale, foreign)
	a.Run(t, f.Deps, ipallocation.Setup)

	gone(t, a, stale)
	require.True(t, absent(t, a, allocation(ns, engine.Name)))
	require.True(t, absent(t, a, allocation(ns, external.Name)))
	require.False(t, absent(t, a, allocation(ns, foreign.Name)))

	// A record that gets an owner later, as the converter does it.
	subnetRecord(t, a, ns+".engine", "Subnet", ns, "adopted")
	got := allocation(ns, engine.Name)
	a.Eventually(t, got, func() bool { return got.Spec.SubnetRef.Name == "adopted" })
}

func TestAllocationOfAVirtualMachine(t *testing.T) {
	a := netapitest.Start(t)
	f := netapitest.NewDeps(t)
	ns := a.Namespace(t)
	subnetRecord(t, a, ns+".own", "Subnet", ns, "own")
	a.Run(t, f.Deps, ipallocation.Setup)

	ip := ipRecord(ns, "vm1", ns+".own", "10.0.1.3")
	ip.Spec.PodType = util.KindVirtualMachine
	a.Create(t, ip)
	got := allocation(ns, ip.Name)
	a.Eventually(t, got, func() bool { return got.Spec.OwnerName == "vm1" })
	require.Equal(t, util.KindVirtualMachine, got.Spec.OwnerKind)
	require.Empty(t, got.Spec.PodName)

	a.Create(t, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "virt-launcher-vm1-x", Labels: map[string]string{"vm.kubevirt.io/name": "vm1"}},
		Spec:       corev1.PodSpec{NodeName: "node1", Containers: []corev1.Container{{Name: "c", Image: "i"}}},
	})
	a.Eventually(t, got, func() bool { return got.Spec.PodName == "virt-launcher-vm1-x" })
}

func TestAllocationWritesNothingInADryRun(t *testing.T) {
	a := netapitest.Start(t)
	f := netapitest.NewDeps(t)
	cfg := netapi.DefaultConfig()
	cfg.DryRun = true
	f.SetConfig(cfg)
	ns := a.Namespace(t)
	subnetRecord(t, a, ns+".own", "Subnet", ns, "own")
	stale := netapitest.IPAllocation(ns, "stale."+ns, "s1", "10.0.1.9")
	stale.Labels = map[string]string{netv1.LabelOwnerKind: "IP"}
	ip := ipRecord(ns, "p1", ns+".own", "10.0.1.3")
	a.Create(t, stale, ip)
	a.Run(t, f.Deps, ipallocation.Setup)

	require.Never(t, func() bool {
		return absent(t, a, allocation(ns, stale.Name)) || !absent(t, a, allocation(ns, ip.Name))
	}, time.Second, 100*time.Millisecond)
}
