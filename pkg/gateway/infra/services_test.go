package infra_test

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gwv1 "sigs.k8s.io/gateway-api/apis/v1"

	gatewayapi "github.com/cloudyfolks-io/fabric/pkg/gateway"
	"github.com/cloudyfolks-io/fabric/pkg/gateway/infra"
	"github.com/cloudyfolks-io/fabric/pkg/gateway/ir"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/netapitest"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

func TestMain(m *testing.M) { netapitest.Main(m) }

func start(t *testing.T) *netapitest.API {
	t.Helper()
	api := netapitest.Start(t)
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: gatewayapi.Namespace}}
	require.NoError(t, client.IgnoreAlreadyExists(api.Client.Create(context.Background(), ns)))
	// The Services of an earlier test have the same namespace.
	require.NoError(t, api.Client.DeleteAllOf(context.Background(), &corev1.Service{}, client.InNamespace(gatewayapi.Namespace)))
	return api
}

func newGateway(namespace, name string) gwv1.Gateway {
	return gwv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name, Generation: 3},
		Spec:       gwv1.GatewaySpec{GatewayClassName: "fabric"},
	}
}

func listener(gw gwv1.Gateway, port, bind int32) ir.Listener {
	return ir.Listener{Gateway: types.NamespacedName{Namespace: gw.Namespace, Name: gw.Name}, Port: port, Bind: bind}
}

// statuses is what translate reports for Gateways that have a listener.
func statuses(gws ...gwv1.Gateway) map[types.NamespacedName]gwv1.GatewayStatus {
	out := map[types.NamespacedName]gwv1.GatewayStatus{}
	for _, g := range gws {
		out[types.NamespacedName{Namespace: g.Namespace, Name: g.Name}] = gwv1.GatewayStatus{Conditions: []metav1.Condition{{
			Type: string(gwv1.GatewayConditionProgrammed), Status: metav1.ConditionTrue,
			Reason: string(gwv1.GatewayReasonProgrammed), ObservedGeneration: g.Generation,
		}}}
	}
	return out
}

func apply(t *testing.T, api *netapitest.API, gws []gwv1.Gateway, listeners []ir.Listener) map[types.NamespacedName]gwv1.GatewayStatus {
	t.Helper()
	out := statuses(gws...)
	require.NoError(t, infra.Apply(context.Background(), api.Client, gws, listeners, out))
	return out
}

func services(t *testing.T, api *netapitest.API) []corev1.Service {
	t.Helper()
	list := &corev1.ServiceList{}
	require.NoError(t, api.Client.List(context.Background(), list, client.InNamespace(gatewayapi.Namespace)))
	return list.Items
}

func service(t *testing.T, api *netapitest.API, gw gwv1.Gateway) corev1.Service {
	t.Helper()
	var found []corev1.Service
	for _, s := range services(t, api) {
		if s.Labels[gatewayapi.ManagedByLabel] == gatewayapi.ServiceLabelValue(gw.Namespace, gw.Name) {
			found = append(found, s)
		}
	}
	require.Len(t, found, 1, "Service of %s/%s", gw.Namespace, gw.Name)
	return found[0]
}

func ports(s corev1.Service) map[int32]int32 {
	out := map[int32]int32{}
	for _, p := range s.Spec.Ports {
		out[p.Port] = p.TargetPort.IntVal
	}
	return out
}

func programmed(t *testing.T, s gwv1.GatewayStatus) metav1.Condition {
	t.Helper()
	require.Len(t, s.Conditions, 1)
	return s.Conditions[0]
}

