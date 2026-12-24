// The specs of fabric-api-22: the engine makes no Vip.
package network

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	e2ekubectl "k8s.io/kubernetes/test/e2e/framework/kubectl"

	"github.com/cloudyfolks-io/fabric/pkg/util"
	"github.com/cloudyfolks-io/fabric/test/e2e/framework"
)

var _ = ginkgo.Describe("[network] health check source", func() {
	f := framework.NewDefaultFramework("network-vip")

	ginkgo.It("probes a Service from an address recorded on the Subnet, without a Vip", func(_ context.Context) {
		ns := f.Namespace.Name
		e2ekubectl.RunKubectlOrDieInput(ns, fmt.Sprintf(`apiVersion: v1
kind: Pod
metadata:
  name: vip-backend
  labels: {app: vip-backend}
spec:
  containers: [{name: pause, image: %q}]
---
apiVersion: v1
kind: Service
metadata:
  name: vip-checked
  annotations:
    %s: 10.96.199.10
    %s: %s
    %s: %s
    %s: %s
spec:
  clusterIP: None
  selector: {app: vip-backend}
  ports: [{port: 80}]
`, framework.PauseImage,
			util.SwitchLBRuleVipsAnnotation,
			util.LogicalSwitchAnnotation, util.DefaultSubnet,
			util.LogicalRouterAnnotation, util.DefaultVpc,
			util.VpcAnnotation, util.DefaultVpc), "apply", "-f", "-")

		var source string
		gomega.Eventually(func() string {
			source = e2ekubectl.RunKubectlOrDie("", "get", "subnet", util.DefaultSubnet, "-o",
				`jsonpath={.metadata.annotations.fabric\.cloudyfolks\.io/health_check_source}`)
			return source
		}).WithTimeout(2 * time.Minute).ShouldNot(gomega.BeEmpty())

		gomega.Eventually(func() string {
			out, _, err := framework.NBExec("ovn-nbctl --format=csv --data=bare --no-heading --columns=ip_port_mappings list Load_Balancer")
			framework.ExpectNoError(err)
			return string(out)
		}).WithTimeout(2 * time.Minute).Should(gomega.ContainSubstring(":" + strings.Split(source, ",")[0]))

		vips := e2ekubectl.RunKubectlOrDie("", "get", "vips.fabric.cloudyfolks.io", util.DefaultSubnet, "--ignore-not-found", "-o", "name")
		gomega.Expect(vips).To(gomega.BeEmpty())
	})
})
