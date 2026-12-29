package signal

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	leasev1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/rest"
)

func registration() Registration {
	return Registration{
		Namespace: "edge", Name: "public", UID: "original-service", Lease: "kubevip-public",
		IP: "192.0.2.2", Nodes: []string{"gw1", "gw2", "gw3"},
		Addresses: []string{"100.90.0.6", "100.90.0.10", "100.90.0.14"},
	}
}

func validLease() *leasev1.Lease {
	reg := registration()
	return &leasev1.Lease{
		ObjectMeta: metav1.ObjectMeta{Name: reg.Lease, Namespace: reg.Namespace, UID: "original-lease", ResourceVersion: "1"},
		Spec: leasev1.LeaseSpec{
			HolderIdentity: new(reg.Nodes[0]), LeaseDurationSeconds: new(int32(15)),
			LeaseTransitions: new(int32(0)), RenewTime: new(metav1.NewMicroTime(time.Unix(100, 0))),
		},
	}
}

func validObjects() (*corev1.ServiceList, *corev1.Endpoints, *discoveryv1.EndpointSliceList) {
	r := registration()
	meta := metav1.ObjectMeta{Name: r.Name, Namespace: r.Namespace, UID: types.UID(r.UID)}
	svc := corev1.Service{
		ObjectMeta: meta,
		Spec: corev1.ServiceSpec{
			Type: corev1.ServiceTypeLoadBalancer, ExternalTrafficPolicy: corev1.ServiceExternalTrafficPolicyLocal,
			LoadBalancerIP: r.IP, Selector: map[string]string{"app": "ingress"},
			Ports: []corev1.ServicePort{
				{Name: "http", Protocol: corev1.ProtocolTCP, Port: 80, TargetPort: intstr.FromInt32(80)},
				{Name: "https", Protocol: corev1.ProtocolTCP, Port: 443, TargetPort: intstr.FromString("websecure")},
			},
		},
		Status: corev1.ServiceStatus{LoadBalancer: corev1.LoadBalancerStatus{Ingress: []corev1.LoadBalancerIngress{{IP: r.IP}}}},
	}
	ep := &corev1.Endpoints{
		ObjectMeta: metav1.ObjectMeta{Name: r.Name, Namespace: r.Namespace},
		Subsets: []corev1.EndpointSubset{{
			Addresses:         []corev1.EndpointAddress{{NodeName: new(r.Nodes[0]), IP: r.Addresses[0]}},
			NotReadyAddresses: []corev1.EndpointAddress{{NodeName: new(r.Nodes[1]), IP: r.Addresses[1]}},
			Ports:             []corev1.EndpointPort{{Name: "https", Protocol: corev1.ProtocolTCP, Port: 443}, {Name: "http", Protocol: corev1.ProtocolTCP, Port: 80}},
		}},
	}
	sl := discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Name: "public-1", Namespace: r.Namespace,
			Labels:          map[string]string{discoveryv1.LabelServiceName: r.Name},
			OwnerReferences: []metav1.OwnerReference{{APIVersion: "v1", Kind: "Service", Name: r.Name, UID: types.UID(r.UID), Controller: new(true)}},
		},
		AddressType: discoveryv1.AddressTypeIPv4,
		Ports: []discoveryv1.EndpointPort{
			{Name: new("http"), Protocol: new(corev1.ProtocolTCP), Port: new(int32(80))},
			{Name: new("https"), Protocol: new(corev1.ProtocolTCP), Port: new(int32(443))},
		},
		Endpoints: []discoveryv1.Endpoint{
			{NodeName: new(r.Nodes[1]), Addresses: []string{r.Addresses[1]}, Conditions: discoveryv1.EndpointConditions{Ready: new(false), Serving: new(false), Terminating: new(false)}},
			{NodeName: new(r.Nodes[0]), Addresses: []string{r.Addresses[0]}, Conditions: discoveryv1.EndpointConditions{Ready: new(true), Serving: new(true), Terminating: new(false)}},
		},
	}
	return &corev1.ServiceList{Items: []corev1.Service{svc}}, ep, &discoveryv1.EndpointSliceList{Items: []discoveryv1.EndpointSlice{sl}}
}

