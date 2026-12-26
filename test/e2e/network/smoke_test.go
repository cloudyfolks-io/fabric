package network

import (
	"context"
	"strings"
	"time"

	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/onsi/ginkgo/v2"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/util"
	"github.com/cloudyfolks-io/fabric/test/e2e/framework"
	"github.com/cloudyfolks-io/fabric/test/e2e/framework/docker"
)

var _ = framework.Describe("[group:network] smoke", func() {
	f := framework.NewDefaultFramework("network-smoke")

	framework.ConformanceIt("should serve the public API in a cluster with a physical network around it", func() {
		c := framework.NewNetClient()

		ginkgo.By("Listing every kind of the public API")
		for _, list := range []client.ObjectList{
			&netv1.NetworkList{}, &netv1.SubnetList{}, &netv1.SecurityGroupList{}, &netv1.ElasticIPList{},
			&netv1.LoadBalancerList{}, &netv1.InternetGatewayList{}, &netv1.NetworkPeeringList{},
			&netv1.DNSZoneList{}, &netv1.PrivateIPList{}, &netv1.IPPoolList{}, &netv1.IPAllocationList{},
			&netv1.ExternalNetworkList{}, &netv1.ProviderNetworkList{}, &netv1.EgressGatewayList{},
			&netv1.BGPConfigurationList{},
		} {
			framework.ExpectNoError(c.List(context.Background(), list), "%T", list)
		}
		external := &netv1.ExternalNetwork{}
		framework.ExpectNoError(c.Get(context.Background(), client.ObjectKey{Name: externalNetworkName}, external))
		framework.ExpectEqual(external.Spec.CIDRs, []string{env.CIDR})

		ginkgo.By("Running two pods in the default subnet")
		server := podIn(f, "server", util.DefaultSubnet)
		other := podIn(f, "other", util.DefaultSubnet)
		framework.ExpectNotEmpty(curlFrom(fromPod(other), server.Status.PodIP, podPort, "hostname"))

		ginkgo.By("Leaving the cluster over the physical network")
		seen := clientAddress(curlFrom(fromPod(other), env.OutsideIP, outsidePort, "clientip"))
		framework.ExpectContainElement(env.Nodes, seen)

		ginkgo.By("Reaching a pod from the outside over a route through a node")
		outside := fromContainer(env.OutsideID)
		route := server.Status.PodIP + "/32"
		_, _, err := docker.Exec(env.OutsideID, nil, "ip", "route", "add", route, "via", env.Nodes[0])
		framework.ExpectNoError(err)
		ginkgo.DeferCleanup(func() {
			_, _, err := docker.Exec(env.OutsideID, nil, "ip", "route", "del", route)
			framework.ExpectNoError(err)
		})
		framework.ExpectNotEmpty(curlFrom(outside, server.Status.PodIP, podPort, "hostname"))

		ginkgo.By("Keeping the outside out with a NetworkPolicy")
		framework.ExpectNoError(c.Create(context.Background(), &networkingv1.NetworkPolicy{
			ObjectMeta: metav1.ObjectMeta{Namespace: f.Namespace.Name, Name: "deny-ingress"},
			Spec:       networkingv1.NetworkPolicySpec{PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress}},
		}))
		framework.WaitUntil(2*time.Second, time.Minute, func(_ context.Context) (bool, error) {
			out, err := outside(framework.ReportExitCode(curl(server.Status.PodIP, podPort, "hostname")))
			return framework.CheckExitCode(out, curlTimedOut) == nil, err
		}, "the policy to take effect")
		noRoute(outside, server.Status.PodIP, podPort)

		ginkgo.By("Running the BGP peer")
		framework.WaitUntil(2*time.Second, time.Minute, func(_ context.Context) (bool, error) {
			config, err := fromContainer(env.PeerID)("vtysh -c 'show running-config'")
			return err == nil && strings.Contains(config, "bgp listen range "+env.CIDR), nil
		}, "the BGP peer listens for the physical network")
	})
})
