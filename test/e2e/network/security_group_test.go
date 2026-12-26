package network

import (
	"context"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/onsi/ginkgo/v2"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/util"
	"github.com/cloudyfolks-io/fabric/test/e2e/framework"
)

var _ = framework.Describe("[group:network][feature:security-group]", func() {
	f := framework.NewDefaultFramework("security-group")

	var c client.Client
	var namespace string
	var subnetCIDRs []string

	ginkgo.BeforeEach(func(ctx ginkgo.SpecContext) {
		scheme := runtime.NewScheme()
		framework.ExpectNoError(netv1.AddToScheme(scheme))
		var err error
		c, err = client.New(f.ClientConfig(), client.Options{Scheme: scheme})
		framework.ExpectNoError(err)
		namespace = f.Namespace.Name

		var networkCIDRs []string
		subnetCIDRs = nil
		if f.HasIPv4() {
			networkCIDRs = append(networkCIDRs, "10.231.0.0/16")
			subnetCIDRs = append(subnetCIDRs, "10.231.1.0/24")
		}
		if f.HasIPv6() {
			networkCIDRs = append(networkCIDRs, "fd00:231::/48")
			subnetCIDRs = append(subnetCIDRs, "fd00:231:0:1::/64")
		}
		framework.ExpectNoError(c.Create(ctx, &netv1.Network{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "net"},
			Spec:       netv1.NetworkSpec{CIDRs: networkCIDRs},
		}))
		framework.ExpectNoError(c.Create(ctx, &netv1.Subnet{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "sub"},
			Spec:       netv1.SubnetSpec{NetworkRef: netv1.ObjectRef{Name: "net"}, CIDRs: subnetCIDRs},
		}))
	})

	// The framework deletes the namespace, and the objects with it.

	framework.ConformanceIt("orders allow and deny rules by priority", func(ctx ginkgo.SpecContext) {
		sgCreateGroup(ctx, c, namespace, "server", netv1.SecurityGroupSpec{})
		server := sgServer(f, "server")
		first := sgClient(f, "first")
		second := sgClient(f, "second")

		ginkgo.By("Denying one client above an allow for the subnet")
		sgSetIngress(ctx, c, namespace, "server", append(
			sgRules(netv1.RuleAllow, 500, "80", subnetCIDRs...),
			sgRules(netv1.RuleDeny, 100, "", sgHosts(second)...)...,
		))
		sgExpect(f, first, server, 80, true)
		sgExpect(f, second, server, 80, false)
		sgExpect(f, first, server, 81, false)

		ginkgo.By("Allowing one client above a deny for the subnet")
		sgSetIngress(ctx, c, namespace, "server", append(
			sgRules(netv1.RuleDeny, 500, "", subnetCIDRs...),
			sgRules(netv1.RuleAllow, 100, "80", sgHosts(first)...)...,
		))
		sgExpect(f, first, server, 80, true)
		sgExpect(f, second, server, 80, false)

		ginkgo.By("Denying at the priority of an allow")
		sgSetIngress(ctx, c, namespace, "server", append(
			sgRules(netv1.RuleAllow, 300, "80", sgHosts(first)...),
			sgRules(netv1.RuleDeny, 300, "80", sgHosts(first)...)...,
		))
		sgExpect(f, first, server, 80, false)
	})

	framework.ConformanceIt("cuts an open connection when a deny rule is added", func(ctx ginkgo.SpecContext) {
		sgCreateGroup(ctx, c, namespace, "server", netv1.SecurityGroupSpec{})
		server := sgServer(f, "server")
		first := sgClient(f, "first")
		allow := sgRules(netv1.RuleAllow, 500, "", subnetCIDRs...)
		sgSetIngress(ctx, c, namespace, "server", allow)

		// One connection per address family, each to a listener of its own.
		for i, ip := range server.Status.PodIPs {
			port := 9000 + i
			received := func() int {
				out := sgExec(f, server, fmt.Sprintf("wc -l < /tmp/%d", port))
				lines, err := strconv.Atoi(strings.TrimSpace(out))
				framework.ExpectNoError(err)
				return lines
			}
			sgExec(f, first, fmt.Sprintf("nohup sh -c 'while true; do echo x; sleep 1; done | nc %s %d' >/dev/null 2>&1 &", ip.IP, port))
			framework.WaitUntil(time.Second, time.Minute, func(context.Context) (bool, error) {
				return received() > 2, nil
			}, "the connection carries data to "+ip.IP)

			sgSetIngress(ctx, c, namespace, "server", append(sgRules(netv1.RuleDeny, 100, "", sgHosts(first)...), allow...))
			framework.WaitUntil(5*time.Second, time.Minute, func(context.Context) (bool, error) {
				before := received()
				time.Sleep(4 * time.Second)
				return received() == before, nil
			}, "the open connection to "+ip.IP+" carries nothing more")
			sgSetIngress(ctx, c, namespace, "server", allow)
		}
	})
})

