package backend

import (
	"cmp"
	"context"
	"net/netip"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/gateway/translate"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

func pod(ns, name, ip, router string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, UID: "uid-" + "1", Annotations: map[string]string{
			util.AllocatedAnnotation: "true", util.LogicalRouterAnnotation: router,
			util.LogicalSwitchAnnotation: "sw", util.IPAddressAnnotation: ip,
		}},
		Status: corev1.PodStatus{PodIPs: []corev1.PodIP{{IP: ip}}},
	}
}

// withRecords adds the records that Fabric keeps for the pods: their address, on a switch
// of the router that they were made for.
func withRecords(objs []client.Object) []client.Object {
	out := slices.Clone(objs)
	switches := map[string]bool{}
	for _, o := range objs {
		p, ok := o.(*corev1.Pod)
		if !ok {
			continue
		}
		router := cmp.Or(p.Annotations[madeFor], p.Annotations[util.LogicalRouterAnnotation])
		if router == "" {
			continue
		}
		if !switches[router] {
			switches[router] = true
			out = append(out, &fabricv1.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "sw-" + router}, Spec: fabricv1.SubnetSpec{Vpc: router}})
		}
		out = append(out, &fabricv1.IP{
			ObjectMeta: metav1.ObjectMeta{Name: p.Name + "." + p.Namespace},
			Spec:       fabricv1.IPSpec{PodName: p.Name, Namespace: p.Namespace, Subnet: "sw-" + router, IPAddress: p.Status.PodIPs[0].IP},
		})
	}
	return out
}

// madeFor is the router of the records of a pod whose annotation names another one.
const madeFor = "test/router-of-the-records"

func testScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s, err := netapi.NewScheme()
	require.NoError(t, err)
	return s
}

func service(ns, name string) *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
		Spec:       corev1.ServiceSpec{Ports: []corev1.ServicePort{{Name: "web", Port: 80}, {Name: "admin", Port: 81}}},
	}
}

func endpoint(ip, pod string) discoveryv1.Endpoint {
	e := discoveryv1.Endpoint{Addresses: []string{ip}}
	if pod != "" {
		e.TargetRef = &corev1.ObjectReference{Kind: "Pod", Name: pod}
	}
	return e
}

func slice(ns, svc string, port int32, endpoints ...discoveryv1.Endpoint) *discoveryv1.EndpointSlice {
	return &discoveryv1.EndpointSlice{
		ObjectMeta:  metav1.ObjectMeta{Namespace: ns, Name: svc + "-1", Labels: map[string]string{discoveryv1.LabelServiceName: svc}},
		AddressType: discoveryv1.AddressTypeIPv4,
		Ports:       []discoveryv1.EndpointPort{{Name: new("web"), Port: new(port)}},
		Endpoints:   endpoints,
	}
}

func resolve(t *testing.T, ns, svc string, port int32, objs ...client.Object) ([]netip.AddrPort, string) {
	t.Helper()
	c := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(withRecords(objs)...).Build()
	d := &Direct{Reader: c, Router: "ovn-cluster", PlatformNamespaces: func() []string { return []string{"kube-system"} }}
	key := translate.BackendKey{Namespace: ns, Service: svc, Port: port}
	require.NoError(t, d.Sync(context.Background(), []translate.BackendKey{key}))
	got, refusal := d.Endpoints(key)
	require.Empty(t, got.VPC, "Envoy reaches the default VPC from its own address")
	if refusal != nil {
		return got.Addresses, refusal.Reason
	}
	return got.Addresses, ""
}

