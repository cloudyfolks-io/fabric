package gateway

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientscheme "k8s.io/client-go/kubernetes/scheme"
	k8sframework "k8s.io/kubernetes/test/e2e/framework"
	e2epodoutput "k8s.io/kubernetes/test/e2e/framework/pod/output"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gwv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/onsi/ginkgo/v2"

	gatewayv1 "github.com/cloudyfolks-io/fabric/pkg/apis/gateway/v1"
	gatewayapi "github.com/cloudyfolks-io/fabric/pkg/gateway"
	"github.com/cloudyfolks-io/fabric/test/e2e/framework"
)

// The specs need a cluster that runs the gateway.
var _ = framework.Describe("[group:gateway] route policy", func() {
	f := framework.NewDefaultFramework("gateway-policy")

	framework.ConformanceIt("should apply RoutePolicy and BackendTLSPolicy to the routes of a Gateway", func() {
		c := policyClient()
		ns := f.Namespace.Name

		ginkgo.By("Running a backend that serves HTTP and HTTPS, and two clients")
		ca, cert, key := policyCertificates("backend.test")
		policyCreate(c, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "backend"},
			Data:       map[string][]byte{"tls.crt": cert, "tls.key": key},
		})
		policyCreate(c, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "backend-ca"}, Data: map[string]string{"ca.crt": string(ca)}})
		policyBackend(f, "plain", []string{"netexec", "--http-port", "8080"}, "")
		policyBackend(f, "tls", []string{"netexec", "--http-port", "8443", "--tls-cert-file", "/tls/tls.crt", "--tls-private-key-file", "/tls/tls.key"}, "backend")
		for name, port := range map[string]int32{"plain": 8080, "tls": 8443} {
			policyCreate(c, &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
				Spec:       corev1.ServiceSpec{Selector: map[string]string{"app": name}, Ports: []corev1.ServicePort{{Port: port}}},
			})
		}
		one := f.PodClient().CreateSync(framework.MakePod(ns, "one", nil, nil, framework.AgnhostImage, nil, []string{"pause"}))
		two := f.PodClient().CreateSync(framework.MakePod(ns, "two", nil, nil, framework.AgnhostImage, nil, []string{"pause"}))

		ginkgo.By("Creating a Gateway with routes and their policies")
		class := &gwv1.GatewayClass{ObjectMeta: metav1.ObjectMeta{Name: ns}, Spec: gwv1.GatewayClassSpec{ControllerName: gatewayapi.ControllerName}}
		policyCreate(c, class)
		ginkgo.DeferCleanup(func() { framework.ExpectNoError(client.IgnoreNotFound(c.Delete(context.Background(), class))) })
		policyCreate(c, &gwv1.Gateway{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "gw"},
			Spec: gwv1.GatewaySpec{
				GatewayClassName: gwv1.ObjectName(ns),
				Listeners:        []gwv1.Listener{{Name: "http", Port: 80, Protocol: gwv1.HTTPProtocolType}},
			},
		})
		for name, backend := range map[string]struct {
			service string
			port    gwv1.PortNumber
		}{"limited": {"plain", 8080}, "guarded": {"plain", 8080}, "secure": {"tls", 8443}} {
			policyCreate(c, &gwv1.HTTPRoute{
				ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
				Spec: gwv1.HTTPRouteSpec{
					CommonRouteSpec: gwv1.CommonRouteSpec{ParentRefs: []gwv1.ParentReference{{Name: "gw"}}},
					Hostnames:       []gwv1.Hostname{gwv1.Hostname(name + ".test")},
					Rules: []gwv1.HTTPRouteRule{{BackendRefs: []gwv1.HTTPBackendRef{{BackendRef: gwv1.BackendRef{
						BackendObjectReference: gwv1.BackendObjectReference{Name: gwv1.ObjectName(backend.service), Port: &backend.port},
					}}}}},
				},
			})
		}
		policyCreate(c, policyOf(ns, "limited", gatewayv1.RoutePolicySpec{RateLimit: &gatewayv1.RateLimit{RequestsPerSecond: 1, Burst: 3}}))
		policyCreate(c, policyOf(ns, "guarded", gatewayv1.RoutePolicySpec{
			AllowedSourceCIDRs: []string{one.Status.PodIP + "/32"},
			DeniedPathRegexes:  []string{"^/(?i:admin)"},
		}))
		policyCreate(c, &gwv1.BackendTLSPolicy{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "tls"},
			Spec: gwv1.BackendTLSPolicySpec{
				TargetRefs: []gwv1.LocalPolicyTargetReferenceWithSectionName{{
					LocalPolicyTargetReference: gwv1.LocalPolicyTargetReference{Kind: "Service", Name: "tls"},
				}},
				Validation: gwv1.BackendTLSPolicyValidation{
					Hostname:          "backend.test",
					CACertificateRefs: []gwv1.LocalObjectReference{{Kind: "ConfigMap", Name: "backend-ca"}},
				},
			},
		})

		address := policyGatewayAddress(c, ns, "gw")
		// statuses asks for the path n times in a row and returns the status codes.
		statuses := func(pod *corev1.Pod, host, path string, n int) []string {
			ginkgo.GinkgoHelper()
			curl := "curl -sS --path-as-is --max-time 5 -o /dev/null -w '%{http_code} ' -H 'Host: " + host +
				"' 'http://" + net.JoinHostPort(address, "80") + path + "'"
			out, err := e2epodoutput.RunHostCmd(ns, pod.Name, "for i in $(seq "+strconv.Itoa(n)+"); do "+curl+"; done; true")
			framework.ExpectNoError(err)
			return strings.Fields(out)
		}
		status := func(pod *corev1.Pod, host, path string) int {
			ginkgo.GinkgoHelper()
			code, err := strconv.Atoi(statuses(pod, host, path, 1)[0])
			framework.ExpectNoError(err)
			return code
		}
		answers := func(pod *corev1.Pod, host, path string, want int) {
			ginkgo.GinkgoHelper()
			framework.WaitUntil(2*time.Second, 2*time.Minute, func(context.Context) (bool, error) {
				return status(pod, host, path) == want, nil
			}, host+path+" answers "+strconv.Itoa(want))
		}

		ginkgo.By("Verifying the certificate of a backend")
		answers(one, "secure.test", "/hostname", 200)

		ginkgo.By("Refusing sources and paths")
		answers(one, "guarded.test", "/hostname", 200)
		answers(two, "guarded.test", "/hostname", 403)
		answers(one, "guarded.test", "/admin", 403)
		answers(one, "guarded.test", "/ADMIN/x", 403)

		ginkgo.By("Limiting each source by itself")
		for _, pod := range []*corev1.Pod{one, two} {
			answers(pod, "limited.test", "/hostname", 200)
			// Each Envoy counts by itself, so the burst is more than all of them take.
			framework.ExpectContainElement(statuses(pod, "limited.test", "/hostname", 30), "429")
		}
		time.Sleep(5 * time.Second)
		framework.ExpectEqual(status(one, "limited.test", "/hostname"), 200)

		ginkgo.By("Answering 500 for a route whose policy cannot be applied")
		policyCreate(c, policyOf(ns, "secure", gatewayv1.RoutePolicySpec{DeniedPathRegexes: []string{"("}}))
		answers(one, "secure.test", "/hostname", 500)
	})
})