func TestApplyCreatesTheServiceOfAGateway(t *testing.T) {
	api := start(t)
	gw := newGateway("team", "public")
	gw.Spec.Infrastructure = &gwv1.GatewayInfrastructure{
		Labels: map[gwv1.LabelKey]gwv1.LabelValue{"tier": "edge"},
		Annotations: map[gwv1.AnnotationKey]gwv1.AnnotationValue{
			"lb.fabric.cloudyfolks.io/address-pool": "public",
			gatewayapi.LBClassAnnotation:            "kube-vip.io/kube-vip-class",
		},
	}
	gw.Spec.Addresses = []gwv1.GatewaySpecAddress{{Value: "192.0.2.10"}}

	got := apply(t, api, []gwv1.Gateway{gw}, []ir.Listener{listener(gw, 80, 10000), listener(gw, 443, 10001)})

	s := service(t, api, gw)
	assert.Equal(t, corev1.ServiceTypeLoadBalancer, s.Spec.Type)
	assert.Equal(t, corev1.ServiceExternalTrafficPolicyLocal, s.Spec.ExternalTrafficPolicy)
	require.NotNil(t, s.Spec.IPFamilyPolicy)
	assert.Equal(t, corev1.IPFamilyPolicyPreferDualStack, *s.Spec.IPFamilyPolicy)
	assert.Equal(t, map[string]string{"app.kubernetes.io/name": gatewayapi.EnvoyAppLabel}, s.Spec.Selector)
	assert.Equal(t, map[int32]int32{80: 10000, 443: 10001}, ports(s))
	assert.Equal(t, "edge", s.Labels["tier"])
	assert.Equal(t, "public", s.Annotations["lb.fabric.cloudyfolks.io/address-pool"])
	assert.Equal(t, "192.0.2.10", s.Annotations[util.LoadBalancerIPsAnnotation])
	assert.Equal(t, "192.0.2.10", s.Spec.LoadBalancerIP)
	require.NotNil(t, s.Spec.LoadBalancerClass)
	assert.Equal(t, "kube-vip.io/kube-vip-class", *s.Spec.LoadBalancerClass)

	status := got[types.NamespacedName{Namespace: "team", Name: "public"}]
	assert.Empty(t, status.Addresses)
	c := programmed(t, status)
	assert.Equal(t, metav1.ConditionFalse, c.Status)
	assert.Equal(t, string(gwv1.GatewayReasonAddressNotAssigned), c.Reason)
	assert.EqualValues(t, 3, c.ObservedGeneration)
}

func setIngress(t *testing.T, api *netapitest.API, s corev1.Service, ips ...string) {
	t.Helper()
	for _, ip := range ips {
		s.Status.LoadBalancer.Ingress = append(s.Status.LoadBalancer.Ingress, corev1.LoadBalancerIngress{IP: ip})
	}
	require.NoError(t, api.Client.Status().Update(context.Background(), &s))
}

func TestApplyReportsTheAddressesOfTheService(t *testing.T) {
	api := start(t)
	gw := newGateway("team", "public")
	listeners := []ir.Listener{listener(gw, 80, 10000)}
	apply(t, api, []gwv1.Gateway{gw}, listeners)
	setIngress(t, api, service(t, api, gw), "192.0.2.10")

	name := types.NamespacedName{Namespace: "team", Name: "public"}
	status := apply(t, api, []gwv1.Gateway{gw}, listeners)[name]
	require.Len(t, status.Addresses, 1)
	assert.Equal(t, gwv1.IPAddressType, *status.Addresses[0].Type)
	assert.Equal(t, "192.0.2.10", status.Addresses[0].Value)
	assert.Equal(t, metav1.ConditionTrue, programmed(t, status).Status)

	gw.Spec.Addresses = []gwv1.GatewaySpecAddress{{Value: "192.0.2.99"}}
	status = apply(t, api, []gwv1.Gateway{gw}, listeners)[name]
	c := programmed(t, status)
	assert.Equal(t, metav1.ConditionFalse, c.Status)
	assert.Equal(t, string(gwv1.GatewayReasonAddressNotUsable), c.Reason)
}

