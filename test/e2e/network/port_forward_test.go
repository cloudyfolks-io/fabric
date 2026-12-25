package network

import (
	"context"
	"fmt"
	"net/netip"
	"os/exec"
	"strings"
	"time"

	dockernetwork "github.com/moby/moby/api/types/network"
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	e2enode "k8s.io/kubernetes/test/e2e/framework/node"
	"sigs.k8s.io/controller-runtime/pkg/client"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/util"
	"github.com/cloudyfolks-io/fabric/test/e2e/framework"
	"github.com/cloudyfolks-io/fabric/test/e2e/framework/docker"
	"github.com/cloudyfolks-io/fabric/test/e2e/framework/kind"
)

var _ = framework.SerialDescribe("[group:port-forward]", func() {
	f := framework.NewDefaultFramework("port-forward")

	framework.ConformanceIt("forwards ports of an elastic IP to pods", func() {
		ctx := context.Background()
		c := portForwardClient(f)
		ns := f.Namespace.Name
		suffix := framework.RandomSuffix()
		outside := portForwardOutside(ctx, f, c, suffix)

		portForwardCreate(ctx, c, &netv1.Network{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "net"},
			Spec:       netv1.NetworkSpec{CIDRs: []string{"10.231.0.0/16"}},
		})
		for name, cidr := range map[string]string{"a": "10.231.1.0/24", "b": "10.231.2.0/24"} {
			portForwardCreate(ctx, c, &netv1.Subnet{
				ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
				Spec:       netv1.SubnetSpec{NetworkRef: netv1.ObjectRef{Name: "net"}, CIDRs: []string{cidr}},
			})
		}

		pod := func(name, subnet string) {
			annotations := map[string]string{util.LogicalSwitchAnnotation: ns + "/" + subnet}
			f.PodClient().CreateSync(framework.MakePod(ns, name, nil, annotations, framework.AgnhostImage,
				nil, []string{"netexec", "--http-port=8080"}))
			// Before the Subnet, which waits for its addresses.
			ginkgo.DeferCleanup(func() { f.PodClient().DeleteSync(name) })
		}
		pod("first", "a")
		pod("second", "a")
		pod("same-subnet", "a")
		pod("other-subnet", "b")

		forward := func(port int32, target string) netv1.PortForward {
			return netv1.PortForward{
				Protocol: netv1.ProtocolTCP, Port: port, TargetPort: 8080,
				Target: netv1.WorkloadRef{Kind: "Pod", Name: target},
			}
		}
		eip := &netv1.ElasticIP{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "public"},
			Spec: netv1.ElasticIPSpec{
				ExternalNetworkRef: &netv1.LocalRef{Name: outside.externalNetwork},
				PortForwards:       []netv1.PortForward{forward(80, "first"), forward(81, "second")},
			},
		}
		portForwardCreate(ctx, c, eip)
		portForwardReady(ctx, c, eip, func() []metav1.Condition { return eip.Status.Conditions })
		gomega.Expect(eip.Status.Addresses).NotTo(gomega.BeEmpty())
		address := eip.Status.Addresses[0]

		fromOutside := func(url string) (string, error) {
			stdout, _, err := docker.Exec(outside.container, nil, "curl", "-s", "-m", "3", url)
			return string(stdout), err
		}
		fromPod := func(name, url string) (string, error) {
			stdout, _, err := framework.ExecShellInPod(ctx, f, ns, name, "curl -s -m 3 "+url)
			return stdout, err
		}
		reaches := func(curl func(string) (string, error), path, want string) {
			ginkgo.GinkgoHelper()
			gomega.Eventually(func() (string, error) { return curl("http://" + address + path) }).
				WithTimeout(time.Minute).WithPolling(2 * time.Second).Should(gomega.HavePrefix(want))
		}

		ginkgo.By("forwarding from the outside and keeping the source address")
		reaches(fromOutside, ":80/hostname", "first")
		reaches(fromOutside, ":81/hostname", "second")
		reaches(fromOutside, ":80/clientip", outside.address+":")

		ginkgo.By("forwarding from inside the same Network")
		for _, name := range []string{"same-subnet", "other-subnet"} {
			curl := func(url string) (string, error) { return fromPod(name, url) }
			reaches(curl, ":80/hostname", "first")
			reaches(curl, ":81/hostname", "second")
		}

		ginkgo.By("leaving with the same address through an InternetGateway")
		gateway := &netv1.InternetGateway{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "out"},
			Spec: netv1.InternetGatewaySpec{
				NetworkRef: netv1.LocalRef{Name: "net"}, ElasticIPRef: netv1.LocalRef{Name: eip.Name},
			},
		}
		portForwardCreate(ctx, c, gateway)
		portForwardReady(ctx, c, gateway, func() []metav1.Condition { return gateway.Status.Conditions })
		gomega.Eventually(func() (string, error) { return fromPod("first", "http://"+outside.address+"/clientip") }).
			WithTimeout(time.Minute).WithPolling(2 * time.Second).Should(gomega.HavePrefix(address + ":"))
		reaches(fromOutside, ":80/hostname", "first")

		ginkgo.By("closing the port of a removed forward")
		framework.ExpectNoError(c.Get(ctx, client.ObjectKeyFromObject(eip), eip))
		eip.Spec.PortForwards = []netv1.PortForward{forward(80, "first")}
		framework.ExpectNoError(c.Update(ctx, eip))
		gomega.Eventually(func() error {
			_, err := fromOutside("http://" + address + ":81/hostname")
			return err
		}).WithTimeout(time.Minute).WithPolling(2 * time.Second).Should(gomega.HaveOccurred())
		reaches(fromOutside, ":80/hostname", "first")
	})
})

type portForwardPeer struct {
	externalNetwork, container, address string
}

