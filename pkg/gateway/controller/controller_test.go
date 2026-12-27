package controller

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"testing"
	"time"

	clusterv3 "github.com/envoyproxy/go-control-plane/envoy/config/cluster/v3"
	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	discoveryv3 "github.com/envoyproxy/go-control-plane/envoy/service/discovery/v3"
	"github.com/envoyproxy/go-control-plane/pkg/cache/types"
	cachev3 "github.com/envoyproxy/go-control-plane/pkg/cache/v3"
	resourcev3 "github.com/envoyproxy/go-control-plane/pkg/resource/v3"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	statuspb "google.golang.org/genproto/googleapis/rpc/status"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	gwv1 "sigs.k8s.io/gateway-api/apis/v1"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/gateway"
	"github.com/cloudyfolks-io/fabric/pkg/gateway/ir"
	"github.com/cloudyfolks-io/fabric/pkg/gateway/pki"
	"github.com/cloudyfolks-io/fabric/pkg/gateway/translate"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/netapitest"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

func TestMain(m *testing.M) { netapitest.Main(m) }

// fakeTranslate stands for gateway/translate: our classes and every route are accepted,
// and each backend of a route is a cluster with the endpoints of the resolver.
func fakeTranslate(in translate.Input) (ir.Config, translate.Statuses, error) {
	accepted := []metav1.Condition{{Type: "Accepted", Status: metav1.ConditionTrue, Reason: "Accepted"}}
	st := translate.Statuses{
		GatewayClasses: map[string]gwv1.GatewayClassStatus{},
		Gateways:       map[k8stypes.NamespacedName]gwv1.GatewayStatus{},
		HTTPRoutes:     map[k8stypes.NamespacedName]gwv1.HTTPRouteStatus{},
	}
	cfg := ir.Config{}
	for _, gw := range in.Gateways {
		name := client.ObjectKeyFromObject(&gw)
		st.Gateways[name] = gwv1.GatewayStatus{Conditions: accepted}
		cfg.Listeners = append(cfg.Listeners, ir.Listener{Gateway: name, Port: 80, Bind: 10000})
	}
	for _, class := range in.GatewayClasses {
		if class.Spec.ControllerName == gateway.ControllerName {
			st.GatewayClasses[class.Name] = gwv1.GatewayClassStatus{Conditions: accepted}
		}
	}
	for _, route := range in.HTTPRoutes {
		if route.Labels["ignore"] != "" {
			continue
		}
		st.HTTPRoutes[client.ObjectKeyFromObject(&route)] = gwv1.HTTPRouteStatus{RouteStatus: gwv1.RouteStatus{
			Parents: []gwv1.RouteParentStatus{{ParentRef: route.Spec.ParentRefs[0], ControllerName: gateway.ControllerName, Conditions: accepted}},
		}}
		for _, rule := range route.Spec.Rules {
			for _, ref := range rule.BackendRefs {
				key := translate.BackendKey{Namespace: route.Namespace, Service: string(ref.Name), Port: *ref.Port}
				st.Backends = append(st.Backends, key)
				backends, _ := in.Endpoints(key)
				cfg.Clusters = append(cfg.Clusters, ir.Cluster{Name: fmt.Sprintf("%s/%s", route.Namespace, ref.Name), Endpoints: backends.Addresses})
			}
		}
	}
	return cfg, st, nil
}

// fakeSnapshot names a cluster after the configuration's cluster and its endpoints.
func fakeSnapshot(cfg ir.Config, version string, _ map[string]netip.Addr) (*cachev3.Snapshot, error) {
	var clusters []types.Resource
	for _, c := range cfg.Clusters {
		clusters = append(clusters, &clusterv3.Cluster{Name: fmt.Sprintf("%s=%v", c.Name, c.Endpoints)})
	}
	return cachev3.NewSnapshot(version, map[resourcev3.Type][]types.Resource{resourcev3.ClusterType: clusters})
}

func freeAddress(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	require.NoError(t, l.Close())
	return l.Addr().String()
}

type envoy struct {
	stream    discoveryv3.AggregatedDiscoveryService_StreamAggregatedResourcesClient
	responses chan *discoveryv3.DiscoveryResponse
}