func policyClient() client.Client {
	ginkgo.GinkgoHelper()

	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{clientscheme.AddToScheme, gwv1.Install, gatewayv1.AddToScheme} {
		framework.ExpectNoError(add(scheme))
	}
	config, err := k8sframework.LoadConfig()
	framework.ExpectNoError(err)
	c, err := client.New(config, client.Options{Scheme: scheme})
	framework.ExpectNoError(err)
	return c
}

func policyCreate(c client.Client, object client.Object) {
	ginkgo.GinkgoHelper()

	framework.ExpectNoError(c.Create(context.Background(), object), "creating %T %s", object, object.GetName())
}

func policyOf(namespace, route string, spec gatewayv1.RoutePolicySpec) *gatewayv1.RoutePolicy {
	spec.TargetRefs = []gwv1.LocalPolicyTargetReferenceWithSectionName{{
		LocalPolicyTargetReference: gwv1.LocalPolicyTargetReference{Group: gwv1.GroupName, Kind: "HTTPRoute", Name: gwv1.ObjectName(route)},
	}}
	return &gatewayv1.RoutePolicy{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: route}, Spec: spec}
}

// policyBackend runs agnhost with the label app=name, with the TLS Secret mounted at /tls.
func policyBackend(f *framework.Framework, name string, args []string, secret string) {
	ginkgo.GinkgoHelper()

	pod := framework.MakePod(f.Namespace.Name, name, map[string]string{"app": name}, nil, framework.AgnhostImage, nil, args)
	if secret != "" {
		pod.Spec.Volumes = []corev1.Volume{{Name: "tls", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: secret}}}}
		pod.Spec.Containers[0].VolumeMounts = []corev1.VolumeMount{{Name: "tls", MountPath: "/tls", ReadOnly: true}}
	}
	f.PodClient().CreateSync(pod)
}

// policyGatewayAddress is the cluster IP of the Service of the Gateway, which every pod reaches.
func policyGatewayAddress(c client.Client, namespace, name string) string {
	ginkgo.GinkgoHelper()

	var address string
	framework.WaitUntil(2*time.Second, 2*time.Minute, func(ctx context.Context) (bool, error) {
		services := &corev1.ServiceList{}
		if err := c.List(ctx, services, client.InNamespace(gatewayapi.Namespace),
			client.MatchingLabels{gatewayapi.ManagedByLabel: namespace + "." + name}); err != nil {
			return false, err
		}
		if len(services.Items) == 0 {
			return false, nil
		}
		address = services.Items[0].Spec.ClusterIP
		return address != "", nil
	}, "a Service for the Gateway "+namespace+"/"+name)
	return address
}

func policyCertificates(host string) (ca, cert, key []byte) {
	ginkgo.GinkgoHelper()

	sign := func(template, parent *x509.Certificate, public, signer *ecdsa.PrivateKey) []byte {
		der, err := x509.CreateCertificate(rand.Reader, template, parent, &public.PublicKey, signer)
		framework.ExpectNoError(err)
		return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	}
	newKey := func() *ecdsa.PrivateKey {
		k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		framework.ExpectNoError(err)
		return k
	}
	caKey, leafKey := newKey(), newKey()
	caTemplate := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "ca"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	leaf := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: host}, DNSNames: []string{host},
		NotBefore: caTemplate.NotBefore, NotAfter: caTemplate.NotAfter,
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	keyDER, err := x509.MarshalECPrivateKey(leafKey)
	framework.ExpectNoError(err)
	return sign(caTemplate, caTemplate, caKey, caKey), sign(leaf, caTemplate, leafKey, caKey),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
}
