// The spec of fabric-api-25: the move of engine objects to public objects.
package network

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	e2epodoutput "k8s.io/kubernetes/test/e2e/framework/pod/output"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netconvert"
	"github.com/cloudyfolks-io/fabric/pkg/util"
	"github.com/cloudyfolks-io/fabric/test/e2e/framework"
)

const netconvertPort = 8080

// netconvertDump writes the objects into a directory as an export does.
func netconvertDump(scheme *runtime.Scheme, objects ...client.Object) string {
	ginkgo.GinkgoHelper()
	dir := ginkgo.GinkgoT().TempDir()
	for i, obj := range objects {
		gvks, _, err := scheme.ObjectKinds(obj)
		framework.ExpectNoError(err)
		content, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
		framework.ExpectNoError(err)
		u := &unstructured.Unstructured{Object: content}
		u.SetGroupVersionKind(gvks[0])
		data, err := json.Marshal(u.Object)
		framework.ExpectNoError(err)
		framework.ExpectNoError(os.WriteFile(filepath.Join(dir, strconv.Itoa(i)+".json"), data, 0o600))
	}
	return dir
}

// stopController changes only the replica count. Replaying a Deployment after
// conversion would restore stale fields, including its resource version.
func stopController(f *framework.Framework) func() {
	ginkgo.GinkgoHelper()

	const name = "fabric-controller"
	deployments := f.DeploymentClientNS(framework.FabricNamespace)
	running := deployments.Get(name)
	replicas := *running.Spec.Replicas
	framework.ExpectTrue(replicas > 0, "the controller must be running before conversion")
	scale := func(n int32) {
		ginkgo.GinkgoHelper()
		current := deployments.Get(name)
		desired := current.DeepCopy()
		*desired.Spec.Replicas = n
		deployments.Patch(current, desired)
	}
	start := func() {
		scale(replicas)
		deployments.RolloutStatus(name)
	}
	ginkgo.DeferCleanup(start)
	scale(0)
	gomega.Eventually(func() (int, error) {
		pods, err := deployments.GetAllPods(running)
		if err != nil {
			return 0, err
		}
		return len(pods.Items), nil
	}).WithTimeout(3 * time.Minute).WithPolling(time.Second).Should(gomega.BeZero())
	return start
}

