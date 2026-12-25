package network

import (
	"context"
	"strings"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	e2epod "k8s.io/kubernetes/test/e2e/framework/pod"
	"sigs.k8s.io/controller-runtime/pkg/client"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/util"
	"github.com/cloudyfolks-io/fabric/test/e2e/framework"
)

var _ = framework.Describe("[group:network]", func() {
	f := framework.NewDefaultFramework("networkpeering")

	var c client.Client
	var near, far string

	ginkgo.BeforeEach(func(ctx context.Context) {
		scheme, err := netapi.NewScheme()
		framework.ExpectNoError(err)
		c, err = client.New(f.ClientConfig(), client.Options{Scheme: scheme})
		framework.ExpectNoError(err)
		near, far = f.Namespace.Name, f.Namespace.Name+"-far"
		peeringCreate(ctx, c, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: far}})
	})

	framework.ConformanceIt("connects two Networks once both sides name each other", func(ctx context.Context) {
		ginkgo.By("Creating a Network with a pod on each side")
		nearPod := peeringSide(ctx, f, c, near, "10.231.0.0/16")
		farPod := peeringSide(ctx, f, c, far, "10.232.0.0/16")
		ping := "ping -c 1 -W 1 " + farPod.Status.PodIP

		ginkgo.By("Asking for the peering from one side only")
		ask := &netv1.NetworkPeering{
			ObjectMeta: metav1.ObjectMeta{Namespace: near, Name: "p"},
			Spec:       netv1.NetworkPeeringSpec{NetworkRef: netv1.LocalRef{Name: "n"}, PeerRef: netv1.ObjectRef{Namespace: far, Name: "n"}},
		}
		peeringCreate(ctx, c, ask)
		peeringPhase(ctx, c, ask, netv1.PeeringPendingAcceptance)
		gomega.Consistently(func() error {
			_, _, err := framework.ExecShellInPod(ctx, f, near, nearPod.Name, ping)
			return err
		}, 10*time.Second, 2*time.Second).Should(gomega.HaveOccurred(), "a pending peering must give no route")

		ginkgo.By("Accepting it from the other side")
		accept := &netv1.NetworkPeering{
			ObjectMeta: metav1.ObjectMeta{Namespace: far, Name: "p"},
			Spec:       netv1.NetworkPeeringSpec{NetworkRef: netv1.LocalRef{Name: "n"}, PeerRef: netv1.ObjectRef{Namespace: near, Name: "n"}},
		}
		peeringCreate(ctx, c, accept)
		peeringPhase(ctx, c, ask, netv1.PeeringActive)
		gomega.Eventually(func() error {
			_, _, err := framework.ExecShellInPod(ctx, f, near, nearPod.Name, ping)
			return err
		}, 2*time.Minute, 2*time.Second).Should(gomega.Succeed())

		ginkgo.By("Deleting one side")
		framework.ExpectNoError(c.Delete(ctx, accept))
		gomega.Eventually(func() error {
			_, _, err := framework.ExecShellInPod(ctx, f, near, nearPod.Name, ping)
			return err
		}, 2*time.Minute, 2*time.Second).Should(gomega.HaveOccurred())
	})
})

// peeringCreate creates obj and deletes it when the spec ends.
func peeringCreate(ctx context.Context, c client.Client, obj client.Object) {
	ginkgo.GinkgoHelper()
	framework.ExpectNoError(c.Create(ctx, obj))
	ginkgo.DeferCleanup(func(ctx context.Context) {
		framework.ExpectNoError(client.IgnoreNotFound(c.Delete(ctx, obj)))
		gomega.Eventually(func() error {
			return c.Get(ctx, client.ObjectKeyFromObject(obj), obj)
		}, 2*time.Minute, time.Second).ShouldNot(gomega.Succeed())
	})
}

// peeringSide creates the Network n with one Subnet in the namespace and returns a pod of it.
func peeringSide(ctx context.Context, f *framework.Framework, c client.Client, namespace, cidr string) *corev1.Pod {
	ginkgo.GinkgoHelper()
	peeringCreate(ctx, c, &netv1.Network{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "n"},
		Spec:       netv1.NetworkSpec{CIDRs: []string{cidr}},
	})
	subnet := &netv1.Subnet{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "s"},
		Spec:       netv1.SubnetSpec{NetworkRef: netv1.ObjectRef{Name: "n"}, CIDRs: []string{strings.Replace(cidr, "/16", "/24", 1)}},
	}
	peeringCreate(ctx, c, subnet)
	gomega.Eventually(func(g gomega.Gomega) {
		g.Expect(c.Get(ctx, client.ObjectKeyFromObject(subnet), subnet)).To(gomega.Succeed())
		g.Expect(subnet.Status.OVNName).NotTo(gomega.BeEmpty())
	}, 2*time.Minute, time.Second).Should(gomega.Succeed())

	pod := framework.MakePod(namespace, "pod", nil, map[string]string{util.LogicalSwitchAnnotation: subnet.Status.OVNName}, framework.AgnhostImage, nil, []string{"pause"})
	// The pod is gone before its Subnet: cleanups run in the reverse order.
	peeringCreate(ctx, c, pod)
	framework.ExpectNoError(e2epod.WaitForPodNameRunningInNamespace(ctx, f.ClientSet, pod.Name, namespace))
	framework.ExpectNoError(c.Get(ctx, client.ObjectKeyFromObject(pod), pod))
	return pod
}

func peeringPhase(ctx context.Context, c client.Client, p *netv1.NetworkPeering, phase string) {
	ginkgo.GinkgoHelper()
	gomega.Eventually(func(g gomega.Gomega) {
		g.Expect(c.Get(ctx, client.ObjectKeyFromObject(p), p)).To(gomega.Succeed())
		g.Expect(p.Status.Phase).To(gomega.Equal(phase))
	}, 2*time.Minute, time.Second).Should(gomega.Succeed())
}
