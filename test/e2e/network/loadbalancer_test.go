package network

import (
	"context"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	k8sframework "k8s.io/kubernetes/test/e2e/framework"
	e2enode "k8s.io/kubernetes/test/e2e/framework/node"
	e2epodoutput "k8s.io/kubernetes/test/e2e/framework/pod/output"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/onsi/ginkgo/v2"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/util"
	"github.com/cloudyfolks-io/fabric/test/e2e/framework"
	"github.com/cloudyfolks-io/fabric/test/e2e/framework/docker"
	"github.com/cloudyfolks-io/fabric/test/e2e/framework/kind"
)

const (
	lbHTTPPort = 8080
	lbUDPPort  = 8081
)

var _ = framework.Describe("[group:network] load balancer", func() {
	f := framework.NewDefaultFramework("network-lb")

	framework.ConformanceIt("should spread TCP and UDP of a public address over its targets", func() {
		c := lbClient()
		ns := f.Namespace.Name
		outside := lbOutside()

		network := &netv1.Network{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "lb"},
			Spec:       netv1.NetworkSpec{CIDRs: []string{"10.212.0.0/16"}},
		}
		subnet := &netv1.Subnet{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "lb"},
			Spec:       netv1.SubnetSpec{NetworkRef: netv1.ObjectRef{Name: "lb"}, CIDRs: []string{"10.212.1.0/24"}},
		}
		lbCreate(c, network)
		lbCreate(c, subnet)
		lbWaitReady(c, subnet, &subnet.Status.Status)

		var backends []string
		for _, name := range []string{"web-0", "web-1"} {
			lbPod(f, name, subnet.Status.OVNName, map[string]string{"app": "web"},
				"netexec", "--http-port", strconv.Itoa(lbHTTPPort), "--udp-port", strconv.Itoa(lbUDPPort))
			backends = append(backends, name)
		}
		inside := lbPod(f, "inside", subnet.Status.OVNName, nil, "pause")

		eip := &netv1.ElasticIP{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "lb"}}
		lbCreate(c, eip)
		lbWaitReady(c, eip, &eip.Status.Status)
		address := eip.Status.Addresses[0]

		targets := netv1.Targets{Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "web"}}}
		balancer := &netv1.LoadBalancer{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "lb"},
			Spec: netv1.LoadBalancerSpec{
				Frontend: netv1.Frontend{ElasticIPRef: &netv1.LocalRef{Name: "lb"}},
				Listeners: []netv1.Listener{
					{Port: 80, TargetPort: lbHTTPPort, Targets: targets},
					{Port: 81, TargetPort: lbHTTPPort, Targets: targets, SessionAffinity: netv1.SessionAffinityClientIP},
					{Port: 53, TargetPort: lbUDPPort, Protocol: netv1.ProtocolUDP, Targets: targets},
				},
			},
		}
		lbCreate(c, balancer)
		lbWaitReady(c, balancer, &balancer.Status.Status)

		ginkgo.By("Counting the healthy targets")
		framework.WaitUntil(2*time.Second, 2*time.Minute, func(ctx context.Context) (bool, error) {
			if err := c.Get(ctx, client.ObjectKeyFromObject(balancer), balancer); err != nil {
				return false, err
			}
			for _, l := range balancer.Status.Listeners {
				if l.Healthy != 2 || l.Total != 2 {
					return false, nil
				}
			}
			return len(balancer.Status.Listeners) == 3, nil
		}, "two healthy targets of each listener")

		http := func(port int) string {
			return "curl -sS --max-time 3 http://" + net.JoinHostPort(address, strconv.Itoa(port)) + "/hostname"
		}
		ginkgo.By("Reaching every target from outside over TCP")
		lbWaitAll(outside, http(80), backends)
		ginkgo.By("Keeping one client on one target")
		first := lbWaitAnswer(outside, http(81))
		for range 10 {
			framework.ExpectEqual(lbWaitAnswer(outside, http(81)), first)
		}
		ginkgo.By("Reaching every target from outside over UDP")
		lbWaitAll(outside, fmt.Sprintf("echo hostname | nc -u -w 1 %s 53 | grep .", address), backends)
		ginkgo.By("Reaching the public address from the Network itself")
		lbWaitAll(func(command string) (string, error) {
			return e2epodoutput.RunHostCmd(inside.Namespace, inside.Name, command)
		}, http(80), backends)

		ginkgo.By("Deleting the balancer")
		framework.ExpectNoError(c.Delete(context.Background(), balancer))
		framework.WaitUntil(2*time.Second, time.Minute, func(_ context.Context) (bool, error) {
			_, err := outside(http(80))
			return err != nil, nil
		}, "the address stops answering")
	})
})

