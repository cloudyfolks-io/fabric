package network

import (
	"context"
	"fmt"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	e2epodoutput "k8s.io/kubernetes/test/e2e/framework/pod/output"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/onsi/ginkgo/v2"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/util"
	"github.com/cloudyfolks-io/fabric/test/e2e/framework"
)

var _ = framework.Describe("[group:network] forwarding workloads and the cluster Network", func() {
	f := framework.NewDefaultFramework("network-forwarding")

	framework.ConformanceIt("should let the next hop of a static route answer for an address that is not its own", func() {
		c := admissionClient()
		ns := f.Namespace.Name
		const hop, beyond = "10.234.1.10", "192.168.50.1"
		network := &netv1.Network{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "net"},
			Spec:       netv1.NetworkSpec{CIDRs: []string{"10.234.0.0/16"}},
		}
		subnet := &netv1.Subnet{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "subnet"},
			Spec:       netv1.SubnetSpec{NetworkRef: netv1.ObjectRef{Name: "net"}, CIDRs: []string{"10.234.1.0/24"}},
		}
		for _, obj := range []client.Object{network, subnet} {
			framework.ExpectNoError(c.Create(context.Background(), obj))
			ginkgo.DeferCleanup(func() {
				framework.ExpectNoError(client.IgnoreNotFound(c.Delete(context.Background(), obj)))
			})
		}
		admissionWaitReady(c, subnet, &subnet.Status.Status)

		// The router holds an address behind it on its loopback, as a VPN would reach it.
		router := framework.MakePod(ns, "router", nil, map[string]string{
			util.LogicalSwitchAnnotation: ns + "/subnet", util.IPAddressAnnotation: hop,
		}, framework.AgnhostImage, []string{"sh", "-c"}, []string{
			fmt.Sprintf("ip addr add %s/32 dev lo && exec /agnhost netexec --http-port=8080", beyond),
		})
		privileged := true
		router.Spec.Containers[0].SecurityContext.Privileged = &privileged
		f.PodClient().CreateSync(router)
		f.PodClient().CreateSync(framework.MakePod(ns, "client", nil, map[string]string{util.LogicalSwitchAnnotation: ns + "/subnet"},
			framework.AgnhostImage, []string{"sleep", "infinity"}, nil))

		// The port security of the router, as the northbound database has it.
		portSecurity := func() []string {
			ginkgo.GinkgoHelper()

			out, _, err := framework.NBExec(fmt.Sprintf("ovn-nbctl --bare --columns=port_security find logical_switch_port name=router.%s", ns))
			framework.ExpectNoError(err)
			return strings.Fields(string(out))
		}
		held := portSecurity()
		framework.ExpectHaveLen(held, 2, "a MAC and an address")
		framework.ExpectEqual(held[1], hop)

		reaches := func(want bool, what string) {
			ginkgo.GinkgoHelper()

			framework.WaitUntil(2*time.Second, time.Minute, func(context.Context) (bool, error) {
				_, err := e2epodoutput.RunHostCmd(ns, "client", fmt.Sprintf("curl -sf -m 3 http://%s:8080/hostname", beyond))
				return (err == nil) == want, nil
			}, what)
		}

		ginkgo.By("Routing the address to the router")
		framework.ExpectNoError(c.Get(context.Background(), client.ObjectKeyFromObject(network), network))
		network.Spec.StaticRoutes = []netv1.StaticRoute{{CIDR: "192.168.50.0/24", NextHop: hop}}
		framework.ExpectNoError(c.Update(context.Background(), network))
		reaches(true, "the client reaches the address behind the router")
		framework.ExpectEqual(portSecurity(), held[:1], "the port of the next hop is held to its MAC only")

		ginkgo.By("Removing the route: the port is held to its address again")
		framework.ExpectNoError(c.Get(context.Background(), client.ObjectKeyFromObject(network), network))
		network.Spec.StaticRoutes = nil
		framework.ExpectNoError(c.Update(context.Background(), network))
		reaches(false, "the address behind the router is gone")
		framework.WaitUntil(time.Second, time.Minute, func(context.Context) (bool, error) {
			return len(portSecurity()) == 2, nil
		}, "the port is held to its address again")
	})

	framework.ConformanceIt("should have the Network of the cluster router", func() {
		c := admissionClient()
		network := &netv1.Network{ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: "default"}}
		admissionWaitReady(c, network, &network.Status.Status)
		framework.ExpectEqual(network.Status.OVNName, util.DefaultVpc)
	})
})