func connect(t *testing.T, address string, cfg *tls.Config) (*envoy, error) {
	t.Helper()
	conn, err := grpc.NewClient(address, grpc.WithTransportCredentials(credentials.NewTLS(cfg)))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	stream, err := discoveryv3.NewAggregatedDiscoveryServiceClient(conn).StreamAggregatedResources(ctx)
	if err != nil {
		return nil, err
	}
	e := &envoy{stream: stream, responses: make(chan *discoveryv3.DiscoveryResponse, 100)}
	if err := stream.Send(&discoveryv3.DiscoveryRequest{Node: &corev3.Node{Id: "envoy-1"}, TypeUrl: resourcev3.ClusterType}); err != nil {
		_, err = stream.Recv()
		return nil, err
	}
	first, err := stream.Recv()
	if err != nil {
		return nil, err
	}
	e.responses <- first
	go func() {
		for {
			r, err := stream.Recv()
			if err != nil {
				return
			}
			e.responses <- r
		}
	}()
	return e, nil
}

func (e *envoy) answer(t *testing.T, r *discoveryv3.DiscoveryResponse, accepted string, nack bool) {
	t.Helper()
	req := &discoveryv3.DiscoveryRequest{TypeUrl: r.TypeUrl, ResponseNonce: r.Nonce, VersionInfo: r.VersionInfo}
	if nack {
		req.VersionInfo, req.ErrorDetail = accepted, &statuspb.Status{Message: "no"}
	}
	require.NoError(t, e.stream.Send(req))
}

// until acknowledges every response and returns the one whose clusters satisfy done.
func (e *envoy) until(t *testing.T, done func([]string) bool) *discoveryv3.DiscoveryResponse {
	t.Helper()
	for {
		select {
		case r := <-e.responses:
			var names []string
			for _, res := range r.Resources {
				c := &clusterv3.Cluster{}
				require.NoError(t, res.UnmarshalTo(c))
				names = append(names, c.Name)
			}
			if done(names) {
				return r
			}
			e.answer(t, r, "", false)
		case <-time.After(10 * time.Second):
			t.Fatal("no such configuration reached Envoy")
		}
	}
}

func has(name string) func([]string) bool {
	return func(names []string) bool { return slices.Contains(names, name) }
}

