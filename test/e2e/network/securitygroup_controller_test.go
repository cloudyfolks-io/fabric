package network

import (
	"context"
	"fmt"
	"net"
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

var _ = framework.Describe("[group:network][feature:security-group-controller]", func() {
	f := framework.NewDefaultFramework("security-group-controller")

	framework.ConformanceIt("joins the rules of the groups of a pod and follows the members of a group", func(ctx ginkgo.SpecContext) {
		scheme := runtime.NewScheme()
		framework.ExpectNoError(netv1.AddToScheme(scheme))
		c, err := client.New(f.ClientConfig(), client.Options{Scheme: scheme})
		framework.ExpectNoError(err)
		namespace := f.Namespace.Name

		var networkCIDRs, subnetCIDRs []string
		if f.HasIPv4() {
			networkCIDRs, subnetCIDRs = append(networkCIDRs, "10.232.0.0/16"), append(subnetCIDRs, "10.232.1.0/24")
		}
		if f.HasIPv6() {
			networkCIDRs, subnetCIDRs = append(networkCIDRs, "fd00:232::/48"), append(subnetCIDRs, "fd00:232:0:1::/64")
		}
		framework.ExpectNoError(c.Create(ctx, &netv1.Network{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "net"},
			Spec:       netv1.NetworkSpec{CIDRs: networkCIDRs},
		}))
		framework.ExpectNoError(c.Create(ctx, &netv1.Subnet{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "sub"},
			Spec:       netv1.SubnetSpec{NetworkRef: netv1.ObjectRef{Name: "net"}, CIDRs: subnetCIDRs},
		}))

		// The server is open to the members of "clients", and "block" is empty so far.
		sgcCreate(ctx, c, namespace, "clients", netv1.SecurityGroupSpec{Egress: sgcAll(subnetCIDRs)})
		sgcCreate(ctx, c, namespace, "server", netv1.SecurityGroupSpec{Ingress: []netv1.IngressRule{{
			RuleMatch: netv1.RuleMatch{Priority: 500, Protocol: netv1.RuleProtocolTCP, Ports: "80"},
			From:      netv1.Peer{SecurityGroupRef: &netv1.LocalRef{Name: "clients"}},
		}}})
		sgcCreate(ctx, c, namespace, "block", netv1.SecurityGroupSpec{})

		server := sgcPod(f, "server", "/agnhost netexec --http-port=80 --udp-port=-1", "server", "block")
		member := sgcPod(f, "member", "sleep infinity", "clients")
		stranger := sgcPod(f, "stranger", "sleep infinity")

		ginkgo.By("Allowing only the members of the referenced group")
		sgcExpect(f, member, server, true)
		sgcExpect(f, stranger, server, false)

		ginkgo.By("Denying in one group what another allows at the same priority")
		group := &netv1.SecurityGroup{}
		framework.ExpectNoError(c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: "block"}, group))
		before := group.DeepCopy()
		for _, ip := range member.Status.PodIPs {
			bits := 32
			if strings.Contains(ip.IP, ":") {
				bits = 128
			}
			group.Spec.Ingress = append(group.Spec.Ingress, netv1.IngressRule{
				RuleMatch: netv1.RuleMatch{Action: netv1.RuleDeny, Priority: 500},
				From:      netv1.Peer{CIDR: fmt.Sprintf("%s/%d", ip.IP, bits)},
			})
		}
		framework.ExpectNoError(c.Patch(ctx, group, client.MergeFrom(before)))
		sgcExpect(f, member, server, false)
	})
})

func sgcAll(cidrs []string) []netv1.EgressRule {
	rules := make([]netv1.EgressRule, 0, len(cidrs))
	for _, cidr := range cidrs {
		rules = append(rules, netv1.EgressRule{To: netv1.Peer{CIDR: cidr}})
	}
	return rules
}

func sgcCreate(ctx context.Context, c client.Client, namespace, name string, spec netv1.SecurityGroupSpec) {
	ginkgo.GinkgoHelper()
	framework.ExpectNoError(c.Create(ctx, &netv1.SecurityGroup{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}, Spec: spec}))
	framework.WaitUntil(time.Second, time.Minute, func(context.Context) (bool, error) {
		group := &netv1.SecurityGroup{}
		if err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, group); err != nil {
			return false, err
		}
		return meta.IsStatusConditionTrue(group.Status.Conditions, netv1.ConditionReady), nil
	}, "security group "+name+" is ready")
}

// sgcPod runs a command in a pod of the Subnet "sub" with the groups.
func sgcPod(f *framework.Framework, name, command string, groups ...string) *corev1.Pod {
	ginkgo.GinkgoHelper()
	annotations := map[string]string{util.LogicalSwitchAnnotation: f.Namespace.Name + "/sub"}
	if len(groups) != 0 {
		refs := make([]string, 0, len(groups))
		for _, group := range groups {
			refs = append(refs, f.Namespace.Name+"/"+group)
		}
		annotations[fmt.Sprintf(util.SecurityGroupAnnotationTemplate, util.OvnProvider)] = strings.Join(refs, ",")
	}
	pod := framework.MakePod(f.Namespace.Name, name, nil, annotations, framework.AgnhostImage, []string{"sh", "-c", command}, nil)
	return f.PodClient().CreateSync(pod)
}

// sgcExpect waits until a new connection to port 80 of each address of the server opens,
// or does not.
func sgcExpect(f *framework.Framework, from, server *corev1.Pod, open bool) {
	ginkgo.GinkgoHelper()
	for _, ip := range server.Status.PodIPs {
		address := net.JoinHostPort(ip.IP, "80")
		framework.WaitUntil(2*time.Second, time.Minute, func(ctx context.Context) (bool, error) {
			_, _, err := framework.ExecShellInPod(ctx, f, from.Namespace, from.Name, "/agnhost connect --timeout=2s '"+address+"'")
			return (err == nil) == open, nil
		}, fmt.Sprintf("connection from %s to %s is open: %v", from.Name, address, open))
	}
}