type lbSource func(command string) (string, error)

// lbOutside runs commands in the container beyond the cluster that the suite starts.
func lbOutside() lbSource {
	ginkgo.GinkgoHelper()

	cs, err := k8sframework.LoadClientset()
	framework.ExpectNoError(err)
	nodes, err := e2enode.GetReadySchedulableNodes(context.Background(), cs)
	framework.ExpectNoError(err)
	cluster, ok := kind.IsKindProvided(nodes.Items[0].Spec.ProviderID)
	if !ok {
		ginkgo.Skip("the network suite only runs on kind clusters")
	}
	return func(command string) (string, error) {
		stdout, _, err := docker.Exec(cluster+"-outside", nil, "sh", "-c", command)
		return string(stdout), err
	}
}

func lbClient() client.Client {
	ginkgo.GinkgoHelper()

	config, err := k8sframework.LoadConfig()
	framework.ExpectNoError(err)
	// Custom resources have no protobuf.
	config.ContentType, config.AcceptContentTypes = "", ""
	scheme := runtime.NewScheme()
	framework.ExpectNoError(clientgoscheme.AddToScheme(scheme))
	framework.ExpectNoError(netv1.AddToScheme(scheme))
	c, err := client.New(config, client.Options{Scheme: scheme})
	framework.ExpectNoError(err)
	return c
}

// lbCreate creates obj and removes it after the spec, the last created first.
func lbCreate(c client.Client, obj client.Object) {
	ginkgo.GinkgoHelper()

	framework.ExpectNoError(c.Create(context.Background(), obj))
	ginkgo.DeferCleanup(func() {
		framework.ExpectNoError(client.IgnoreNotFound(c.Delete(context.Background(), obj)))
		framework.WaitUntil(2*time.Second, 2*time.Minute, func(ctx context.Context) (bool, error) {
			err := c.Get(ctx, client.ObjectKeyFromObject(obj), obj)
			return err != nil, client.IgnoreNotFound(err)
		}, "deletion of "+obj.GetName())
	})
}

func lbWaitReady(c client.Client, obj client.Object, status *netv1.Status) {
	ginkgo.GinkgoHelper()

	framework.WaitUntil(2*time.Second, 2*time.Minute, func(ctx context.Context) (bool, error) {
		if err := c.Get(ctx, client.ObjectKeyFromObject(obj), obj); err != nil {
			return false, err
		}
		ready := meta.FindStatusCondition(status.Conditions, netv1.ConditionReady)
		return ready != nil && ready.Status == metav1.ConditionTrue && ready.ObservedGeneration == obj.GetGeneration(), nil
	}, "Ready of "+obj.GetName())
}

func lbPod(f *framework.Framework, name, ovnName string, labels map[string]string, args ...string) *corev1.Pod {
	ginkgo.GinkgoHelper()

	pod := framework.MakePod(f.Namespace.Name, name, labels,
		map[string]string{util.LogicalSwitchAnnotation: ovnName}, framework.AgnhostImage, nil, args)
	pod = f.PodClient().CreateSync(pod)
	// The pods go before their Subnet.
	ginkgo.DeferCleanup(func() { f.PodClient().DeleteSync(name) })
	return pod
}

func lbWaitAnswer(from lbSource, command string) string {
	ginkgo.GinkgoHelper()

	var answer string
	framework.WaitUntil(time.Second, time.Minute, func(_ context.Context) (bool, error) {
		out, err := from(command)
		answer = strings.TrimSpace(out)
		return err == nil && answer != "", nil
	}, "an answer to "+command)
	return answer
}

// lbWaitAll asks until every one of the names has answered.
func lbWaitAll(from lbSource, command string, names []string) {
	ginkgo.GinkgoHelper()

	seen := map[string]bool{}
	framework.WaitUntil(time.Second, 2*time.Minute, func(_ context.Context) (bool, error) {
		if out, err := from(command); err == nil {
			seen[strings.TrimSpace(out)] = true
		}
		for _, name := range names {
			if !seen[name] {
				return false, nil
			}
		}
		return true, nil
	}, "answers of every target to "+command)
}