var _ = framework.SerialDescribe("[group:network] move of engine objects", func() {
	f := framework.NewDefaultFramework("network-netconvert")

	ginkgo.It("converts a Vpc with its Subnet while its pods keep their addresses and their traffic", func(ctx context.Context) {
		ns := f.Namespace.Name
		c := recordAdmin(f)

		ginkgo.By("Creating the objects of the engine")
		vpcName, subnetName := "netconvert-"+ns, ns+"-old"
		ginkgo.DeferCleanup(func() { f.VpcClient().DeleteSync(vpcName) })
		f.VpcClient().CreateSync(framework.MakeVpc(vpcName, "", false, false, []string{ns}))
		ginkgo.DeferCleanup(func() { f.SubnetClient().DeleteSync(subnetName) })
		f.SubnetClient().CreateSync(framework.MakeSubnet(subnetName, "", "10.213.0.0/24", "10.213.0.1", vpcName, util.OvnProvider, nil, nil, []string{ns}))
		network := &netv1.Network{}
		network.Namespace, network.Name = ns, vpcName
		converted := &netv1.Subnet{}
		converted.Namespace, converted.Name = ns, subnetName
		// Clean up in reverse order. A Subnet waits for its pods and a Network for
		// its Subnets. The records now belong to the public objects.
		ginkgo.DeferCleanup(func() { framework.DeleteNetSync(c, network) })
		ginkgo.DeferCleanup(func() { framework.DeleteNetSync(c, converted) })
		annotations := map[string]string{util.LogicalSwitchAnnotation: subnetName}
		ginkgo.DeferCleanup(func() { f.PodClient().DeleteSync("server") })
		ginkgo.DeferCleanup(func() { f.PodClient().DeleteSync("peer") })
		server := f.PodClient().CreateSync(framework.MakePod(ns, "server", nil, annotations, framework.AgnhostImage, nil,
			[]string{"netexec", "--http-port", strconv.Itoa(netconvertPort)}))
		peer := f.PodClient().CreateSync(framework.MakePod(ns, "peer", nil, annotations, framework.AgnhostImage, nil, []string{"pause"}))

		ginkgo.By("Keeping traffic running")
		url := "http://" + net.JoinHostPort(server.Status.PodIP, strconv.Itoa(netconvertPort)) + "/hostname"
		framework.ExpectEqual(curlFrom(fromPod(peer), server.Status.PodIP, netconvertPort, "hostname"), server.Name)
		e2epodoutput.RunHostCmdOrDie(ns, peer.Name, fmt.Sprintf(
			"nohup sh -c 'while true; do curl -s -m 1 %s >/dev/null && echo >>/tmp/passed || echo >>/tmp/lost; sleep 0.2; done' >/dev/null 2>&1 &", url,
		))
		count := func(file string) int {
			out := e2epodoutput.RunHostCmdOrDie(ns, peer.Name, "touch "+file+"; wc -l <"+file)
			n, err := strconv.Atoi(strings.TrimSpace(out))
			framework.ExpectNoError(err)
			return n
		}

		ginkgo.By("Stopping fabric-controller")
		start := stopController(f)

		ginkgo.By("Converting and applying")
		namespace := &corev1.Namespace{}
		framework.ExpectNoError(c.Get(ctx, client.ObjectKey{Name: ns}, namespace))
		vpc, subnet := f.VpcClient().Get(vpcName), f.SubnetClient().Get(subnetName)
		var pods corev1.PodList
		framework.ExpectNoError(c.List(ctx, &pods, client.InNamespace(ns)))
		objects := []client.Object{namespace, vpc, subnet}
		for i := range pods.Items {
			objects = append(objects, &pods.Items[i])
		}
		dump, err := netconvert.ReadDump(netconvertDump(c.Scheme(), objects...))
		framework.ExpectNoError(err)
		plan, err := netconvert.Convert(dump, netconvert.Options{})
		framework.ExpectNoError(err)
		framework.ExpectEmpty(plan.Report.Blocked)
		dir := filepath.Join(ginkgo.GinkgoT().TempDir(), "plan")
		framework.ExpectNoError(plan.Write(dir))
		files, err := netconvert.ReadPlan(dir)
		framework.ExpectNoError(err)
		done, err := netconvert.Apply(ctx, c, files, netconvert.ApplyOptions{})
		framework.ExpectNoError(err)
		framework.ExpectEqual(done.Created, len(files.Objects))

		ginkgo.By("Starting fabric-controller again")
		before := count("/tmp/passed")
		start()
		framework.WaitNetReady(c, network, &network.Status.Status)
		framework.WaitNetReady(c, converted, &converted.Status.Status)

		ginkgo.By("Checking that nothing moved")
		for _, old := range []*corev1.Pod{server, peer} {
			have := f.PodClient().GetPod(old.Name)
			framework.ExpectEqual(have.Status.PodIP, old.Status.PodIP)
		}
		framework.ExpectEqual(f.SubnetClient().Get(subnetName).Spec.CIDRBlock, subnet.Spec.CIDRBlock)
		ginkgo.DeferCleanup(func() { f.PodClient().DeleteSync("later") })
		later := f.PodClient().CreateSync(framework.MakePod(ns, "later", nil, annotations, framework.AgnhostImage, nil, []string{"pause"}))
		e2epodoutput.RunHostCmdOrDie(ns, later.Name, "curl -s -m 5 "+url)
		gomega.Eventually(func() int { return count("/tmp/passed") }).WithTimeout(time.Minute).Should(gomega.BeNumerically(">", before))
		framework.ExpectEqual(count("/tmp/lost"), 0, "requests were lost during the move")
	})
})
