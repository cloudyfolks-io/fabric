package network

import (
	"fmt"
	"strings"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"

	"github.com/cloudyfolks-io/fabric/pkg/util"
	"github.com/cloudyfolks-io/fabric/test/e2e/framework"
)

var _ = framework.Describe("[group:network] health check source", func() {
	f := framework.NewDefaultFramework("network-health-check")

	ginkgo.It("probes a Service backend from the address recorded on its Subnet", func() {
		ns := f.Namespace.Name
		labels := map[string]string{"app": "vip-backend"}
		service := framework.MakeService("vip-checked", corev1.ServiceTypeClusterIP, map[string]string{
			util.LogicalSwitchAnnotation: util.DefaultSubnet,
			util.LogicalRouterAnnotation: util.DefaultVpc,
			util.VpcAnnotation:           util.DefaultVpc,
		}, labels, []corev1.ServicePort{{Name: "http", Port: 80}}, corev1.ServiceAffinityNone)
		// Check the VIP Kubernetes assigned. An annotation on a new headless
		// Service cannot establish ownership of an arbitrary frontend.
		service = f.ServiceClient().Create(service)
		checked := service.DeepCopy()
		checked.Annotations[util.SwitchLBRuleVipsAnnotation] = service.Spec.ClusterIP
		f.ServiceClient().Patch(service, checked)
		pod := f.PodClient().CreateSync(framework.MakePod(ns, "vip-backend", labels, nil,
			framework.AgnhostImage, nil, []string{"netexec", "--http-port=80"}))

		var source string
		gomega.Eventually(func() string {
			record := f.SubnetClient().Get(util.DefaultSubnet)
			source, _, _ = strings.Cut(record.Annotations[util.HealthCheckSourceAnnotation], ",")
			return source
		}).WithTimeout(2 * time.Minute).WithPolling(time.Second).ShouldNot(gomega.BeEmpty())

		// Other Services share this source. Check this backend's mapping on its own row.
		lb := f.VpcClient().Get(util.DefaultVpc).Status.TCPLoadBalancer
		framework.ExpectNotEmpty(lb)
		want := fmt.Sprintf(util.HealthCheckNamedVipTemplate, pod.Name+"."+ns, source)
		gomega.Eventually(func() (string, error) {
			out, _, err := framework.NBExec("ovn-nbctl", "--if-exists", "get", "Load_Balancer", lb,
				fmt.Sprintf(`'ip_port_mappings:"%s"'`, pod.Status.PodIP))
			return strings.Trim(strings.TrimSpace(string(out)), `"`), err
		}).WithTimeout(2 * time.Minute).WithPolling(time.Second).Should(gomega.Equal(want))
	})
})
