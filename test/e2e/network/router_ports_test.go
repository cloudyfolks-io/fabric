package network

import (
	"context"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sframework "k8s.io/kubernetes/test/e2e/framework"
	e2enode "k8s.io/kubernetes/test/e2e/framework/node"
	e2epodoutput "k8s.io/kubernetes/test/e2e/framework/pod/output"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/onsi/ginkgo/v2"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/util"
	"github.com/cloudyfolks-io/fabric/test/e2e/framework"
)

// routerPortsExternalNetwork is the ExternalNetwork of the suite.
const routerPortsExternalNetwork = "external"

var _ = framework.SerialDescribe("[group:network] router ports", func() {
	f := framework.NewDefaultFramework("network-router-ports")

	framework.ConformanceIt("should give a router an external port that keeps its address in the Vpc", func() {
		subnet := routerPortsSubnet()

		nodes, err := e2enode.GetReadySchedulableNodes(context.Background(), f.ClientSet)
		framework.ExpectNoError(err)
		gateway := nodes.Items[0].Name
		ginkgo.By("Making " + gateway + " an external gateway node")
		framework.ExpectNoError(util.PatchLabels(f.ClientSet.CoreV1().Nodes(), gateway, util.KVPatch{util.ExGatewayLabel: "true"}))
		ginkgo.DeferCleanup(func() {
			framework.ExpectNoError(util.PatchLabels(f.ClientSet.CoreV1().Nodes(), gateway, util.KVPatch{util.ExGatewayLabel: nil}))
		})

		vpcClient := f.VpcClient()
		name := "router-ports-" + framework.RandomSuffix()
		ginkgo.By("Creating VPC " + name + " with an external port on " + subnet)
		_ = vpcClient.CreateSync(&fabricv1.Vpc{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec:       fabricv1.VpcSpec{EnableExternal: true, ExtraExternalSubnets: []string{subnet}},
		})
		ginkgo.DeferCleanup(func() { vpcClient.DeleteSync(name) })

		var port fabricv1.VpcExternalPort
		framework.WaitUntil(2*time.Second, 2*time.Minute, func(_ context.Context) (bool, error) {
			for _, p := range vpcClient.Get(name).Status.ExternalPorts {
				if p.Subnet == subnet {
					port = p
				}
			}
			return port.IP != "" && port.MAC != "", nil
		}, "the VPC has the address of its external port")

		ginkgo.By("Reaching the port over the physical network")
		pod := framework.MakePod(f.Namespace.Name, "client", nil, nil, f.FabricImage, []string{"sleep", "infinity"}, nil)
		pod = f.PodClient().CreateSync(pod)
		address, _, _ := strings.Cut(port.IP, ",")
		framework.WaitUntil(2*time.Second, time.Minute, func(_ context.Context) (bool, error) {
			_, err := e2epodoutput.RunHostCmd(pod.Namespace, pod.Name, "ping -c 1 -W 1 "+address)
			return err == nil, nil
		}, "an answer of "+address)
	})
})

func routerPortsSubnet() string {
	ginkgo.GinkgoHelper()

	config, err := k8sframework.LoadConfig()
	framework.ExpectNoError(err)
	scheme, err := netapi.NewScheme()
	framework.ExpectNoError(err)
	c, err := client.New(config, client.Options{Scheme: scheme})
	framework.ExpectNoError(err)

	external := &netv1.ExternalNetwork{}
	framework.WaitUntil(2*time.Second, time.Minute, func(ctx context.Context) (bool, error) {
		err := c.Get(ctx, client.ObjectKey{Name: routerPortsExternalNetwork}, external)
		return err == nil && external.Status.OVNName != "", nil
	}, "the ExternalNetwork of the suite has its subnet")
	return external.Status.OVNName
}
