package network

import (
	"context"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sframework "k8s.io/kubernetes/test/e2e/framework"
	e2enode "k8s.io/kubernetes/test/e2e/framework/node"
	e2epodoutput "k8s.io/kubernetes/test/e2e/framework/pod/output"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/onsi/ginkgo/v2"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/util"
	"github.com/cloudyfolks-io/fabric/test/e2e/framework"
	"github.com/cloudyfolks-io/fabric/test/e2e/framework/docker"
	"github.com/cloudyfolks-io/fabric/test/e2e/framework/kind"
)

const (
	// The ExternalNetwork of the suite, and the port of the container "outside" on it.
	eipExternalNetwork = "external"
	eipOutsidePort     = 80
	eipPodPort         = 8080
	eipForwardedPort   = 8081
)

var _ = framework.Describe("[group:network] elasticip", func() {
	f := framework.NewDefaultFramework("network-eip")

	framework.ConformanceIt("should carry traffic in and out through a 1:1 address and a port forward beside a gateway", func() {
		c := eipClient()
		ns := f.Namespace.Name
		outside, outsideIP := eipOutside(f)

		ginkgo.By("Creating a Network, a Subnet and two pods")
		eipCreate(c, &netv1.Network{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "main"},
			Spec:       netv1.NetworkSpec{CIDRs: []string{"10.210.0.0/16"}},
		})
		subnet := &netv1.Subnet{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "main"},
			Spec:       netv1.SubnetSpec{NetworkRef: netv1.ObjectRef{Name: "main"}, CIDRs: []string{"10.210.1.0/24"}},
		}
		eipCreate(c, subnet)
		eipWaitReady(c, subnet, func() []metav1.Condition { return subnet.Status.Conditions })
		web := eipPod(f, "web", subnet.Status.OVNName)
		home := eipPod(f, "home", subnet.Status.OVNName)

		ginkgo.By("Giving one pod an address of its own")
		direct := eipCreateAddress(c, ns, "direct", netv1.ElasticIPSpec{
			Target: &netv1.WorkloadRef{Kind: netv1.WorkloadPod, Name: web.Name},
		})
		eipAnswer(eipFromContainer(outside), direct, eipPodPort, "hostname")
		seen := eipAnswer(eipFromPod(web), outsideIP, eipOutsidePort, "clientip")
		framework.ExpectEqual(eipSeenAddress(seen), direct)

		ginkgo.By("Forwarding a port of the address that the Network leaves with")
		shared := &netv1.ElasticIP{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "shared"},
			Spec: netv1.ElasticIPSpec{PortForwards: []netv1.PortForward{{
				Protocol: netv1.ProtocolTCP, Port: eipForwardedPort, TargetPort: eipPodPort,
				Target: netv1.WorkloadRef{Kind: netv1.WorkloadPod, Name: home.Name},
			}}},
		}
		shared.Spec.ExternalNetworkRef = &netv1.LocalRef{Name: eipExternalNetwork}
		eipCreate(c, shared)
		eipCreate(c, &netv1.InternetGateway{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "main"},
			Spec:       netv1.InternetGatewaySpec{NetworkRef: netv1.LocalRef{Name: "main"}, ElasticIPRef: netv1.LocalRef{Name: shared.Name}},
		})
		eipWaitReady(c, shared, func() []metav1.Condition { return shared.Status.Conditions })
		address := shared.Status.Addresses[0]
		eipAnswer(eipFromContainer(outside), address, eipForwardedPort, "hostname")
		seen = eipAnswer(eipFromPod(home), outsideIP, eipOutsidePort, "clientip")
		framework.ExpectEqual(eipSeenAddress(seen), address)

		ginkgo.By("Keeping the address of the pod while the other one leaves with the gateway")
		seen = eipAnswer(eipFromPod(web), outsideIP, eipOutsidePort, "clientip")
		framework.ExpectEqual(eipSeenAddress(seen), direct)
	})
})

func eipClient() client.Client {
	ginkgo.GinkgoHelper()

	scheme, err := netapi.NewScheme()
	framework.ExpectNoError(err)
	config, err := k8sframework.LoadConfig()
	framework.ExpectNoError(err)
	c, err := client.New(config, client.Options{Scheme: scheme})
	framework.ExpectNoError(err)
	return c
}