func TestDirect(t *testing.T) {
	a := netip.MustParseAddrPort
	good := pod("app", "good", "10.16.0.5", "ovn-cluster")

	t.Run("the pods of the Service, at the target port", func(t *testing.T) {
		notReady := endpoint("10.16.0.6", "starting")
		notReady.Conditions.Ready = new(false)
		got, reason := resolve(t, "app", "web", 80, service("app", "web"), good,
			pod("app", "starting", "10.16.0.6", "ovn-cluster"),
			slice("app", "web", 8080, endpoint("10.16.0.5", "good"), notReady))
		require.Empty(t, reason)
		require.Equal(t, []netip.AddrPort{a("10.16.0.5:8080")}, got)
	})

	t.Run("a Service without ready pods has no endpoints and is no refusal", func(t *testing.T) {
		got, reason := resolve(t, "app", "web", 80, service("app", "web"), slice("app", "web", 8080, endpoint("10.16.0.9", "gone")))
		require.Empty(t, reason)
		require.Empty(t, got)
	})

	t.Run("no Service or no such port", func(t *testing.T) {
		_, reason := resolve(t, "app", "web", 80)
		require.Equal(t, "BackendNotFound", reason)
		_, reason = resolve(t, "app", "web", 90, service("app", "web"))
		require.Equal(t, "BackendNotFound", reason)
	})

	t.Run("ExternalName", func(t *testing.T) {
		svc := service("app", "web")
		svc.Spec.Type, svc.Spec.ExternalName = corev1.ServiceTypeExternalName, "kubernetes.default"
		_, reason := resolve(t, "app", "web", 80, svc)
		require.Equal(t, "UnsupportedValue", reason)
	})

	// A tenant writes the EndpointSlices of its namespace, so an address counts only when
	// a pod of the namespace holds it.
	for name, forged := range map[string]discoveryv1.Endpoint{
		"an address without a pod":              endpoint("10.96.0.1", ""),
		"an address that the named pod has not": endpoint("10.96.0.1", "good"),
		"a pod of another namespace":            {Addresses: []string{"10.16.0.7"}, TargetRef: &corev1.ObjectReference{Kind: "Pod", Name: "other", Namespace: "kube-system"}},
		"a target that is no pod":               {Addresses: []string{"10.16.0.5"}, TargetRef: &corev1.ObjectReference{Kind: "Node", Name: "good"}},
	} {
		t.Run(name, func(t *testing.T) {
			other := pod("kube-system", "other", "10.16.0.7", "ovn-cluster")
			got, reason := resolve(t, "app", "web", 80, service("app", "web"), good, other, slice("app", "web", 8080, forged))
			require.Equal(t, "UnsupportedValue", reason)
			require.Empty(t, got)

			got, reason = resolve(t, "app", "web", 80, service("app", "web"), good, other,
				slice("app", "web", 8080, forged, endpoint("10.16.0.5", "good")))
			require.Empty(t, reason, "the real pods still serve")
			require.Equal(t, []netip.AddrPort{a("10.16.0.5:8080")}, got)
		})
	}

	// Fabric gives the address of such a pod to others, and the pod's status keeps it.
	for name, end := range map[string]func(*corev1.Pod){
		"a succeeded pod": func(p *corev1.Pod) { p.Status.Phase = corev1.PodSucceeded },
		"a failed pod":    func(p *corev1.Pod) { p.Status.Phase = corev1.PodFailed },
		"a deleting pod": func(p *corev1.Pod) {
			p.DeletionTimestamp, p.Finalizers = new(metav1.Now()), []string{"example.com/hold"}
		},
	} {
		t.Run(name+" holds no address", func(t *testing.T) {
			done := pod("app", "done", "10.16.0.5", "ovn-cluster")
			end(done)
			got, reason := resolve(t, "app", "web", 80, service("app", "web"), done,
				slice("app", "web", 8080, endpoint("10.16.0.5", "done")))
			require.Empty(t, reason)
			require.Empty(t, got)
		})
	}

	t.Run("hostNetwork only in a platform namespace", func(t *testing.T) {
		host := pod("app", "host", "192.168.0.1", "")
		host.Spec.HostNetwork = true
		_, reason := resolve(t, "app", "web", 80, service("app", "web"), host, slice("app", "web", 8080, endpoint("192.168.0.1", "host")))
		require.Equal(t, "UnsupportedValue", reason)

		platform := host.DeepCopy()
		platform.Namespace = "kube-system"
		got, reason := resolve(t, "kube-system", "web", 80, service("kube-system", "web"), platform,
			slice("kube-system", "web", 6443, endpoint("192.168.0.1", "host"), endpoint("192.168.0.2", "")))
		require.Empty(t, reason)
		require.Equal(t, []netip.AddrPort{a("192.168.0.1:6443"), a("192.168.0.2:6443")}, got)
	})

	t.Run("a pod of another router is not reachable directly", func(t *testing.T) {
		_, reason := resolve(t, "app", "web", 80, service("app", "web"), pod("app", "vpc", "10.16.0.5", "vpc-a"),
			slice("app", "web", 8080, endpoint("10.16.0.5", "vpc")))
		require.Equal(t, "UnsupportedValue", reason)
	})

	// The VPCs use the same ranges, and whoever may patch a pod writes its annotations.
	t.Run("a pod of another router stays unreachable when its annotation names the default one", func(t *testing.T) {
		forged := pod("app", "vpc", "10.16.0.5", "ovn-cluster")
		forged.Annotations[madeFor] = "vpc-a"
		got, reason := resolve(t, "app", "web", 80, service("app", "web"), forged,
			slice("app", "web", 8080, endpoint("10.16.0.5", "vpc")))
		require.Equal(t, "UnsupportedValue", reason)
		require.Empty(t, got)
	})

	t.Run("a pod whose status names another address than its record", func(t *testing.T) {
		moved := pod("app", "good", "10.16.0.5", "ovn-cluster")
		c := withRecords([]client.Object{service("app", "web"), moved, slice("app", "web", 8080, endpoint("10.16.0.99", "good"))})
		moved.Status.PodIPs = []corev1.PodIP{{IP: "10.16.0.99"}}
		client := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(c...).Build()
		d := &Direct{Reader: client, Router: "ovn-cluster", PlatformNamespaces: func() []string { return nil }}
		key := translate.BackendKey{Namespace: "app", Service: "web", Port: 80}
		require.NoError(t, d.Sync(context.Background(), []translate.BackendKey{key}))
		_, refusal := d.Endpoints(key)
		require.NotNil(t, refusal)
	})

	t.Run("what is not wanted any more is gone", func(t *testing.T) {
		c := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(withRecords([]client.Object{
			service("app", "web"), good, slice("app", "web", 8080, endpoint("10.16.0.5", "good")),
		})...).Build()
		d := &Direct{Reader: c, Router: "ovn-cluster", PlatformNamespaces: func() []string { return nil }}
		key := translate.BackendKey{Namespace: "app", Service: "web", Port: 80}
		require.NoError(t, d.Sync(context.Background(), []translate.BackendKey{key}))
		require.NoError(t, d.Sync(context.Background(), nil))
		_, refusal := d.Endpoints(key)
		require.NotNil(t, refusal)
	})
}
