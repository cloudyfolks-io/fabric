// The specs of fabric-api-13: the targets and the internal frontend of a LoadBalancer.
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

// The member is checked every lbTargetsInterval seconds and leaves after lbTargetsFailures
// checks without an answer within as long.
const (
	lbTargetsInterval = 2
	lbTargetsFailures = 2
)

var _ = framework.Describe("[group:network] load balancer targets", func() {
	f := framework.NewDefaultFramework("network-lb-targets")

	framework.ConformanceIt("should serve an internal address to another Subnet and take a dead member out", func(_ context.Context) {
		ns := f.Namespace.Name
		apply := func(manifest string) {
			e2ekubectl.RunKubectlOrDieInput(ns, manifest, "apply", "-f", "-")
		}
		field := func(object, path string) string {
			return e2ekubectl.RunKubectlOrDie(ns, "get", object, "-o", "jsonpath={"+path+"}")
		}
		ready := func(object string) {
			e2ekubectl.RunKubectlOrDie(ns, "wait", "--for=condition=Ready", "--timeout=2m", object)
		}
		pod := func(name, subnet, labels, command string) {
			apply(fmt.Sprintf(`apiVersion: v1
kind: Pod
metadata:
  name: %s
  labels: {%s}
  annotations: {fabric.cloudyfolks.io/logical_switch: %q}
spec:
  containers: [{name: c, image: %q, command: ["sh", "-c", %q]}]
`, name, labels, subnet, framework.AgnhostImage, command))
		}

		ginkgo.By("Creating a Network with two Subnets")
		apply(`apiVersion: network.cloudyfolks.io/v1
kind: Network
metadata: {name: targets}
spec: {cidrs: ["10.213.0.0/16"]}
---
apiVersion: network.cloudyfolks.io/v1
kind: Subnet
metadata: {name: servers}
spec: {networkRef: {name: targets}, cidrs: ["10.213.1.0/24"]}
---
apiVersion: network.cloudyfolks.io/v1
kind: Subnet
metadata: {name: clients}
spec: {networkRef: {name: targets}, cidrs: ["10.213.2.0/24"]}
`)
		ready("subnet.network.cloudyfolks.io/servers")
		ready("subnet.network.cloudyfolks.io/clients")
		servers := field("subnet.network.cloudyfolks.io/servers", ".status.ovnName")
		clients := field("subnet.network.cloudyfolks.io/clients", ".status.ovnName")

		members := []string{"web-0", "web-1"}
		for _, name := range members {
			// The pod stays when its server is killed, so it stays a member that does not answer.
			pod(name, servers, "app: web", "/agnhost netexec --http-port=8080; sleep infinity")
		}
		pod("near", servers, "", "sleep infinity")
		pod("far", clients, "", "sleep infinity")
		e2ekubectl.RunKubectlOrDie(ns, "wait", "--for=condition=Ready", "--timeout=2m", "pod", "--all")

		ginkgo.By("Creating an internal LoadBalancer")
		apply(fmt.Sprintf(`apiVersion: network.cloudyfolks.io/v1
kind: LoadBalancer
metadata: {name: web}
spec:
  frontend: {internal: {subnetRef: {name: servers}}}
  listeners:
  - port: 80
    targetPort: 8080
    targets: {selector: {matchLabels: {app: web}}}
    healthCheck: {intervalSeconds: %[1]d, timeoutSeconds: %[1]d, successThreshold: 1, failureThreshold: %[2]d}
`, lbTargetsInterval, lbTargetsFailures))
		ready("loadbalancer.network.cloudyfolks.io/web")
		address := field("loadbalancer.network.cloudyfolks.io/web", ".status.address")
		gomega.Expect(address).To(gomega.HavePrefix("10.213.1."))

		counts := func() string {
			return field("loadbalancer.network.cloudyfolks.io/web", ".status.listeners[0].healthy") + "/" +
				field("loadbalancer.network.cloudyfolks.io/web", ".status.listeners[0].total")
		}
		gomega.Eventually(counts).WithTimeout(2 * time.Minute).Should(gomega.Equal("2/2"))

		ask := func(client string) (string, error) {
			out, err := e2ekubectl.RunKubectl(ns, "exec", client, "--", "curl", "-sS", "--max-time", "2", "http://"+address+"/hostname")
			return strings.TrimSpace(out), err
		}
		answered := func(client string) map[string]bool {
			names := map[string]bool{}
			for range 20 {
				name, err := ask(client)
				framework.ExpectNoError(err)
				names[name] = true
			}
			return names
		}

		ginkgo.By("Reaching every member from the Subnet of the address and from another one")
		for _, client := range []string{"near", "far"} {
			gomega.Expect(answered(client)).To(gomega.Equal(map[string]bool{"web-0": true, "web-1": true}), client)
		}

		ginkgo.By("Stopping the server of one member")
		e2ekubectl.RunKubectlOrDie(ns, "exec", "web-1", "--", "pkill", "agnhost")
		// Twice the failures that the check needs, and time to write the status.
		gomega.Eventually(counts).WithTimeout(2*lbTargetsFailures*2*lbTargetsInterval*time.Second + 30*time.Second).Should(gomega.Equal("1/2"))
		for _, client := range []string{"near", "far"} {
			gomega.Expect(answered(client)).To(gomega.Equal(map[string]bool{"web-0": true}), client)
		}
	})
})