func TestController(t *testing.T) {
	api := netapitest.Start(t)
	ctx := context.Background()
	d := netapitest.NewDeps(t).Deps
	address := freeAddress(t)
	o := options{
		translate: fakeTranslate, snapshot: fakeSnapshot,
		listen: func(int32) []string { return []string{address} },
		podIPs: []string{"10.1.2.3"}, poll: 100 * time.Millisecond,
	}
	api.Create(t, &gwv1.GatewayClass{
		ObjectMeta: metav1.ObjectMeta{Name: "fabric"},
		Spec:       gwv1.GatewayClassSpec{ControllerName: gateway.ControllerName},
	})
	api.Run(t, d, func(mgr manager.Manager, d *netapi.Deps) error { return setup(mgr, d, o) })

	secretKey := client.ObjectKey{Namespace: gateway.Namespace, Name: pki.EnvoySecret}
	time.Sleep(500 * time.Millisecond)
	require.Error(t, api.Client.Get(ctx, secretKey, &corev1.Secret{}), "nothing happens without the namespace of Envoy")
	_, err := net.DialTimeout("tcp", address, time.Second)
	require.Error(t, err, "no port is open either")

	api.Create(t, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: gateway.Namespace}})
	secret := &corev1.Secret{}
	require.Eventually(t, func() bool { return api.Client.Get(ctx, secretKey, secret) == nil }, 10*time.Second, 100*time.Millisecond)

	ns := api.Namespace(t)
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "web-0", Annotations: map[string]string{
			util.AllocatedAnnotation: "true", util.LogicalRouterAnnotation: util.DefaultVpc,
			util.LogicalSwitchAnnotation: "ovn-default", util.IPAddressAnnotation: "10.16.0.5",
		}},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "i"}}},
	}
	api.Create(t, pod,
		&fabricv1.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "ovn-default"}, Spec: fabricv1.SubnetSpec{Vpc: util.DefaultVpc, CIDRBlock: "10.16.0.0/16", Gateway: "10.16.0.1"}},
		&fabricv1.IP{ObjectMeta: metav1.ObjectMeta{Name: "web-0." + ns}, Spec: fabricv1.IPSpec{
			PodName: "web-0", Namespace: ns, Subnet: "ovn-default", IPAddress: "10.16.0.5", V4IPAddress: "10.16.0.5", MacAddress: "02:00:00:00:00:05",
		}},
	)
	pod.Status.PodIPs = []corev1.PodIP{{IP: "10.16.0.5"}}
	require.NoError(t, api.Client.Status().Update(ctx, pod))
	api.Create(t,
		&corev1.Service{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "web"},
			Spec:       corev1.ServiceSpec{Ports: []corev1.ServicePort{{Port: 80}}},
		},
		&discoveryv1.EndpointSlice{
			ObjectMeta:  metav1.ObjectMeta{Namespace: ns, Name: "web-1", Labels: map[string]string{discoveryv1.LabelServiceName: "web"}},
			AddressType: discoveryv1.AddressTypeIPv4,
			Ports:       []discoveryv1.EndpointPort{{Port: new(int32(8080))}},
			Endpoints:   []discoveryv1.Endpoint{{Addresses: []string{"10.16.0.5"}, TargetRef: &corev1.ObjectReference{Kind: "Pod", Name: "web-0"}}},
		},
	)
	route := &gwv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "web"},
		Spec: gwv1.HTTPRouteSpec{
			CommonRouteSpec: gwv1.CommonRouteSpec{ParentRefs: []gwv1.ParentReference{{Name: "public"}}},
			Rules: []gwv1.HTTPRouteRule{{BackendRefs: []gwv1.HTTPBackendRef{{BackendRef: gwv1.BackendRef{
				BackendObjectReference: gwv1.BackendObjectReference{Name: "web", Port: new(gwv1.PortNumber(80))},
			}}}}},
		},
	}
	api.Create(t, route)
	// Another controller reports on the same route.
	route.Status.Parents = []gwv1.RouteParentStatus{{
		ParentRef: gwv1.ParentReference{Name: "other"}, ControllerName: "example.com/other",
		Conditions: []metav1.Condition{{Type: "Accepted", Status: metav1.ConditionTrue, Reason: "Accepted", LastTransitionTime: metav1.Now()}},
	}}
	require.NoError(t, api.Client.Status().Update(ctx, route))

	controllers := func() []string {
		var out []string
		for _, p := range route.Status.Parents {
			out = append(out, string(p.ControllerName))
		}
		return out
	}

	t.Run("statuses are written beside those of others", func(t *testing.T) {
		api.Eventually(t, route, func() bool { return len(route.Status.Parents) == 2 })
		require.ElementsMatch(t, []string{"example.com/other", gateway.ControllerName}, controllers())
		class := &gwv1.GatewayClass{ObjectMeta: metav1.ObjectMeta{Name: "fabric"}}
		api.Eventually(t, class, func() bool {
			return slices.ContainsFunc(class.Status.Conditions, func(c metav1.Condition) bool {
				return c.Type == "Accepted" && c.Status == metav1.ConditionTrue
			})
		})
	})

	t.Run("a Gateway gets its Service and says so", func(t *testing.T) {
		gw := &gwv1.Gateway{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "public"},
			Spec: gwv1.GatewaySpec{GatewayClassName: "fabric", Listeners: []gwv1.Listener{
				{Name: "http", Port: 80, Protocol: gwv1.HTTPProtocolType},
			}},
		}
		api.Create(t, gw)
		services := &corev1.ServiceList{}
		require.Eventually(t, func() bool {
			err := api.Client.List(ctx, services, client.InNamespace(gateway.Namespace),
				client.MatchingLabels{gateway.ManagedByLabel: gateway.ServiceLabelValue(ns, "public")})
			return err == nil && len(services.Items) == 1
		}, 10*time.Second, 100*time.Millisecond)
		api.Eventually(t, gw, func() bool {
			return slices.ContainsFunc(gw.Status.Conditions, func(c metav1.Condition) bool { return c.Type == "Programmed" })
		})
	})

	t.Run("the Service names the controller", func(t *testing.T) {
		service := &corev1.Service{}
		require.NoError(t, api.Client.Get(ctx, client.ObjectKey{Namespace: gateway.Namespace, Name: XDSService}, service))
		require.Equal(t, corev1.ClusterIPNone, service.Spec.ClusterIP)
		require.EqualValues(t, netapi.DefaultConfig().XDSPort, service.Spec.Ports[0].Port)
		slice := &discoveryv1.EndpointSlice{}
		require.NoError(t, api.Client.Get(ctx, client.ObjectKey{Namespace: gateway.Namespace, Name: XDSService + "-ipv4"}, slice))
		require.Equal(t, []string{"10.1.2.3"}, slice.Endpoints[0].Addresses)
		require.Equal(t, XDSService, slice.Labels[discoveryv1.LabelServiceName])
	})

	roots := x509.NewCertPool()
	require.True(t, roots.AppendCertsFromPEM(secret.Data["ca.crt"]))
	certificate, err := tls.X509KeyPair(secret.Data[corev1.TLSCertKey], secret.Data[corev1.TLSPrivateKeyKey])
	require.NoError(t, err)
	trusted := &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots, ServerName: xdsServerName, Certificates: []tls.Certificate{certificate}}

	t.Run("a client without a certificate of the authority is refused", func(t *testing.T) {
		anonymous := trusted.Clone()
		anonymous.Certificates = nil
		_, err := connect(t, address, anonymous)
		require.Error(t, err)

		foreign := &pki.Authority{Client: api.Client, Namespace: api.Namespace(t), ServerName: xdsServerName, Now: time.Now}
		_, err = foreign.Ensure(ctx)
		require.NoError(t, err)
		other := &corev1.Secret{}
		require.NoError(t, api.Client.Get(ctx, client.ObjectKey{Namespace: foreign.Namespace, Name: pki.EnvoySecret}, other))
		intruder := trusted.Clone()
		intruder.Certificates = make([]tls.Certificate, 1)
		intruder.Certificates[0], err = tls.X509KeyPair(other.Data[corev1.TLSCertKey], other.Data[corev1.TLSPrivateKeyKey])
		require.NoError(t, err)
		_, err = connect(t, address, intruder)
		require.Error(t, err)
	})

	t.Run("Envoy gets the pods of the Service and keeps them when it rejects a change", func(t *testing.T) {
		e, err := connect(t, address, trusted)
		require.NoError(t, err)
		web := ns + "/web=[10.16.0.5:8080]"
		good := e.until(t, has(web))
		e.answer(t, good, "", false)

		second := route.DeepCopy()
		second.ObjectMeta = metav1.ObjectMeta{Namespace: ns, Name: "second"}
		second.Spec.Rules[0].BackendRefs[0].Name = "second"
		second.Status = gwv1.HTTPRouteStatus{}
		api.Create(t, second)
		refused := e.until(t, has(ns+"/second=[]"))
		before := testutil.ToFloat64(configRejected.WithLabelValues("nack"))
		e.answer(t, refused, good.VersionInfo, true)
		select {
		case r := <-e.responses:
			t.Fatalf("the rejected configuration was sent again: %s %s %v after %s", r.VersionInfo, r.TypeUrl, r.Resources, refused.VersionInfo)
		case <-time.After(time.Second):
		}
		assert.Equal(t, before+1, testutil.ToFloat64(configRejected.WithLabelValues("nack")))

		require.NoError(t, api.Client.Delete(ctx, second))
		third := route.DeepCopy()
		third.ObjectMeta = metav1.ObjectMeta{Namespace: ns, Name: "third"}
		third.Spec.Rules[0].BackendRefs[0].Name = "third"
		third.Status = gwv1.HTTPRouteStatus{}
		api.Create(t, third)
		e.until(t, has(ns+"/third=[]"))
	})

	t.Run("an entry of ours goes when the route is not ours any more", func(t *testing.T) {
		require.Eventually(t, func() bool {
			if api.Client.Get(ctx, client.ObjectKeyFromObject(route), route) != nil {
				return false
			}
			route.Labels = map[string]string{"ignore": "yes"}
			return api.Client.Update(ctx, route) == nil
		}, 10*time.Second, 50*time.Millisecond)
		api.Eventually(t, route, func() bool { return len(route.Status.Parents) == 1 })
		require.Equal(t, []string{"example.com/other"}, controllers())
	})
}
