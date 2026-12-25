package network

import (
	"context"
	_ "embed"
	"encoding/base64"
	"fmt"
	"slices"
	"time"

	"github.com/onsi/ginkgo/v2"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	e2enode "k8s.io/kubernetes/test/e2e/framework/node"
	e2epodoutput "k8s.io/kubernetes/test/e2e/framework/pod/output"
	"sigs.k8s.io/controller-runtime/pkg/client"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/util"
	"github.com/cloudyfolks-io/fabric/test/e2e/framework"
)

//go:embed testdata/holder.py
var holderScript []byte

var _ = framework.SerialDescribe("[group:network] PrivateIP in layer 2", func() {
	f := framework.NewDefaultFramework("private-ip-layer2")
	const (
		address = "10.211.1.100"
		port    = 8080
	)

	framework.ConformanceIt("should follow a holder that only answers ARP, also behind an ElasticIP", func() {
		c := eipClient()
		ns := f.Namespace.Name
		outside, outsideIP := eipOutside(f)
		holderGatewayNode(f)

		ginkgo.By("Creating a Network, a Subnet and the holders")
		eipCreate(c, &netv1.Network{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "main"},
			Spec:       netv1.NetworkSpec{CIDRs: []string{"10.211.0.0/16"}},
		})
		subnet := &netv1.Subnet{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "holders"},
			Spec:       netv1.SubnetSpec{NetworkRef: netv1.ObjectRef{Name: "main"}, CIDRs: []string{"10.211.1.0/24"}},
		}
		eipCreate(c, subnet)
		eipWaitReady(c, subnet, func() []metav1.Condition { return subnet.Status.Conditions })

		holders := map[string]*corev1.Pod{}
		for _, name := range []string{"first", "second", "third"} {
			holders[name] = holderPod(f, name, subnet.Status.OVNName, address)
		}
		probe := eipPod(f, "probe", subnet.Status.OVNName)

		ip := &netv1.PrivateIP{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "vip"},
			Spec: netv1.PrivateIPSpec{
				SubnetRef: netv1.LocalRef{Name: subnet.Name},
				Address:   address,
				Holders: []netv1.WorkloadRef{
					{Kind: netv1.WorkloadPod, Name: "first"}, {Kind: netv1.WorkloadPod, Name: "second"},
				},
			},
		}
		eipCreate(c, ip)
		eipWaitReady(c, ip, func() []metav1.Condition { return ip.Status.Conditions })

		hold := func(name string, holds bool) {
			ginkgo.GinkgoHelper()
			command := "touch /tmp/holds"
			if !holds {
				command = "rm -f /tmp/holds"
			}
			e2epodoutput.RunHostCmdOrDie(ns, name, command)
		}
		answers := func(from source, target, name string) {
			ginkgo.GinkgoHelper()
			command := fmt.Sprintf("curl -sS --max-time 2 http://%s:%d/hostname", target, port)
			framework.WaitUntil(time.Second, time.Minute, func(_ context.Context) (bool, error) {
				out, err := from(command)
				return err == nil && out == name, nil
			}, name+" answers on "+target)
		}

		ginkgo.By("Taking the address over from the first holder by the second")
		hold("first", true)
		answers(fromPod(probe), address, "first")
		hold("first", false)
		hold("second", true)
		answers(fromPod(probe), address, "second")

		ginkgo.By("Adding a running pod to the holders")
		framework.ExpectNoError(c.Get(context.Background(), client.ObjectKeyFromObject(ip), ip))
		ip.Spec.Holders = append(ip.Spec.Holders, netv1.WorkloadRef{Kind: netv1.WorkloadPod, Name: "third"})
		framework.ExpectNoError(c.Update(context.Background(), ip))
		eipWaitReady(c, ip, func() []metav1.Condition { return ip.Status.Conditions })
		hold("second", false)
		// The announcement of a holder that is not yet allowed is dropped, so it takes the
		// address again until it is.
		framework.WaitUntil(5*time.Second, time.Minute, func(_ context.Context) (bool, error) {
			hold("third", false)
			time.Sleep(time.Second)
			hold("third", true)
			out, err := fromPod(probe)(fmt.Sprintf("curl -sS --max-time 2 http://%s:%d/hostname", address, port))
			return err == nil && out == "third", nil
		}, "third answers on "+address)

		ginkgo.By("Reaching the holder through an ElasticIP")
		public := eipCreateAddress(c, ns, "vip", netv1.ElasticIPSpec{
			Target: &netv1.WorkloadRef{Kind: netv1.WorkloadPrivateIP, Name: ip.Name},
		})
		answers(fromContainer(outside), public, "third")

		ginkgo.By("Leaving from the private address with the ElasticIP")
		leave := func(name string) {
			ginkgo.GinkgoHelper()
			e2epodoutput.RunHostCmdOrDie(ns, name, fmt.Sprintf("iptables -t nat -A POSTROUTING -d %s -j SNAT --to-source %s", outsideIP, address))
			framework.ExpectEqual(eipSeenAddress(eipAnswer(fromPod(holders[name]), outsideIP, eipOutsidePort, "clientip")), public)
		}
		leave("third")

		ginkgo.By("Failing over behind the ElasticIP")
		hold("third", false)
		hold("first", true)
		answers(fromPod(probe), address, "first")
		answers(fromContainer(outside), public, "first")
		leave("first")
	})
})

// holderGatewayNode makes one node an external gateway when none is. A router leaves
// through a gateway node, which a 1:1 address of a PrivateIP needs.
func holderGatewayNode(f *framework.Framework) {
	ginkgo.GinkgoHelper()

	nodes, err := e2enode.GetReadySchedulableNodes(context.Background(), f.ClientSet)
	framework.ExpectNoError(err)
	if slices.ContainsFunc(nodes.Items, func(n corev1.Node) bool { return n.Labels[util.ExGatewayLabel] == "true" }) {
		return
	}
	name := nodes.Items[0].Name
	e2enode.AddOrUpdateLabelOnNode(f.ClientSet, name, util.ExGatewayLabel, "true")
	ginkgo.DeferCleanup(func() { e2enode.RemoveLabelOffNode(f.ClientSet, name, util.ExGatewayLabel) })
}

// holderPod runs testdata/holder.py for the address. It is deleted when the spec ends.
func holderPod(f *framework.Framework, name, ovnName, address string) *corev1.Pod {
	ginkgo.GinkgoHelper()

	annotations := map[string]string{
		util.LogicalSwitchAnnotation:                                       ovnName,
		fmt.Sprintf(util.PortSecurityAnnotationTemplate, util.OvnProvider): "true",
	}
	script := "echo " + base64.StdEncoding.EncodeToString(holderScript) + " | base64 -d >/tmp/holder.py && exec python3 /tmp/holder.py " + address
	pod := framework.MakePrivilegedPod(f.Namespace.Name, name, nil, annotations, f.FabricImage, []string{"sh", "-c", script}, nil)
	pod = f.PodClient().CreateSync(pod)
	ginkgo.DeferCleanup(func() { f.PodClient().DeleteSync(pod.Name) })
	return pod
}