func TestRegistration(t *testing.T) {
	if err := registration().validate(); err != nil {
		t.Fatal(err)
	}
	for _, mutate := range []func(*Registration){
		func(r *Registration) { r.UID = "" },
		func(r *Registration) { r.Name = "a/b" },
		func(r *Registration) { r.Lease = "kubevip-other" },
		func(r *Registration) { r.IP = "::1" },
		func(r *Registration) { r.Nodes = nil },
		func(r *Registration) { r.Nodes[1] = r.Nodes[0] },
		func(r *Registration) { r.Addresses[1] = r.IP },
		func(r *Registration) { r.Addresses[1] = r.Addresses[0] },
		func(r *Registration) { r.Addresses[1] = "0.0.0.0" },
	} {
		reg := registration()
		mutate(&reg)
		if reg.validate() == nil {
			t.Errorf("accepted malformed registration %+v", reg)
		}
	}
}

func TestPinnedService(t *testing.T) {
	reg := registration()
	valid, _, _ := validObjects()
	if _, err := reg.ports(valid); err != nil {
		t.Fatal(err)
	}
	for test, mutate := range map[string]func(*corev1.Service){
		"wrong namespace":        func(s *corev1.Service) { s.Namespace = "private" },
		"replaced":               func(s *corev1.Service) { s.UID = "replacement" },
		"deleting":               func(s *corev1.Service) { s.DeletionTimestamp = new(metav1.Now()) },
		"cluster policy":         func(s *corev1.Service) { s.Spec.ExternalTrafficPolicy = corev1.ServiceExternalTrafficPolicyCluster },
		"wrong class":            func(s *corev1.Service) { s.Spec.LoadBalancerClass = new("other") },
		"other address":          func(s *corev1.Service) { s.Spec.LoadBalancerIP = "192.0.2.3" },
		"hidden alias":           func(s *corev1.Service) { s.Spec.ExternalIPs = []string{"192.0.2.3"} },
		"other status":           func(s *corev1.Service) { s.Status.LoadBalancer.Ingress = nil },
		"other kube-vip address": func(s *corev1.Service) { s.Annotations = map[string]string{kubeVIPAddresses: "192.0.2.3"} },
		"non-ready exposure":     func(s *corev1.Service) { s.Spec.PublishNotReadyAddresses = true },
		"unexpected target":      func(s *corev1.Service) { s.Spec.Ports[0].TargetPort = intstr.FromInt32(8080) },
		"duplicate port": func(s *corev1.Service) {
			s.Spec.Ports[0].Port = 443
			s.Spec.Ports[0].TargetPort = intstr.FromInt32(443)
		},
		"udp":         func(s *corev1.Service) { s.Spec.Ports[0].Protocol = corev1.ProtocolUDP },
		"no selector": func(s *corev1.Service) { s.Spec.Selector = nil },
	} {
		t.Run(test, func(t *testing.T) {
			list := valid.DeepCopy()
			mutate(&list.Items[0])
			if _, err := reg.ports(list); err == nil {
				t.Fatal("unexpected Service accepted")
			}
		})
	}
	for i, other := range []corev1.Service{
		{Spec: corev1.ServiceSpec{ExternalIPs: []string{reg.IP}}},
		{Spec: corev1.ServiceSpec{ClusterIPs: []string{reg.IP}}},
		{Spec: corev1.ServiceSpec{LoadBalancerIP: reg.IP, LoadBalancerClass: new("private")}},
		{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{kubeVIPAddresses: "192.0.2.1, " + reg.IP}}},
		{Status: valid.Items[0].Status},
	} {
		list := valid.DeepCopy()
		list.Items = append(list.Items, other)
		if _, err := reg.ports(list); err == nil {
			t.Errorf("competing Service %d accepted", i)
		}
	}
	valid.Continue = "more"
	if _, err := reg.ports(valid); err == nil {
		t.Fatal("truncated Service list accepted")
	}
}

