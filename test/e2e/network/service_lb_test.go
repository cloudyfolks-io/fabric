package network

import (
	"context"
	"fmt"
	"net"
	"slices"
	"strings"
	"time"

	"github.com/onsi/ginkgo/v2"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	e2epodoutput "k8s.io/kubernetes/test/e2e/framework/pod/output"
	"k8s.io/utils/ptr"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/util"
	"github.com/cloudyfolks-io/fabric/test/e2e/framework"
)

var _ = framework.SerialDescribe("[group:service-lb]", func() {
	f := framework.NewDefaultFramework("service-lb")

	framework.ConformanceIt("should give a loadbalancer service an address of an external network and keep it over a restart", func() {
		externalNetwork := externalNetworkSpecWaitReady(framework.NewNetClient(), externalNetworkName)
		serviceLBAttachRouter(f, externalNetwork.Status.OVNName)
		namespace := f.Namespace.Name
		suffix := framework.RandomSuffix()
		labels := map[string]string{"app": "backend-" + suffix}

		ginkgo.By("Creating a backend and a client in the default network")
		backend := framework.MakePod(namespace, "backend-"+suffix, labels, nil, framework.AgnhostImage, nil,
			[]string{"netexec", "--http-port", "80"})
		_ = f.PodClient().CreateSync(backend)
		client := framework.MakePod(namespace, "client-"+suffix, nil, nil, framework.AgnhostImage, nil, []string{"pause"})
		_ = f.PodClient().CreateSync(client)

		ginkgo.By("Creating a service on external network " + externalNetwork.Name)
		ports := []corev1.ServicePort{{Name: "http", Port: 80, TargetPort: intstr.FromInt32(80), Protocol: corev1.ProtocolTCP}}
		ginkgo.By("Checking that a refused address cannot be installed by a VIP annotation")
		framework.ExpectNotEmpty(externalNetwork.Spec.ExcludeIPs)
		excluded := externalNetwork.Spec.ExcludeIPs[0]
		denied := framework.MakeService("refused-"+suffix, corev1.ServiceTypeLoadBalancer, map[string]string{
			util.LoadBalancerPoolAnnotation: externalNetwork.Name,
			util.LoadBalancerIPsAnnotation:  excluded,
			util.RouterLBRuleVipsAnnotation: excluded,
		}, labels, ports, "")
		denied.Spec.LoadBalancerClass = ptr.To(util.LoadBalancerClass)
		ginkgo.DeferCleanup(func() { f.ServiceClient().DeleteSync(denied.Name) })
		denied = f.ServiceClient().CreateSync(denied, func(s *corev1.Service) (bool, error) {
			condition := meta.FindStatusCondition(s.Status.Conditions, "fabric.cloudyfolks.io/LoadBalancerReady")
			return condition != nil && condition.Status == metav1.ConditionFalse && condition.Reason == "AllocationFailed", nil
		}, "the external address is excluded")
		framework.ExpectEmpty(denied.Status.LoadBalancer.Ingress)
		lb := f.VpcClient().Get(util.DefaultVpc).Status.TCPLoadBalancer
		framework.ExpectNotEmpty(lb)
		// Seeing the ClusterIP backed by the Pod proves the endpoint writer
		// has run. Check the same OVN snapshot for the excluded frontend.
		framework.WaitUntil(time.Second, 2*time.Minute, func(context.Context) (bool, error) {
			out, _, err := framework.NBExec("ovn-nbctl", "get", "Load_Balancer", lb, "vips")
			if err != nil {
				return false, err
			}
			vips := string(out)
			if strings.Contains(vips, fmt.Sprintf("%q", net.JoinHostPort(excluded, "80"))) {
				return false, fmt.Errorf("excluded address %s was installed on %s", excluded, lb)
			}
			return strings.Contains(vips, fmt.Sprintf("%q", net.JoinHostPort(denied.Spec.ClusterIP, "80"))), nil
		}, "only the allocated ClusterIP is served")

		ginkgo.By("Allocating a public address for a second Service")
		svc := framework.MakeService("lb-"+suffix, corev1.ServiceTypeLoadBalancer,
			map[string]string{util.LoadBalancerPoolAnnotation: externalNetwork.Name}, labels, ports, "")
		svc.Spec.LoadBalancerClass = ptr.To(util.LoadBalancerClass)
		ginkgo.DeferCleanup(func() { f.ServiceClient().DeleteSync(svc.Name) })
		svc = f.ServiceClient().CreateSync(svc, func(s *corev1.Service) (bool, error) {
			return len(s.Status.LoadBalancer.Ingress) != 0, nil
		}, "the service has an address")

		vip := svc.Status.LoadBalancer.Ingress[0].IP
		framework.ExpectTrue(util.CIDRContainIP(strings.Join(externalNetwork.Spec.CIDRs, ","), vip),
			"address "+vip+" is not of the external network")
		curl := fmt.Sprintf("curl -q -s --connect-timeout 2 http://%s/hostname", net.JoinHostPort(vip, "80"))
		reaches := func(_ context.Context) (bool, error) {
			output, err := e2epodoutput.RunHostCmd(namespace, client.Name, curl)
			return err == nil && strings.TrimSpace(output) == backend.Name, nil
		}
		framework.WaitUntil(2*time.Second, 2*time.Minute, reaches, "the address answers")

		ginkgo.By("Restarting fabric-controller")
		deployments := f.DeploymentClientNS(framework.FabricNamespace)
		deployments.RestartSync(deployments.Get("fabric-controller"))

		ginkgo.By("Verifying that the service keeps its address")
		current, err := f.ClientSet.CoreV1().Services(namespace).Get(context.TODO(), svc.Name, metav1.GetOptions{})
		framework.ExpectNoError(err)
		framework.ExpectTrue(slices.ContainsFunc(current.Status.LoadBalancer.Ingress, func(i corev1.LoadBalancerIngress) bool {
			return i.IP == vip
		}), "the address changed")
		framework.WaitUntil(2*time.Second, 2*time.Minute, reaches, "the address answers after the restart")
	})
})

// The service advertises its L2 address through a port of the cluster router.
// A fresh kind installation has no port on the network that the suite adds.
func serviceLBAttachRouter(f *framework.Framework, subnet string) {
	ginkgo.GinkgoHelper()
	_ = recordAdmin(f)
	vpcs := f.VpcClient()
	before := vpcs.Get(util.DefaultVpc)
	desired := before.DeepCopy()
	desired.Spec.EnableExternal = true
	if !slices.Contains(desired.Spec.ExtraExternalSubnets, subnet) {
		desired.Spec.ExtraExternalSubnets = append(desired.Spec.ExtraExternalSubnets, subnet)
	}
	connected := func() bool {
		return slices.ContainsFunc(vpcs.Get(util.DefaultVpc).Status.ExternalPorts, func(port fabricv1.VpcExternalPort) bool {
			return port.Subnet == subnet && port.IP != ""
		})
	}
	wasConnected := connected()
	ginkgo.DeferCleanup(func() {
		vpcs.Patch(desired, before)
		framework.WaitUntil(time.Second, 2*time.Minute, func(context.Context) (bool, error) {
			return connected() == wasConnected, nil
		}, "the cluster router has its original ports")
	})
	vpcs.Patch(before, desired)
	framework.WaitUntil(time.Second, 2*time.Minute, func(context.Context) (bool, error) {
		return connected(), nil
	}, "the cluster router has a port on "+subnet)
}
