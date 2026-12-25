package controller

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/netapitest"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

func (f *lbFixture) hold(pool, key string, addresses ...string) {
	f.t.Helper()
	_, err := f.addresses.Claim(f.t.Context(), netapi.Claim{Pool: pool, Key: key, Addresses: addresses})
	require.NoError(f.t, err)
}

func TestServiceWithoutAClaimKeepsItsAddress(t *testing.T) {
	public := lbExternalNetwork("public", "pool", "192.0.2.0/24", true)

	for name, port := range map[string]int32{"other port": 443, "same port": 80} {
		t.Run("a new service gets another address, "+name, func(t *testing.T) {
			f := newLbFixture(t, []*corev1.Service{servedService("old", 80, nil, "192.0.2.10"), servedService("anew", port, nil)}, public)
			f.addresses.Add("pool", "192.0.2.10", "192.0.2.11")

			require.NoError(t, f.sync("anew"))
			require.NoError(t, f.sync("old"))

			require.Equal(t, []string{"192.0.2.11"}, ingressIPs(f.get("anew")))
			require.Equal(t, []string{"192.0.2.10"}, ingressIPs(f.get("old")))
			require.Equal(t, []string{"192.0.2.10"}, f.held("pool", "old"))
		})
	}

	t.Run("two services with one address are not renumbered", func(t *testing.T) {
		f := newLbFixture(t, []*corev1.Service{servedService("a", 80, nil, "192.0.2.10"), servedService("b", 443, nil, "192.0.2.10")}, public)
		f.addresses.Add("pool", "192.0.2.11")

		require.Error(t, f.sync("b"))

		require.Equal(t, []string{"192.0.2.10"}, ingressIPs(f.get("b")))
		require.Equal(t, reasonOvnLbSvcAllocationFailed, f.reason("b"))
	})

	t.Run("a new address of a served service is given back", func(t *testing.T) {
		f := newLbFixture(t, []*corev1.Service{servedService("old", 80, nil, "192.0.2.10", "192.0.2.11"), servedService("anew", 80, nil)}, public)
		f.hold("pool", "ElasticIP/x/y", "192.0.2.11")
		f.addresses.Add("pool", "192.0.2.10")

		require.Error(t, f.sync("anew"))

		require.Empty(t, ingressIPs(f.get("anew")))
		require.Empty(t, f.held("pool", "anew"))
	})
}

func TestServiceThatCannotMoveKeepsItsAddress(t *testing.T) {
	public := lbExternalNetwork("public", "pool", "192.0.2.0/24", true)
	wants := func(ip string) map[string]string { return map[string]string{util.LoadBalancerIPsAnnotation: ip} }

	t.Run("requested address is taken", func(t *testing.T) {
		f := newLbFixture(t, []*corev1.Service{servedService("web", 80, wants("192.0.2.20"), "192.0.2.10")}, public)
		f.hold("pool", "Service/default/web", "192.0.2.10")
		f.hold("pool", "ElasticIP/x/y", "192.0.2.20")

		for range 2 {
			require.Error(t, f.sync("web"))
		}

		require.Equal(t, []string{"192.0.2.10"}, ingressIPs(f.get("web")))
		require.Equal(t, []string{"192.0.2.10"}, f.held("pool", "web"))
		require.Equal(t, reasonOvnLbSvcAllocationFailed, f.reason("web"))
	})

	t.Run("the other network is full", func(t *testing.T) {
		f := newLbFixture(t, []*corev1.Service{servedService("web", 80, map[string]string{util.LoadBalancerPoolAnnotation: "full"}, "192.0.2.10")},
			public, lbExternalNetwork("full", "pool-full", "203.0.113.0/24", false))

		require.Error(t, f.sync("web"))

		require.Equal(t, []string{"192.0.2.10"}, ingressIPs(f.get("web")))
		require.Equal(t, reasonOvnLbSvcAddressExhausted, f.reason("web"))
	})

	t.Run("a sharing service has another address", func(t *testing.T) {
		shared := map[string]string{util.LoadBalancerSharedIPAnnotation: "k"}
		moving := map[string]string{util.LoadBalancerSharedIPAnnotation: "k", util.LoadBalancerIPsAnnotation: "192.0.2.20"}
		f := newLbFixture(t, []*corev1.Service{servedService("a", 80, shared, "192.0.2.10"), servedService("b", 443, moving, "192.0.2.10")}, public)

		require.Error(t, f.sync("b"))

		require.Equal(t, []string{"192.0.2.10"}, ingressIPs(f.get("b")))
		require.Equal(t, reasonOvnLbSvcPortConflict, f.reason("b"))
	})
}