func sgCreateGroup(ctx context.Context, c client.Client, namespace, name string, spec netv1.SecurityGroupSpec) {
	ginkgo.GinkgoHelper()
	framework.ExpectNoError(c.Create(ctx, &netv1.SecurityGroup{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Spec:       spec,
	}))
	sgWaitReady(ctx, c, namespace, name)
}

func sgSetIngress(ctx context.Context, c client.Client, namespace, name string, rules []netv1.IngressRule) {
	ginkgo.GinkgoHelper()
	group := &netv1.SecurityGroup{}
	framework.ExpectNoError(c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, group))
	before := group.DeepCopy()
	group.Spec.Ingress = rules
	framework.ExpectNoError(c.Patch(ctx, group, client.MergeFrom(before)))
	sgWaitReady(ctx, c, namespace, name)
}

func sgWaitReady(ctx context.Context, c client.Client, namespace, name string) {
	ginkgo.GinkgoHelper()
	framework.WaitUntil(time.Second, time.Minute, func(context.Context) (bool, error) {
		group := &netv1.SecurityGroup{}
		if err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, group); err != nil {
			return false, err
		}
		ready := meta.FindStatusCondition(group.Status.Conditions, netv1.ConditionReady)
		return ready != nil && ready.Status == metav1.ConditionTrue && ready.ObservedGeneration == group.Generation, nil
	}, "security group "+name+" is ready")
}

// sgRules is one rule for each range. With ports the protocol is TCP.
func sgRules(action netv1.RuleAction, priority int32, ports string, cidrs ...string) []netv1.IngressRule {
	protocol := netv1.RuleProtocolAll
	if ports != "" {
		protocol = netv1.RuleProtocolTCP
	}
	rules := make([]netv1.IngressRule, 0, len(cidrs))
	for _, cidr := range cidrs {
		rules = append(rules, netv1.IngressRule{
			RuleMatch: netv1.RuleMatch{Action: action, Priority: priority, Protocol: protocol, Ports: ports},
			From:      netv1.Peer{CIDR: cidr},
		})
	}
	return rules
}

func sgHosts(pod *corev1.Pod) []string {
	hosts := make([]string, 0, len(pod.Status.PodIPs))
	for _, ip := range pod.Status.PodIPs {
		bits := 32
		if strings.Contains(ip.IP, ":") {
			bits = 128
		}
		hosts = append(hosts, fmt.Sprintf("%s/%d", ip.IP, bits))
	}
	return hosts
}

func sgPod(f *framework.Framework, name, group, script string) *corev1.Pod {
	ginkgo.GinkgoHelper()
	annotations := map[string]string{util.LogicalSwitchAnnotation: f.Namespace.Name + "/sub"}
	if group != "" {
		annotations[fmt.Sprintf(util.SecurityGroupAnnotationTemplate, util.OvnProvider)] = f.Namespace.Name + "/" + group
	}
	pod := framework.MakePod(f.Namespace.Name, name, nil, annotations, framework.AgnhostImage, []string{"sh", "-c", script}, nil)
	return f.PodClient().CreateSync(pod)
}

// sgServer serves HTTP on 80 and 81. For its n-th address it writes what arrives on port
// 9000+n to /tmp.
func sgServer(f *framework.Framework, group string) *corev1.Pod {
	ginkgo.GinkgoHelper()
	var families []string
	if f.HasIPv4() {
		families = append(families, "-4")
	}
	if f.HasIPv6() {
		families = append(families, "-6")
	}
	script := "/agnhost netexec --http-port=80 --udp-port=-1 & /agnhost netexec --http-port=81 --udp-port=-1 & "
	var listeners strings.Builder
	for i, family := range families {
		fmt.Fprintf(&listeners, "nc %s -l %d >/tmp/%d & ", family, 9000+i, 9000+i)
	}
	return sgPod(f, "server", group, script+listeners.String()+"sleep infinity")
}

func sgClient(f *framework.Framework, name string) *corev1.Pod {
	ginkgo.GinkgoHelper()
	return sgPod(f, name, "", "sleep infinity")
}

func sgExec(f *framework.Framework, pod *corev1.Pod, command string) string {
	ginkgo.GinkgoHelper()
	stdout, stderr, err := framework.ExecShellInPod(context.Background(), f, pod.Namespace, pod.Name, command)
	framework.ExpectNoError(err, "exec %q in %s: %s", command, pod.Name, stderr)
	return stdout
}

// sgExpect waits until a new connection from the client to the port of each address of the
// server opens, or does not.
func sgExpect(f *framework.Framework, from, server *corev1.Pod, port int, open bool) {
	ginkgo.GinkgoHelper()
	for _, ip := range server.Status.PodIPs {
		address := net.JoinHostPort(ip.IP, strconv.Itoa(port))
		framework.WaitUntil(2*time.Second, time.Minute, func(ctx context.Context) (bool, error) {
			_, _, err := framework.ExecShellInPod(ctx, f, from.Namespace, from.Name, "/agnhost connect --timeout=2s '"+address+"'")
			return (err == nil) == open, nil
		}, fmt.Sprintf("connection from %s to %s is open: %v", from.Name, address, open))
	}
}