func portForwardClient(f *framework.Framework) client.Client {
	ginkgo.GinkgoHelper()
	scheme, err := netapi.NewScheme()
	framework.ExpectNoError(err)
	c, err := client.New(f.ClientConfig(), client.Options{Scheme: scheme})
	framework.ExpectNoError(err)
	return c
}

// portForwardCreate creates the object and deletes it, and waits for that, after the spec.
func portForwardCreate(ctx context.Context, c client.Client, obj client.Object) {
	ginkgo.GinkgoHelper()
	framework.ExpectNoError(c.Create(ctx, obj))
	ginkgo.DeferCleanup(func(ctx context.Context) {
		framework.ExpectNoError(client.IgnoreNotFound(c.Delete(ctx, obj)))
		gomega.Eventually(func() bool {
			return k8serrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(obj), obj))
		}).WithTimeout(2 * time.Minute).WithPolling(2 * time.Second).Should(gomega.BeTrue())
	})
}

func portForwardReady(ctx context.Context, c client.Client, obj client.Object, conditions func() []metav1.Condition) {
	ginkgo.GinkgoHelper()
	gomega.Eventually(func() (bool, error) {
		err := c.Get(ctx, client.ObjectKeyFromObject(obj), obj)
		return meta.IsStatusConditionTrue(conditions(), netv1.ConditionReady), err
	}).WithTimeout(2*time.Minute).WithPolling(2*time.Second).Should(gomega.BeTrue(), "%T %s is not ready", obj, obj.GetName())
}

// portForwardOutside wires the kind nodes to a docker network that becomes an
// ExternalNetwork, and starts a container on it that is the outside world.
func portForwardOutside(ctx context.Context, f *framework.Framework, c client.Client, suffix string) portForwardPeer {
	ginkgo.GinkgoHelper()

	nodes, err := e2enode.GetReadySchedulableNodes(ctx, f.ClientSet)
	framework.ExpectNoError(err)
	cluster, ok := kind.IsKindProvided(nodes.Items[0].Spec.ProviderID)
	if !ok {
		ginkgo.Skip("the outside network needs a kind cluster")
	}

	name := "port-forward-" + suffix
	network, err := docker.NetworkCreate(name, false, true)
	framework.ExpectNoError(err)
	ginkgo.DeferCleanup(func() { framework.ExpectNoError(docker.NetworkRemove(network.ID)) })

	kindNodes, err := kind.ListNodes(cluster, "")
	framework.ExpectNoError(err)
	framework.ExpectNoError(kind.NetworkConnect(network.ID, kindNodes))
	ginkgo.DeferCleanup(func() { framework.ExpectNoError(kind.NetworkDisconnect(network.ID, kindNodes)) })

	kindNodes, err = kind.ListNodes(cluster, "")
	framework.ExpectNoError(err)
	links := map[string]string{}
	for _, node := range kindNodes {
		nodeLinks, err := node.ListLinks()
		framework.ExpectNoError(err)
		for _, link := range nodeLinks {
			if link.Address == node.NetworkSettings.Networks[name].MacAddress.String() {
				links[node.Name()] = link.IfName
			}
		}
	}
	framework.ExpectHaveLen(links, len(kindNodes))

	const image = framework.AgnhostImage
	gomega.Eventually(func() error { return exec.Command("docker", "pull", image).Run() }).
		WithTimeout(5 * time.Minute).WithPolling(10 * time.Second).Should(gomega.Succeed())
	container, err := docker.ContainerCreate(name, image, name, []string{"netexec", "--http-port=80"})
	framework.ExpectNoError(err)
	ginkgo.DeferCleanup(func() { framework.ExpectNoError(docker.ContainerRemove(container.ID)) })

	cidr, gateway := portForwardSubnet(network.IPAM.Config)
	provider := &netv1.ProviderNetwork{
		ObjectMeta: metav1.ObjectMeta{Name: "pf-" + suffix},
		Spec:       netv1.ProviderNetworkSpec{DefaultInterface: links[kindNodes[0].Name()]},
	}
	for node, link := range links {
		if link != provider.Spec.DefaultInterface {
			provider.Spec.CustomInterfaces = append(provider.Spec.CustomInterfaces, netv1.CustomInterface{Interface: link, Nodes: []string{node}})
		}
	}
	portForwardCreate(ctx, c, provider)
	portForwardReady(ctx, c, provider, func() []metav1.Condition { return provider.Status.Conditions })

	// Docker gives the containers the first addresses of the range.
	first := cidr.Addr().Next()
	last := first
	for range 63 {
		last = last.Next()
	}
	external := &netv1.ExternalNetwork{
		ObjectMeta: metav1.ObjectMeta{Name: "pf-" + suffix},
		Spec: netv1.ExternalNetworkSpec{
			ProviderNetworkRef: &netv1.LocalRef{Name: provider.Name},
			CIDRs:              []string{cidr.String()},
			Gateways:           []string{gateway},
			ExcludeIPs:         []string{fmt.Sprintf("%s..%s", first, last)},
		},
	}
	portForwardCreate(ctx, c, external)
	portForwardReady(ctx, c, external, func() []metav1.Condition { return external.Status.Conditions })

	address := container.NetworkSettings.Networks[name].IPAddress.String()
	framework.ExpectNotEmpty(strings.TrimSpace(address))
	return portForwardPeer{externalNetwork: external.Name, container: container.ID, address: address}
}

func portForwardSubnet(configs []dockernetwork.IPAMConfig) (netip.Prefix, string) {
	ginkgo.GinkgoHelper()
	for _, config := range configs {
		if config.Subnet.Addr().Is4() {
			return config.Subnet.Masked(), config.Gateway.String()
		}
	}
	framework.Failf("the docker network has no IPv4 range")
	return netip.Prefix{}, ""
}