func TestServiceOnASharedServicesNetwork(t *testing.T) {
	services := lbExternalNetwork("services", "services", "100.66.0.0/24", true)
	services.Spec.Purpose = netv1.PurposeSharedServices
	services.Spec.ServiceSelector = nil
	pool := func(name string) map[string]string {
		return map[string]string{util.LoadBalancerPoolAnnotation: name}
	}

	for name, annotations := range map[string]map[string]string{
		"named":              pool("services"),
		"by its address":     nil,
		"under the old pool": pool("services-plane"),
	} {
		t.Run(name, func(t *testing.T) {
			f := newLbFixture(t, []*corev1.Service{servedService("web", 80, annotations, "100.66.0.10")}, services)

			require.NoError(t, f.sync("web"))

			require.Equal(t, []string{"100.66.0.10"}, f.held("services", "web"))
			require.Equal(t, reasonOvnLbSvcAllocated, f.reason("web"))
		})
	}

	t.Run("claim is restored", func(t *testing.T) {
		claims, err := restoreServiceClaims(t.Context(), externalNetworkClient(t, services, servedService("web", 80, pool("services-plane"), "100.66.0.10")))

		require.NoError(t, err)
		require.Equal(t, []netapi.Claim{{Pool: "services", Key: "Service/default/web", Addresses: []string{"100.66.0.10"}}}, claims)
	})

	t.Run("not the default of a service", func(t *testing.T) {
		f := newLbFixture(t, []*corev1.Service{servedService("web", 80, nil)}, services)
		f.addresses.Add("services", "100.66.0.20")

		require.NoError(t, f.sync("web"))

		require.Empty(t, ingressIPs(f.get("web")))
		require.Equal(t, reasonOvnLbSvcNetworkSelectionFailed, f.reason("web"))
	})
}

func TestServiceTakesOverItsOvnEip(t *testing.T) {
	eip := &fabricv1.OvnEip{
		ObjectMeta: metav1.ObjectMeta{Name: "lb-uid", Labels: map[string]string{util.LoadBalancerServiceLabel: "default.web"}},
		Spec:       fabricv1.OvnEipSpec{ExternalSubnet: "pool"},
		Status:     fabricv1.OvnEipStatus{V4Ip: "192.0.2.10", MacAddress: "00:00:00:00:00:10"},
	}
	fixture := func(t *testing.T) *lbFixture {
		f := newLbFixture(t, []*corev1.Service{servedService("web", 80, nil, "192.0.2.10")}, lbExternalNetwork("public", "pool", "192.0.2.0/24", true))
		_, err := f.c.config.FabricClient.FabricV1().OvnEips().Create(t.Context(), eip.DeepCopy(), metav1.CreateOptions{})
		require.NoError(t, err)
		require.Eventually(t, func() bool { _, err := f.c.ovnEipsLister.Get(eip.Name); return err == nil }, 5*time.Second, 10*time.Millisecond)
		require.NoError(t, f.c.ipam.AddOrUpdateSubnet("pool", "192.0.2.0/24", "192.0.2.1", nil))
		f.c.initOvnEipAddress(eip)
		require.NotEmpty(t, f.c.ipam.GetPodAddress(eip.Name))
		return f
	}
	gone := func(t *testing.T, f *lbFixture) {
		require.Empty(t, f.c.ipam.GetPodAddress(eip.Name))
		list, err := f.c.config.FabricClient.FabricV1().OvnEips().List(t.Context(), metav1.ListOptions{})
		require.NoError(t, err)
		require.Empty(t, list.Items)
	}

	t.Run("when it claims its address", func(t *testing.T) {
		f := fixture(t)

		require.NoError(t, f.sync("web"))

		require.Equal(t, []string{"192.0.2.10"}, f.held("pool", "web"))
		gone(t, f)
	})

	t.Run("when it is deleted", func(t *testing.T) {
		f := fixture(t)
		svc := f.get("web")
		require.NoError(t, f.c.config.KubeClient.CoreV1().Services("default").Delete(t.Context(), "web", metav1.DeleteOptions{}))
		require.Eventually(t, func() bool { _, err := f.c.servicesLister.Services("default").Get("web"); return err != nil }, 5*time.Second, 10*time.Millisecond)

		require.NoError(t, f.c.handleDelOvnLbSvc(newOvnLbSvcRelease(svc, util.DefaultVpc)))

		gone(t, f)
	})
}

func TestServiceIsRetriedWhenTheNamespaceCannotBeRead(t *testing.T) {
	network := lbExternalNetwork("public", "pool", "192.0.2.0/24", true)
	network.Spec.AllowedNamespaces = netv1.AllowedNamespaces{From: netv1.NamespacesFromSelector, Selector: &metav1.LabelSelector{}}
	f := newLbFixture(t, []*corev1.Service{servedService("web", 80, nil)}, network)
	f.c.externalNetworks = interceptor.NewClient(f.c.externalNetworks.(ctrlclient.WithWatch), interceptor.Funcs{
		Get: func(context.Context, ctrlclient.WithWatch, ctrlclient.ObjectKey, ctrlclient.Object, ...ctrlclient.GetOption) error {
			return errors.New("no answer")
		},
	})

	require.ErrorContains(t, f.sync("web"), "no answer")

	require.Empty(t, f.get("web").Status.Conditions)
}

func TestNamespaceLabelsRequeueServices(t *testing.T) {
	api := netapitest.Start(t)
	f := newLbFixture(t, []*corev1.Service{servedService("web", 80, nil)})
	f.c.config.KubeRestConfig = api.Config
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default"}}
	require.NoError(t, ctrlclient.IgnoreAlreadyExists(api.Client.Create(ctx, namespace)))
	require.NoError(t, f.c.startExternalNetworkSource(ctx))
	require.Zero(t, f.c.addOrUpdateOvnLbSvcQueue.Len())

	require.NoError(t, api.Client.Patch(ctx, namespace, ctrlclient.RawPatch("application/merge-patch+json", []byte(`{"metadata":{"labels":{"tier":"edge"}}}`))))

	require.Eventually(t, func() bool { return f.c.addOrUpdateOvnLbSvcQueue.Len() == 1 }, 10*time.Second, 20*time.Millisecond)
}