func TestApplyUpdatesTheServiceAndKeepsWhatOthersWrote(t *testing.T) {
	api := start(t)
	gw := newGateway("team", "public")
	gw.Spec.Infrastructure = &gwv1.GatewayInfrastructure{Annotations: map[gwv1.AnnotationKey]gwv1.AnnotationValue{"example.com/a": "1"}}
	gw.Spec.Addresses = []gwv1.GatewaySpecAddress{{Value: "192.0.2.10"}}
	apply(t, api, []gwv1.Gateway{gw}, []ir.Listener{listener(gw, 80, 10000), listener(gw, 443, 10001)})

	before := service(t, api, gw)
	other := before.DeepCopy()
	other.Annotations["ovn.kubernetes.io/router_lb_rule_vips"] = "192.0.2.10"
	require.NoError(t, api.Client.Update(context.Background(), other, client.FieldOwner("lb-controller")))

	gw.Spec.Infrastructure = nil
	gw.Spec.Addresses = nil
	apply(t, api, []gwv1.Gateway{gw}, []ir.Listener{listener(gw, 443, 10001)})

	after := service(t, api, gw)
	assert.Equal(t, before.UID, after.UID)
	assert.Equal(t, map[int32]int32{443: 10001}, ports(after))
	assert.Equal(t, "192.0.2.10", after.Annotations["ovn.kubernetes.io/router_lb_rule_vips"])
	assert.NotContains(t, after.Annotations, "example.com/a")
	assert.NotContains(t, after.Annotations, util.LoadBalancerIPsAnnotation)
	assert.Empty(t, after.Spec.LoadBalancerIP)
	var nodePort int32
	for _, p := range before.Spec.Ports {
		if p.Port == 443 {
			nodePort = p.NodePort
		}
	}
	assert.Equal(t, nodePort, after.Spec.Ports[0].NodePort)
}

// The class of a Service cannot change, so the Service is made again.
func TestApplyMakesTheServiceAgainForAnotherClass(t *testing.T) {
	api := start(t)
	gw := newGateway("team", "public")
	listeners := []ir.Listener{listener(gw, 80, 10000)}
	class := func(c string) *gwv1.GatewayInfrastructure {
		return &gwv1.GatewayInfrastructure{Annotations: map[gwv1.AnnotationKey]gwv1.AnnotationValue{gatewayapi.LBClassAnnotation: gwv1.AnnotationValue(c)}}
	}
	gw.Spec.Infrastructure = class("example.com/a")
	apply(t, api, []gwv1.Gateway{gw}, listeners)

	gw.Spec.Infrastructure = class("example.com/b")
	apply(t, api, []gwv1.Gateway{gw}, listeners)
	assert.Equal(t, "example.com/b", *service(t, api, gw).Spec.LoadBalancerClass)

	gw.Spec.Infrastructure = nil
	apply(t, api, []gwv1.Gateway{gw}, listeners)
	assert.Nil(t, service(t, api, gw).Spec.LoadBalancerClass)
}

func TestApplyTakesOverAServiceThatNamesTheGateway(t *testing.T) {
	// A Service that somebody else wrote keeps no port of its own.
	for name, ports := range map[string][]corev1.ServicePort{
		"with a port too many": {
			{Name: "p80", Port: 80, TargetPort: intstr.FromInt32(10007)},
			{Name: "p443", Port: 443, TargetPort: intstr.FromInt32(443)},
		},
		"with one port without a name":                {{Port: 8080}},
		"with the name of the port on another number": {{Name: "p80", Port: 8080}},
		"with the number of the port for UDP": {
			{Name: "p80", Port: 80, TargetPort: intstr.FromInt32(10007)},
			{Name: "quic", Port: 80, Protocol: corev1.ProtocolUDP},
		},
	} {
		t.Run(name, func(t *testing.T) {
			api := start(t)
			gw := newGateway("team", "public")
			existing := &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{Namespace: gatewayapi.Namespace, Name: "by-hand", Labels: map[string]string{gatewayapi.ManagedByLabel: "team.public"}},
				Spec:       corev1.ServiceSpec{Type: corev1.ServiceTypeLoadBalancer, Ports: ports},
			}
			api.Create(t, existing)

			apply(t, api, []gwv1.Gateway{gw}, []ir.Listener{listener(gw, 80, 10007)})

			s := service(t, api, gw)
			assert.Equal(t, "by-hand", s.Name)
			assert.Equal(t, existing.Spec.ClusterIP, s.Spec.ClusterIP)
			assert.Equal(t, corev1.ServiceExternalTrafficPolicyLocal, s.Spec.ExternalTrafficPolicy)
			require.Len(t, s.Spec.Ports, 1)
			assert.Equal(t, corev1.ProtocolTCP, s.Spec.Ports[0].Protocol)
			assert.EqualValues(t, 80, s.Spec.Ports[0].Port)
			assert.EqualValues(t, 10007, s.Spec.Ports[0].TargetPort.IntVal)
			// The node port of a port that stays does not move.
			if ports[0].Port == 80 {
				assert.Equal(t, existing.Spec.Ports[0].NodePort, s.Spec.Ports[0].NodePort)
			}
		})
	}
}

