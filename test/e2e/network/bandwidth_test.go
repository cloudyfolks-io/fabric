package network

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	e2epodoutput "k8s.io/kubernetes/test/e2e/framework/pod/output"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/onsi/ginkgo/v2"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/util"
	"github.com/cloudyfolks-io/fabric/test/e2e/framework"
)

var _ = framework.Describe("[group:network] bandwidth of an interface", func() {
	f := framework.NewDefaultFramework("network-bandwidth")

	framework.ConformanceIt("should hold pods to the rates of their Subnet and follow a change without a restart", func() {
		c := admissionClient()
		ns := f.Namespace.Name
		network := &netv1.Network{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "net"},
			Spec:       netv1.NetworkSpec{CIDRs: []string{"10.233.0.0/16"}},
		}
		subnet := &netv1.Subnet{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "subnet"},
			Spec: netv1.SubnetSpec{
				NetworkRef: netv1.ObjectRef{Name: "net"}, CIDRs: []string{"10.233.1.0/24"},
				// What a pod receives and sends have different rates, so that a swap shows.
				Bandwidth: &netv1.Bandwidth{
					Default: netv1.Rates{Ingress: 60, Egress: 20},
					Max:     netv1.Rates{Ingress: 100, Egress: 100},
				},
			},
		}
		for _, obj := range []client.Object{network, subnet} {
			framework.ExpectNoError(c.Create(context.Background(), obj))
			ginkgo.DeferCleanup(func() {
				framework.ExpectNoError(client.IgnoreNotFound(c.Delete(context.Background(), obj)))
			})
		}
		admissionWaitReady(c, subnet, &subnet.Status.Status)

		pod := func(name string, annotations map[string]string, args ...string) *corev1.Pod {
			all := map[string]string{util.LogicalSwitchAnnotation: ns + "/subnet"}
			for k, v := range annotations {
				all[k] = v
			}
			return framework.MakePod(ns, name, nil, all, framework.AgnhostImage, []string{"sh", "-c"}, args)
		}
		server := f.PodClient().CreateSync(pod("server", nil, "exec iperf -s"))
		slow := f.PodClient().CreateSync(pod("slow", nil, "exec sleep infinity"))
		fast := f.PodClient().CreateSync(pod("fast", map[string]string{util.EgressRateAnnotation: "100"}, "exec sleep infinity"))

		// mbits is what the server takes from a client over some seconds.
		mbits := func(from string) float64 {
			ginkgo.GinkgoHelper()

			out := e2epodoutput.RunHostCmdOrDie(ns, from, fmt.Sprintf("iperf -c %s -t 10 -y C", server.Status.PodIP))
			fields := strings.Split(strings.TrimSpace(out), ",")
			rate, err := strconv.ParseFloat(fields[len(fields)-1], 64)
			framework.ExpectNoError(err, "iperf printed %q", out)
			framework.Logf("%s sends %.1f Mbit/s", from, rate/1e6)
			return rate / 1e6
		}
		between := func(from string, low, high float64) {
			ginkgo.GinkgoHelper()

			rate := mbits(from)
			framework.ExpectTrue(rate > low && rate < high, "%s sends %.1f Mbit/s, not between %.0f and %.0f", from, rate, low, high)
		}
		effective := func(name, direction, want string) {
			ginkgo.GinkgoHelper()

			template := util.EffectiveIngressRateAnnotationTemplate
			if direction == "egress" {
				template = util.EffectiveEgressRateAnnotationTemplate
			}
			key := fmt.Sprintf(template, util.OvnProvider)
			framework.WaitUntil(time.Second, time.Minute, func(ctx context.Context) (bool, error) {
				p, err := f.ClientSet.CoreV1().Pods(ns).Get(ctx, name, metav1.GetOptions{})
				if err != nil {
					return false, err
				}
				return p.Annotations[key] == want, nil
			}, fmt.Sprintf("%s of pod %s is %s", key, name, want))
		}

		ginkgo.By("Sending at the default rate of the Subnet, and at a request over it")
		effective(slow.Name, "egress", "20")
		effective(server.Name, "ingress", "60")
		effective(fast.Name, "egress", "100")
		between("slow", 8, 25)
		// The pod that receives limits this one.
		between("fast", 30, 72)

		ginkgo.By("Refusing a pod that asks for more than the maximum")
		above := pod("above", map[string]string{util.IngressRateAnnotation: "200"}, "exec sleep infinity")
		_, err := f.ClientSet.CoreV1().Pods(ns).Create(context.Background(), above, metav1.CreateOptions{})
		framework.ExpectNoError(err)
		admissionWaitRefused(f, ns, "above")

		ginkgo.By("Changing the default of the Subnet")
		framework.ExpectNoError(c.Get(context.Background(), client.ObjectKeyFromObject(subnet), subnet))
		subnet.Spec.Bandwidth.Default = netv1.Rates{Ingress: 30, Egress: 8}
		framework.ExpectNoError(c.Update(context.Background(), subnet))
		effective(slow.Name, "egress", "8")
		effective(server.Name, "ingress", "30")
		// The daemon writes OVS after the annotation.
		framework.WaitUntil(time.Second, 2*time.Minute, func(context.Context) (bool, error) {
			return mbits("fast") < 36, nil
		}, "the server receives at its new rate")
		between("slow", 2, 11)

		now, err := f.ClientSet.CoreV1().Pods(ns).Get(context.Background(), server.Name, metav1.GetOptions{})
		framework.ExpectNoError(err)
		framework.ExpectEqual(now.UID, server.UID)
		framework.ExpectZero(now.Status.ContainerStatuses[0].RestartCount)
	})
})
