package network

import (
	"context"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8sframework "k8s.io/kubernetes/test/e2e/framework"
	e2epodoutput "k8s.io/kubernetes/test/e2e/framework/pod/output"
	"sigs.k8s.io/controller-runtime/pkg/client"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/util"
	"github.com/cloudyfolks-io/fabric/test/e2e/framework"
)

const (
	networkSpecTimeout = 2 * time.Minute
	networkSpecPoll    = 2 * time.Second
	networkSpecPeer    = "10.0.1.50"
)

var _ = framework.Describe("[group:network] Network", func() {
	f := framework.NewDefaultFramework("netapi-network")

	ginkgo.It("keeps two Networks with the same CIDR apart", func(ctx context.Context) {
		c := networkSpecClient()
		first := f.Namespace.Name
		second, err := f.CreateNamespace(ctx, f.BaseName+"-second", nil)
		framework.ExpectNoError(err)

		firstSwitch := networkSpecCreate(ctx, c, first)
		secondSwitch := networkSpecCreate(ctx, c, second.Name)

		networkSpecPod(f, first, "peer", firstSwitch, networkSpecPeer)
		networkSpecPod(f, first, "client", firstSwitch, "")
		networkSpecPod(f, second.Name, "client", secondSwitch, "")

		ginkgo.By("reaching the peer inside its Network")
		gomega.Eventually(func() error {
			_, err := e2epodoutput.RunHostCmd(first, "client", "ping -W 1 -c 1 "+networkSpecPeer)
			return err
		}, networkSpecTimeout, networkSpecPoll).Should(gomega.Succeed())

		ginkgo.By("not reaching it from the other Network")
		_, err = e2epodoutput.RunHostCmd(second.Name, "client", "ping -W 1 -c 3 "+networkSpecPeer)
		gomega.Expect(err).To(gomega.HaveOccurred())
	})
})

func networkSpecClient() client.Client {
	config, err := k8sframework.LoadConfig()
	framework.ExpectNoError(err)
	scheme := runtime.NewScheme()
	framework.ExpectNoError(netv1.AddToScheme(scheme))
	c, err := client.New(config, client.Options{Scheme: scheme})
	framework.ExpectNoError(err)
	return c
}

// networkSpecCreate makes a Network with one Subnet and returns the switch of the Subnet.
func networkSpecCreate(ctx context.Context, c client.Client, namespace string) string {
	network := &netv1.Network{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "net"},
		Spec:       netv1.NetworkSpec{CIDRs: []string{"10.0.0.0/16"}},
	}
	subnet := &netv1.Subnet{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "sub"},
		Spec:       netv1.SubnetSpec{NetworkRef: netv1.ObjectRef{Name: network.Name}, CIDRs: []string{"10.0.1.0/24"}},
	}
	framework.ExpectNoError(c.Create(ctx, network))
	ginkgo.DeferCleanup(func(ctx context.Context) {
		// The Network waits for its Subnet, and the Subnet for its pods.
		for _, obj := range []client.Object{subnet, network} {
			framework.ExpectNoError(client.IgnoreNotFound(c.Delete(ctx, obj)))
			gomega.Eventually(func() bool {
				return k8serrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(obj), obj))
			}, networkSpecTimeout, networkSpecPoll).Should(gomega.BeTrue())
		}
	})
	framework.ExpectNoError(c.Create(ctx, subnet))

	gomega.Eventually(func() bool {
		return c.Get(ctx, client.ObjectKeyFromObject(network), network) == nil &&
			meta.IsStatusConditionTrue(network.Status.Conditions, netv1.ConditionReady) &&
			c.Get(ctx, client.ObjectKeyFromObject(subnet), subnet) == nil &&
			meta.IsStatusConditionTrue(subnet.Status.Conditions, netv1.ConditionReady)
	}, networkSpecTimeout, networkSpecPoll).Should(gomega.BeTrue())
	return subnet.Status.OVNName
}

func networkSpecPod(f *framework.Framework, namespace, name, logicalSwitch, ip string) {
	annotations := map[string]string{util.LogicalSwitchAnnotation: logicalSwitch}
	if ip != "" {
		annotations[util.IPAddressAnnotation] = ip
	}
	pod := framework.MakePod(namespace, name, nil, annotations, framework.AgnhostImage, nil, []string{"pause"})
	pods := f.PodClientNS(namespace)
	pods.CreateSync(pod)
	// Registered after the Network, so the pod is gone before its Subnet is.
	ginkgo.DeferCleanup(func(_ context.Context, pod *corev1.Pod) { pods.DeleteSync(pod.Name) }, pod)
}
