// The specs of fabric-api-9: the rows of public objects. They expect the default
// ExternalNetwork of the suite.
package network

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	e2ekubectl "k8s.io/kubernetes/test/e2e/framework/kubectl"

	"github.com/cloudyfolks-io/fabric/test/e2e/framework"
)

// programNATRows returns the NAT rows of an address with everything a change would show in.
func programNATRows(address string) string {
	out, _, err := framework.NBExec("ovn-nbctl --format=csv --data=bare --no-heading --columns=_uuid,type,external_ip,logical_ip,logical_port,external_ids find NAT external_ip=" + address)
	framework.ExpectNoError(err)
	return strings.TrimSpace(string(out))
}

var _ = framework.SerialDescribe("[group:network] rows of public objects", func() {
	f := framework.NewDefaultFramework("network-program")

	ginkgo.It("keeps the NAT row of an ElasticIP over a restart of fabric-controller", func(_ context.Context) {
		ns := f.Namespace.Name
		apply := func(manifest string) {
			e2ekubectl.RunKubectlOrDieInput(ns, manifest, "apply", "-f", "-")
		}
		field := func(object, path string) string {
			return e2ekubectl.RunKubectlOrDie(ns, "get", object, "-o", "jsonpath={"+path+"}")
		}

		ginkgo.By("Creating a Network with a Subnet")
		apply(`apiVersion: network.cloudyfolks.io/v1
kind: Network
metadata: {name: program}
spec: {cidrs: ["10.90.0.0/16"]}
---
apiVersion: network.cloudyfolks.io/v1
kind: Subnet
metadata: {name: program}
spec: {networkRef: {name: program}, cidrs: ["10.90.0.0/24"]}
`)
		var attach string
		gomega.Eventually(func() string {
			attach = field("subnet.network.cloudyfolks.io/program", ".status.ovnName")
			return attach
		}).WithTimeout(2 * time.Minute).ShouldNot(gomega.BeEmpty())

		ginkgo.By("Giving a pod an ElasticIP")
		apply(fmt.Sprintf(`apiVersion: v1
kind: Pod
metadata:
  name: program
  annotations: {fabric.cloudyfolks.io/logical_switch: %q}
spec:
  containers: [{name: pause, image: %q}]
---
apiVersion: network.cloudyfolks.io/v1
kind: ElasticIP
metadata: {name: program}
spec: {target: {kind: Pod, name: program}}
`, attach, framework.PauseImage))
		e2ekubectl.RunKubectlOrDie(ns, "wait", "--for=condition=Ready", "--timeout=2m", "elasticip.network.cloudyfolks.io/program")
		address := field("elasticip.network.cloudyfolks.io/program", ".status.addresses[0]")
		before := programNATRows(address)
		gomega.Expect(before).To(gomega.ContainSubstring("network.cloudyfolks.io/owner=program/ElasticIP/" + ns + "/program/"))

		ginkgo.By("Restarting fabric-controller")
		deployments := f.DeploymentClientNS(framework.FabricNamespace)
		deployments.RestartSync(deployments.Get("fabric-controller"))

		gomega.Consistently(func() string { return programNATRows(address) }).WithTimeout(time.Minute).WithPolling(5 * time.Second).Should(gomega.Equal(before))
	})
})
