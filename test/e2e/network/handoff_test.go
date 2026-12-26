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

// The workflow runs the base branch's binary against the candidate image.
// Exercise the same handoff on either side of the API change, including the
// interval in which the cluster serves both kinds. Prefer the public API.
var _ = framework.Describe("[group:network] address handoff", func() {
	f := framework.NewDefaultFramework("handoff")

	ginkgo.It("should move a reserved address to the second holder", func(ctx context.Context) {
		ns := f.Namespace.Name
		const address = "10.186.12.170"
		name := "handoff-" + framework.RandomSuffix()
		create := func(manifest string) {
			ginkgo.GinkgoHelper()
			e2ekubectl.RunKubectlOrDieInput(ns, manifest, "create", "-f", "-")
			ginkgo.DeferCleanup(func() {
				e2ekubectl.RunKubectlOrDieInput(ns, manifest, "delete", "-f", "-", "--ignore-not-found", "--timeout=2m")
			})
		}
		hasPublicAPI := e2ekubectl.RunKubectlOrDie("", "get", "crd", "privateips.network.cloudyfolks.io",
			"--ignore-not-found", "-o", "name") != ""
		attachment := name
		if hasPublicAPI {
			create(`apiVersion: network.cloudyfolks.io/v1
kind: Network
metadata: {name: handoff-net}
spec: {cidrs: ["10.186.12.0/24"]}`)
			create(`apiVersion: network.cloudyfolks.io/v1
kind: Subnet
metadata: {name: handoff}
spec: {networkRef: {name: handoff-net}, cidrs: ["10.186.12.0/24"]}`)
			e2ekubectl.RunKubectlOrDie(ns, "wait", "subnets.network.cloudyfolks.io/handoff", "--for=condition=Ready", "--timeout=2m")
			attachment = ns + "/handoff"
		} else {
			vpcName := "vpc-" + name
			f.VpcClient().CreateSync(framework.MakeVpc(vpcName, "", false, false, []string{ns}))
			ginkgo.DeferCleanup(f.VpcClient().DeleteSync, vpcName)
			f.SubnetClient().CreateSync(framework.MakeSubnet(name, "", "10.186.12.0/24", "", vpcName, "", nil, nil, []string{ns}))
			ginkgo.DeferCleanup(f.SubnetClient().DeleteSync, name)
			create(fmt.Sprintf(`apiVersion: fabric.cloudyfolks.io/v1
kind: Vip
metadata: {name: %s}
spec: {namespace: %s, subnet: %s, v4ip: %s}`, name, ns, name, address))
			e2ekubectl.RunKubectlOrDie("", "wait", "vips.fabric.cloudyfolks.io/"+name, "--for=jsonpath={.status.v4ip}="+address, "--timeout=2m")
		}

		macs := make(map[string]string)
		for _, pod := range []string{"first", "second", "probe", "nonholder"} {
			annotations := map[string]string{
				util.LogicalSwitchAnnotation:                                       attachment,
				fmt.Sprintf(util.PortSecurityAnnotationTemplate, util.OvnProvider): "true",
			}
			if !hasPublicAPI && (pod == "first" || pod == "second") {
				annotations[util.AAPsAnnotation] = name
			}
			p := framework.MakePrivilegedPod(ns, pod, nil, annotations, f.FabricImage, []string{"sleep", "infinity"}, nil)
			ginkgo.DeferCleanup(f.PodClient().DeleteSync, pod)
			p = f.PodClient().CreateSync(p)
			macs[pod] = strings.ToLower(p.Annotations[util.MacAddressAnnotation])
			framework.ExpectNotEmpty(macs[pod])
			framework.ExpectNotEqual(p.Status.PodIP, address)
		}
		framework.ExpectNotEqual(macs["first"], macs["second"])
		if hasPublicAPI {
			create(`apiVersion: network.cloudyfolks.io/v1
kind: PrivateIP
metadata: {name: handoff}
spec:
  subnetRef: {name: handoff}
  address: ` + address + `
  holders: [{kind: Pod, name: first}, {kind: Pod, name: second}]`)
			e2ekubectl.RunKubectlOrDie(ns, "wait", "privateips.network.cloudyfolks.io/handoff", "--for=condition=Ready", "--timeout=2m")
		}

		run := func(pod, cmd string) (string, error) {
			out, _, err := framework.ExecShellInPod(ctx, f, ns, pod, cmd)
			return out, err
		}
		for _, holder := range []string{"first", "second"} {
			ginkgo.By("Checking the MAC answering for " + address + " is that of " + holder)
			_, err := run(holder, "ip addr add "+address+"/32 dev eth0")
			framework.ExpectNoError(err)
			gomega.Eventually(func() string {
				// Repeat the announcement while OVN is converging. An unsolicited
				// announcement does not require the other guests to reply.
				_, _ = run(holder, "arping -c 1 -U -i eth0 -S "+address+" "+address)
				out, err := run("probe", "ip neigh flush to "+address+" && ping -c 1 -W 1 "+address+" >/dev/null && ip neigh show to "+address)
				if err != nil {
					return ""
				}
				return strings.ToLower(out)
			}, time.Minute, 2*time.Second).Should(gomega.ContainSubstring(macs[holder]))
			if holder == "first" {
				_, err = run(holder, "ip addr del "+address+"/32 dev eth0")
				framework.ExpectNoError(err)
			}
		}

		ginkgo.By("Checking that only the second holder can answer for the reserved address")
		_, err := run("nonholder", "ip addr add "+address+"/32 dev eth0")
		framework.ExpectNoError(err)
		framework.ExpectNotEqual(macs["second"], macs["nonholder"])
		for range 5 {
			// Inspect all replies. A single neighbor-cache entry can hide a second responder.
			_, _ = run("nonholder", "arping -c 1 -U -i eth0 -S "+address+" "+address)
			out, err := run("probe", "arping -c 3 -i eth0 "+address)
			framework.ExpectNoError(err)
			replies := strings.ToLower(out)
			gomega.Expect(replies).To(gomega.ContainSubstring(macs["second"]))
			gomega.Expect(replies).NotTo(gomega.ContainSubstring(macs["nonholder"]))
		}
	})
})