func TestEndpointAgreement(t *testing.T) {
	reg := registration()
	svcs, valid, original := validObjects()
	ports, err := reg.ports(svcs)
	if err != nil {
		t.Fatal(err)
	}
	if err = reg.checkEndpoints(valid, original, ports, 0); err != nil {
		t.Fatal(err)
	}
	if err = reg.checkEndpoints(valid, original, ports, 1); err == nil {
		t.Fatal("non-local endpoint admitted")
	}
	for test, mutate := range map[string]func(*corev1.Endpoints, *discoveryv1.EndpointSliceList){
		"wrong owner": func(_ *corev1.Endpoints, l *discoveryv1.EndpointSliceList) { l.Items[0].OwnerReferences[0].UID = "new" },
		"no controller": func(_ *corev1.Endpoints, l *discoveryv1.EndpointSliceList) {
			l.Items[0].OwnerReferences[0].Controller = nil
		},
		"missing node": func(_ *corev1.Endpoints, l *discoveryv1.EndpointSliceList) { l.Items[0].Endpoints[1].NodeName = nil },
		"wrong address": func(_ *corev1.Endpoints, l *discoveryv1.EndpointSliceList) {
			l.Items[0].Endpoints[1].Addresses = []string{"10.0.10.10"}
		},
		"not serving": func(_ *corev1.Endpoints, l *discoveryv1.EndpointSliceList) {
			l.Items[0].Endpoints[1].Conditions.Serving = nil
		},
		"terminating": func(_ *corev1.Endpoints, l *discoveryv1.EndpointSliceList) {
			l.Items[0].Endpoints[1].Conditions.Terminating = new(true)
		},
		"terminating holder": func(e *corev1.Endpoints, l *discoveryv1.EndpointSliceList) {
			e.Subsets[0].Addresses = nil
			l.Items[0].Endpoints[1].Conditions = discoveryv1.EndpointConditions{Ready: new(false), Serving: new(true), Terminating: new(true)}
		},
		"terminating elsewhere": func(e *corev1.Endpoints, l *discoveryv1.EndpointSliceList) {
			e.Subsets[0].NotReadyAddresses = nil
			l.Items[0].Endpoints[0].Conditions.Terminating = new(true)
			l.Items[0].Endpoints[0].Addresses = []string{"10.0.10.10"}
		},
		"port disagreement": func(_ *corev1.Endpoints, l *discoveryv1.EndpointSliceList) {
			l.Items[0].Ports[1].Port = new(int32(8443))
		},
		"unknown protocol":     func(_ *corev1.Endpoints, l *discoveryv1.EndpointSliceList) { l.Items[0].Ports[0].Protocol = nil },
		"second slice":         func(_ *corev1.Endpoints, l *discoveryv1.EndpointSliceList) { l.Items = append(l.Items, l.Items[0]) },
		"truncated slice list": func(_ *corev1.Endpoints, l *discoveryv1.EndpointSliceList) { l.Continue = "more" },
		"legacy-only ready": func(e *corev1.Endpoints, _ *discoveryv1.EndpointSliceList) {
			s := &e.Subsets[0]
			s.Addresses = append(s.Addresses, s.NotReadyAddresses...)
			s.NotReadyAddresses = nil
		},
		"missing legacy": func(e *corev1.Endpoints, _ *discoveryv1.EndpointSliceList) { e.Subsets = nil },
		"incomplete legacy": func(e *corev1.Endpoints, _ *discoveryv1.EndpointSliceList) {
			e.Annotations = map[string]string{corev1.EndpointsOverCapacity: "truncated"}
		},
		"legacy ready duplicate": func(e *corev1.Endpoints, _ *discoveryv1.EndpointSliceList) {
			e.Subsets[0].Addresses = append(e.Subsets[0].Addresses, e.Subsets[0].Addresses[0])
		},
		"legacy ports": func(e *corev1.Endpoints, _ *discoveryv1.EndpointSliceList) {
			e.Subsets[0].Ports[0].Protocol = corev1.ProtocolUDP
		},
	} {
		t.Run(test, func(t *testing.T) {
			ep, l := valid.DeepCopy(), original.DeepCopy()
			mutate(ep, l)
			if reg.checkEndpoints(ep, l, ports, 0) == nil {
				t.Fatal("inconsistent endpoints accepted")
			}
		})
	}
}

// Kubernetes evicts the pod of a dead host, but cannot remove it before the
// host returns. Its replacement has the same fixed address.
func TestDeadHostKeepsTheOtherListener(t *testing.T) {
	reg := registration()
	svcs, ep, l := validObjects()
	ports, err := reg.ports(svcs)
	if err != nil {
		t.Fatal(err)
	}
	dead := &l.Items[0].Endpoints[0]
	replacement := *dead.DeepCopy()
	dead.Conditions.Terminating = new(true)
	legacy := ep.Subsets[0].NotReadyAddresses
	ep.Subsets[0].NotReadyAddresses = nil
	if err = reg.checkEndpoints(ep, l, ports, 0); err != nil {
		t.Fatal(err)
	}
	if reg.checkEndpoints(ep, l, ports, 1) == nil {
		t.Fatal("dead listener admitted")
	}
	l.Items[0].Endpoints = append(l.Items[0].Endpoints, replacement)
	ep.Subsets[0].NotReadyAddresses = legacy
	if err = reg.checkEndpoints(ep, l, ports, 0); err != nil {
		t.Fatal(err)
	}
}