// eipOutside is the container of the suite that stands for the world beyond the cluster.
func eipOutside(f *framework.Framework) (id, address string) {
	ginkgo.GinkgoHelper()

	nodes, err := e2enode.GetReadySchedulableNodes(context.Background(), f.ClientSet)
	framework.ExpectNoError(err)
	cluster, ok := kind.IsKindProvided(nodes.Items[0].Spec.ProviderID)
	if !ok {
		ginkgo.Skip("the test runs on kind")
	}
	name := cluster + "-outside"
	info, err := docker.ContainerInspect(name)
	framework.ExpectNoError(err)
	network := info.NetworkSettings.Networks[cluster+"-provider"]
	framework.ExpectNotNil(network, "network of the container "+name)
	return info.ID, network.IPAddress.String()
}

// eipCreate creates the object and, when the spec ends, deletes it and waits until it is gone.
func eipCreate(c client.Client, obj client.Object) {
	ginkgo.GinkgoHelper()

	framework.ExpectNoError(c.Create(context.Background(), obj))
	ginkgo.DeferCleanup(func() {
		err := c.Delete(context.Background(), obj)
		if !k8serrors.IsNotFound(err) {
			framework.ExpectNoError(err)
		}
		framework.WaitUntil(2*time.Second, 2*time.Minute, func(ctx context.Context) (bool, error) {
			err := c.Get(ctx, client.ObjectKeyFromObject(obj), obj)
			return k8serrors.IsNotFound(err), client.IgnoreNotFound(err)
		}, obj.GetName()+" is gone")
	})
}

func eipWaitReady(c client.Client, obj client.Object, conditions func() []metav1.Condition) {
	ginkgo.GinkgoHelper()

	framework.WaitUntil(2*time.Second, 2*time.Minute, func(ctx context.Context) (bool, error) {
		if err := c.Get(ctx, client.ObjectKeyFromObject(obj), obj); err != nil {
			return false, err
		}
		return meta.IsStatusConditionTrue(conditions(), netv1.ConditionReady), nil
	}, obj.GetName()+" is ready")
}

func eipCreateAddress(c client.Client, namespace, name string, spec netv1.ElasticIPSpec) string {
	ginkgo.GinkgoHelper()

	spec.ExternalNetworkRef = &netv1.LocalRef{Name: eipExternalNetwork}
	eip := &netv1.ElasticIP{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}, Spec: spec}
	eipCreate(c, eip)
	eipWaitReady(c, eip, func() []metav1.Condition { return eip.Status.Conditions })
	return eip.Status.Addresses[0]
}

// eipPod runs an HTTP server on eipPodPort in the OVN subnet. It is deleted when the spec
// ends, before its Subnet.
func eipPod(f *framework.Framework, name, ovnName string) *corev1.Pod {
	ginkgo.GinkgoHelper()

	pod := framework.MakePod(f.Namespace.Name, name, nil,
		map[string]string{util.LogicalSwitchAnnotation: ovnName},
		framework.AgnhostImage, nil, []string{"netexec", "--http-port", strconv.Itoa(eipPodPort)})
	pod = f.PodClient().CreateSync(pod)
	ginkgo.DeferCleanup(func() { f.PodClient().DeleteSync(pod.Name) })
	return pod
}

func eipFromPod(pod *corev1.Pod) func(string) (string, error) {
	return func(command string) (string, error) {
		return e2epodoutput.RunHostCmd(pod.Namespace, pod.Name, command)
	}
}

func eipFromContainer(id string) func(string) (string, error) {
	return func(command string) (string, error) {
		stdout, _, err := docker.Exec(id, nil, "sh", "-c", command)
		return string(stdout), err
	}
}

// eipAnswer waits until the HTTP server at the address answers and returns the answer.
func eipAnswer(from func(string) (string, error), address string, port int, path string) string {
	ginkgo.GinkgoHelper()

	var answer string
	command := "curl -sS --max-time 3 http://" + net.JoinHostPort(address, strconv.Itoa(port)) + "/" + path
	framework.WaitUntil(2*time.Second, 2*time.Minute, func(_ context.Context) (bool, error) {
		out, err := from(command)
		answer = strings.TrimSpace(out)
		return err == nil, nil
	}, "an answer of "+address)
	return answer
}

func eipSeenAddress(answer string) string {
	ginkgo.GinkgoHelper()

	address, err := netip.ParseAddrPort(answer)
	framework.ExpectNoError(err, "answer %q", answer)
	return address.Addr().Unmap().String()
}
