package network

import (
	"context"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	k8sframework "k8s.io/kubernetes/test/e2e/framework"
	e2epodoutput "k8s.io/kubernetes/test/e2e/framework/pod/output"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/util"
	"github.com/cloudyfolks-io/fabric/test/e2e/framework"
)

// The specs use the ProviderNetwork and the ExternalNetwork that the suite creates over
// its second docker network.

func externalNetworkSpecClient() client.Client {
	ginkgo.GinkgoHelper()

	config, err := k8sframework.LoadConfig()
	framework.ExpectNoError(err)
	scheme, err := netapi.NewScheme()
	framework.ExpectNoError(err)
	c, err := client.New(config, client.Options{Scheme: scheme})
	framework.ExpectNoError(err)
	return c
}

func externalNetworkSpecWaitReady(c client.Client, name string) *netv1.ExternalNetwork {
	ginkgo.GinkgoHelper()

	en := &netv1.ExternalNetwork{}
	gomega.Eventually(func(g gomega.Gomega) {
		g.Expect(c.Get(context.Background(), types.NamespacedName{Name: name}, en)).To(gomega.Succeed())
		g.Expect(meta.IsStatusConditionTrue(en.Status.Conditions, netv1.ConditionReady)).To(gomega.BeTrue(), "%+v", en.Status)
	}).WithTimeout(2 * time.Minute).WithPolling(2 * time.Second).Should(gomega.Succeed())
	return en
}

func externalNetworkSpecPod(f *framework.Framework, name, ovnName string) *corev1.Pod {
	ginkgo.GinkgoHelper()

	// The physical network is reserved for platform workloads.
	pods := f.PodClientNS(framework.FabricNamespace)
	name += "-" + framework.RandomSuffix()
	ginkgo.DeferCleanup(func() { pods.DeleteSync(name) })
	pod := framework.MakePod(framework.FabricNamespace, name, nil,
		map[string]string{util.LogicalSwitchAnnotation: ovnName},
		framework.AgnhostImage, nil, []string{"pause"})
	return pods.CreateSync(pod)
}

var _ = framework.Describe("[group:network] ExternalNetwork", func() {
	f := framework.NewDefaultFramework("external-network")

	var c client.Client
	ginkgo.BeforeEach(func() {
		c = externalNetworkSpecClient()
	})

	framework.ConformanceIt("should connect pods to the physical network", func() {
		en := externalNetworkSpecWaitReady(c, "external")

		pod := externalNetworkSpecPod(f, "on-external", en.Status.OVNName)
		framework.WaitUntil(2*time.Second, 2*time.Minute, func(_ context.Context) (bool, error) {
			_, err := e2epodoutput.RunHostCmd(pod.Namespace, pod.Name, "ping -c 1 -W 1 "+en.Spec.Gateways[0])
			return err == nil, nil
		}, "an answer of the gateway "+en.Spec.Gateways[0])
	})

	framework.ConformanceIt("should not be deleted while a pod has an address of it", func() {
		ctx := context.Background()
		en := &netv1.ExternalNetwork{
			ObjectMeta: metav1.ObjectMeta{Name: "tagged-" + framework.RandomSuffix()},
			Spec: netv1.ExternalNetworkSpec{
				ProviderNetworkRef: &netv1.LocalRef{Name: "provider"},
				VlanID:             100,
				CIDRs:              []string{"198.51.100.0/24"},
				Gateways:           []string{"198.51.100.1"},
			},
		}
		framework.ExpectNoError(c.Create(ctx, en))
		ginkgo.DeferCleanup(func() {
			framework.ExpectNoError(client.IgnoreNotFound(c.Delete(ctx, en)))
		})
		name := en.Name
		en = externalNetworkSpecWaitReady(c, name)
		pod := externalNetworkSpecPod(f, "on-tagged", en.Status.OVNName)

		ginkgo.By("Deleting the ExternalNetwork of a pod")
		framework.ExpectNoError(c.Delete(ctx, en))
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(c.Get(ctx, types.NamespacedName{Name: name}, en)).To(gomega.Succeed())
			ready := meta.FindStatusCondition(en.Status.Conditions, netv1.ConditionReady)
			g.Expect(ready).NotTo(gomega.BeNil())
			g.Expect(ready.Reason).To(gomega.Equal(netv1.ReasonInUse))
			g.Expect(strings.Contains(ready.Message, name)).To(gomega.BeTrue(), ready.Message)
		}).WithTimeout(time.Minute).WithPolling(2 * time.Second).Should(gomega.Succeed())

		f.PodClientNS(pod.Namespace).DeleteSync(pod.Name)
		gomega.Eventually(func() bool {
			err := c.Get(ctx, types.NamespacedName{Name: name}, &netv1.ExternalNetwork{})
			return k8serrors.IsNotFound(err)
		}).WithTimeout(2 * time.Minute).WithPolling(2 * time.Second).Should(gomega.BeTrue())
	})
})