func TestRenewalFreshness(t *testing.T) {
	r := &Reader{reg: registration()}
	l := validLease()
	at := func(second int, want bool) {
		t.Helper()
		start := time.Duration(second) * time.Second
		_, err := r.record(l, start)
		if err != nil || (start < r.last.until) != want {
			t.Fatalf("at %d wanted fresh=%v got until=%v err=%v", second, want, r.last.until, err)
		}
	}
	at(1, false)
	at(3, false)
	l.Spec.RenewTime = new(metav1.NewMicroTime(time.Unix(102, 0)))
	at(5, true)
	l.ResourceVersion = "metadata-only"
	at(14, true)
	at(15, false)
	// Receipt of a new value after a long pause cannot start a full TTL.
	l.Spec.RenewTime = new(metav1.NewMicroTime(time.Unix(104, 0)))
	at(99, false)
	l.Spec.RenewTime = new(metav1.NewMicroTime(time.Unix(105, 0)))
	at(100, true)
	l.UID = "replaced"
	at(101, false)
	l.Spec.RenewTime = new(metav1.NewMicroTime(time.Unix(106, 0)))
	at(102, true)
	l.Spec.LeaseTransitions = new(int32(1))
	at(103, false)
	l.Spec.RenewTime = new(metav1.NewMicroTime(time.Unix(107, 0)))
	at(104, true)
	l.Spec.HolderIdentity = new("gw2")
	at(105, false)
	for _, mutate := range []func(l *leasev1.Lease){
		func(l *leasev1.Lease) { l.Spec.RenewTime = nil },
		func(l *leasev1.Lease) { l.Spec.LeaseTransitions = nil },
		func(l *leasev1.Lease) { l.Spec.HolderIdentity = new("unregistered") },
		func(l *leasev1.Lease) { l.Spec.LeaseDurationSeconds = new(int32(1)) },
		func(l *leasev1.Lease) { l.UID = "" },
		func(l *leasev1.Lease) { l.DeletionTimestamp = new(metav1.Now()) },
	} {
		bad := validLease()
		mutate(bad)
		if _, err := r.record(bad, 110*time.Second); err == nil {
			t.Fatal("invalid Lease accepted")
		}
	}
}

func TestReadUsesFreshTypedAPIs(t *testing.T) {
	reg := registration()
	svcs, ep, slices := validObjects()
	var renewal atomic.Int64
	var replace atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodGet {
			t.Errorf("unexpected verb %s", req.Method)
		}
		w.Header().Set("Content-Type", "application/json")
		var result any
		switch req.URL.Path {
		case "/api/v1/services":
			result = svcs
		case "/api/v1/namespaces/edge/endpoints/public":
			result = ep
		case "/apis/discovery.k8s.io/v1/namespaces/edge/endpointslices":
			if req.URL.Query().Get("labelSelector") != "kubernetes.io/service-name=public" {
				t.Error("wrong slice selector")
			}
			result = slices
		case "/apis/coordination.k8s.io/v1/namespaces/edge/leases/kubevip-public":
			l := validLease()
			seq := renewal.Add(1)
			if replace.Load() && seq%2 == 0 {
				l.UID = "new-lease"
			}
			l.Spec.RenewTime = new(metav1.NewMicroTime(time.Unix(seq, 0)))
			result = l
		default:
			t.Errorf("unexpected object %s", req.URL)
			http.NotFound(w, req)
			return
		}
		if err := json.NewEncoder(w).Encode(result); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	reader, err := New(&rest.Config{Host: server.URL, QPS: 40, Burst: 40}, reg)
	if err != nil {
		t.Fatal(err)
	}
	reader.now = func() (time.Duration, error) { return time.Second, nil }
	reg.Nodes[0] = "changed"
	e, err := reader.Read(t.Context())
	if err != nil || e != (Election{UID: "original-lease"}) {
		t.Fatalf("election %+v err=%v", e, err)
	}
	replace.Store(true)
	if e, err = reader.Read(t.Context()); err == nil || e != (Election{}) {
		t.Fatalf("admitted replacement mid-read %+v err=%v", e, err)
	}
}