func TestApplyRemovesOnlyTheServicesOfGatewaysThatAreGone(t *testing.T) {
	api := start(t)
	kept, broken, gone := newGateway("team", "kept"), newGateway("team", "broken"), newGateway("team", "gone")
	all := []gwv1.Gateway{kept, broken, gone}
	apply(t, api, all, []ir.Listener{listener(kept, 80, 10000), listener(broken, 80, 10001), listener(gone, 80, 10002)})
	foreign := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Namespace: gatewayapi.Namespace, Name: "foreign"},
		Spec:       corev1.ServiceSpec{Ports: []corev1.ServicePort{{Port: 80}}},
	}
	api.Create(t, foreign)

	// broken has no listener that Envoy can serve: its address stays.
	got := apply(t, api, []gwv1.Gateway{kept, broken}, []ir.Listener{listener(kept, 80, 10000)})

	var names []string
	for _, s := range services(t, api) {
		names = append(names, s.Labels[gatewayapi.ManagedByLabel]+"/"+s.Name)
	}
	assert.Len(t, names, 3, names)
	assert.Equal(t, map[int32]int32{80: 10001}, ports(service(t, api, broken)))
	assert.Len(t, got, 2)
	err := api.Client.Get(context.Background(), client.ObjectKeyFromObject(foreign), foreign)
	assert.False(t, k8serrors.IsNotFound(err))
}

func TestApplyMakesNoServiceWithoutAListener(t *testing.T) {
	api := start(t)
	gw := newGateway("team", "empty")
	got := apply(t, api, []gwv1.Gateway{gw}, nil)
	assert.Empty(t, services(t, api))
	assert.Equal(t, string(gwv1.GatewayReasonAddressNotAssigned), programmed(t, got[types.NamespacedName{Namespace: "team", Name: "empty"}]).Reason)
}

func TestApplyNamesServicesOfLongAndAmbiguousNames(t *testing.T) {
	api := start(t)
	long := strings.Repeat("a", 60)
	gws := []gwv1.Gateway{
		newGateway("a-b", "c"),
		newGateway("a", "b-c"),
		newGateway("team", long+".one"),
		newGateway("team", long+".two"),
	}
	var listeners []ir.Listener
	for i, g := range gws {
		listeners = append(listeners, listener(g, 80, 10000+int32(i)))
	}
	apply(t, api, gws, listeners)
	apply(t, api, gws, listeners)

	seen := map[string]bool{}
	for i, g := range gws {
		s := service(t, api, g)
		assert.Empty(t, validation.IsDNS1035Label(s.Name), s.Name)
		assert.Empty(t, validation.IsValidLabelValue(s.Labels[gatewayapi.ManagedByLabel]))
		assert.Equal(t, map[int32]int32{80: 10000 + int32(i)}, ports(s))
		seen[s.Name] = true
	}
	assert.Len(t, seen, len(gws))
}
