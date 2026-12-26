package network

import (
	"context"
	"net"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/util"
	"github.com/cloudyfolks-io/fabric/test/e2e/framework"
)

const isolatedPort = "8080"

// isolatedAnswers says whether the pod opens a TCP connection to the address and gets an answer.
func isolatedAnswers(f *framework.Framework, namespace, from, ip string) bool {
	cmd := "/agnhost connect --timeout=3s " + net.JoinHostPort(ip, isolatedPort)
	_, _, err := framework.ExecShellInPod(context.Background(), f, namespace, from, cmd)
	return err == nil
}

var _ = framework.Describe("[group:network] isolated subnet", func() {
	f := framework.NewDefaultFramework("isolated-subnet")

	framework.ConformanceIt("should pass only the connections of its exceptions", func() {
		ctx := context.Background()
		namespace := f.Namespace.Name
		scheme, err := netapi.NewScheme()
		framework.ExpectNoError(err)
		c, err := client.New(f.ClientConfig(), client.Options{Scheme: scheme})
		framework.ExpectNoError(err)
		create := func(obj client.Object) {
			framework.ExpectNoError(c.Create(ctx, obj))
			ginkgo.DeferCleanup(func(ctx context.Context) {
				framework.ExpectNoError(client.IgnoreNotFound(c.Delete(ctx, obj)))
			})
		}
		subnet := func(name, cidr string) *netv1.Subnet {
			return &netv1.Subnet{
				ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
				Spec:       netv1.SubnetSpec{NetworkRef: netv1.ObjectRef{Name: "net"}, CIDRs: []string{cidr}},
			}
		}

		ginkgo.By("Creating a network with an isolated subnet, a from, a to and a plain subnet")
		create(&netv1.Network{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "net"},
			Spec:       netv1.NetworkSpec{CIDRs: []string{"10.210.0.0/16"}},
		})
		isolated := subnet("isolated", "10.210.1.0/24")
		isolated.Spec.Isolated = true
		isolated.Spec.IsolationExceptions = &netv1.IsolationExceptions{
			From: []string{"10.210.2.0/24"},
			To:   []string{"10.210.3.0/24"},
		}
		create(isolated)
		create(subnet("from", "10.210.2.0/24"))
		create(subnet("to", "10.210.3.0/24"))
		create(subnet("plain", "10.210.4.0/24"))

		pods := f.PodClient()
		ips := map[string]string{}
		for name, sub := range map[string]string{"a": "isolated", "b": "isolated", "from": "from", "to": "to", "plain": "plain"} {
			annotations := map[string]string{util.LogicalSwitchAnnotation: namespace + "/" + sub}
			pod := framework.MakePod(namespace, name, nil, annotations, framework.AgnhostImage, nil, []string{"netexec", "--http-port", isolatedPort})
			ginkgo.DeferCleanup(func() { pods.DeleteSync(pod.Name) })
			ips[name] = pods.CreateSync(pod).Status.PodIP
		}
		answers := func(from, to string) bool { return isolatedAnswers(f, namespace, from, ips[to]) }
		reaches := func(from, to string) {
			gomega.Eventually(func() bool { return answers(from, to) }, time.Minute, 2*time.Second).Should(gomega.BeTrue(), "%s does not reach %s", from, to)
		}
		refused := func(from, to string) {
			gomega.Expect(answers(from, to)).To(gomega.BeFalse(), "%s reaches %s", from, to)
		}

		ginkgo.By("Passing the exceptions and their replies")
		reaches("from", "a")
		reaches("a", "to")
		// The network itself works, so a refusal below is the isolation.
		reaches("plain", "from")

		ginkgo.By("Refusing everything else")
		refused("a", "b")
		refused("b", "a")
		refused("a", "plain")
		refused("plain", "a")
		refused("a", "from")
		refused("to", "a")

		ginkgo.By("Opening the subnet when it is no longer isolated")
		current := &netv1.Subnet{}
		framework.ExpectNoError(c.Get(ctx, client.ObjectKeyFromObject(isolated), current))
		before := current.DeepCopy()
		current.Spec.Isolated, current.Spec.IsolationExceptions = false, nil
		framework.ExpectNoError(c.Patch(ctx, current, client.MergeFrom(before)))
		reaches("a", "b")
		reaches("plain", "a")
	})
})
