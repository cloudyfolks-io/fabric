package network

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"slices"
	"strings"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/util/retry"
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
		backend = f.PodClient().CreateSync(backend)
		client := framework.MakePod(namespace, "client-"+suffix, nil, nil, framework.AgnhostImage, nil, []string{"pause"})
		_ = f.PodClient().CreateSync(client)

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
			vips, err := serviceLBVIPs(lb)
			if err != nil {
				return false, err
			}
			_, found := vips[net.JoinHostPort(excluded, "80")]
			framework.ExpectFalse(found, "excluded address %s was installed on %s", excluded, lb)
			return vips[net.JoinHostPort(denied.Spec.ClusterIP, "80")] == net.JoinHostPort(backend.Status.PodIP, "80"), nil
		}, "only the allocated ClusterIP is served")

		ginkgo.By("Allocating a public address for a second Service")
		svc := framework.MakeService("lb-"+suffix, corev1.ServiceTypeLoadBalancer, map[string]string{
			util.LoadBalancerPoolAnnotation:     externalNetwork.Name,
			util.LoadBalancerSharedIPAnnotation: suffix,
		}, labels, ports, "")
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
		serviceLBCheckSharing(f, lb, current, backend)
		framework.WaitUntil(time.Second, time.Minute, func(context.Context) (bool, error) {
			vips, err := serviceLBVIPs(lb)
			_, held := vips[net.JoinHostPort(vip, "8080")]
			return !held, err
		}, "deleting the second Service releases its last accepted listener")
		framework.WaitUntil(2*time.Second, 2*time.Minute, reaches, "the original listener still reaches its own backend")

		ginkgo.By("Replacing ingress as a second controller without transferring the old allocation")
		services := f.ClientSet.CoreV1().Services(namespace)
		framework.ExpectNoError(retry.RetryOnConflict(retry.DefaultRetry, func() error {
			latest, err := services.Get(context.TODO(), svc.Name, metav1.GetOptions{})
			if err != nil {
				return err
			}
			latest.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{IP: excluded}}
			_, err = services.UpdateStatus(context.TODO(), latest, metav1.UpdateOptions{})
			return err
		}))
		f.ServiceClient().WaitUntil(svc.Name, func(s *corev1.Service) (bool, error) {
			return meta.FindStatusCondition(s.Status.Conditions, "fabric.cloudyfolks.io/LoadBalancerAllocated") == nil &&
				len(s.Status.LoadBalancer.Ingress) == 1 && s.Status.LoadBalancer.Ingress[0].IP == excluded, nil
		}, "the foreign ingress survives withdrawal", time.Second, time.Minute)
		framework.WaitUntil(time.Second, time.Minute, func(context.Context) (bool, error) {
			vips, err := serviceLBVIPs(lb)
			if err != nil {
				return false, err
			}
			_, old := vips[net.JoinHostPort(vip, "80")]
			_, foreign := vips[net.JoinHostPort(excluded, "80")]
			return !old && !foreign && vips[net.JoinHostPort(svc.Spec.ClusterIP, "80")] == net.JoinHostPort(backend.Status.PodIP, "80"), nil
		}, "only the original ClusterIP remains in OVN")
	})
})

func serviceLBVIPs(lb string) (map[any]any, error) {
	out, _, err := framework.NBExec("ovn-nbctl", "--format=json", "--columns=vips", "list", "Load_Balancer", lb)
	if err != nil {
		return nil, err
	}
	var result struct {
		Data [][]ovsdb.OvsMap `json:"data"`
	}
	if err := json.Unmarshal(out, &result); err != nil {
		return nil, err
	}
	if len(result.Data) != 1 || len(result.Data[0]) != 1 {
		return nil, fmt.Errorf("expected a single VIP map for %s", lb)
	}
	return result.Data[0][0].GoMap, nil
}

func serviceLBCheckSharing(f *framework.Framework, lb string, first *corev1.Service, backend *corev1.Pod) {
	ginkgo.GinkgoHelper()
	ginkgo.By("Sharing the address on a second listener")
	vip := first.Status.LoadBalancer.Ingress[0].IP
	suffix := first.Annotations[util.LoadBalancerSharedIPAnnotation]
	ports := []corev1.ServicePort{{Name: "http", Port: 8080, TargetPort: intstr.FromInt32(80), Protocol: corev1.ProtocolTCP}}
	second := framework.MakeService("shared-"+suffix, corev1.ServiceTypeLoadBalancer, map[string]string{
		util.LoadBalancerPoolAnnotation:     first.Annotations[util.LoadBalancerPoolAnnotation],
		util.LoadBalancerSharedIPAnnotation: suffix,
		util.ServiceHealthCheck:             "false",
	}, first.Spec.Selector, ports, "")
	second.Spec.LoadBalancerClass = ptr.To(util.LoadBalancerClass)
	services := f.ServiceClient()
	second = services.CreateSync(second, func(s *corev1.Service) (bool, error) {
		return len(s.Status.LoadBalancer.Ingress) > 0 && s.Status.LoadBalancer.Ingress[0].IP == vip, nil
	}, "both Services have the same external address")
	defer services.DeleteSync(second.Name)
	original := net.JoinHostPort(backend.Status.PodIP, "80")
	framework.WaitUntil(time.Second, time.Minute, func(context.Context) (bool, error) {
		vips, err := serviceLBVIPs(lb)
		return vips[net.JoinHostPort(vip, "8080")] == original, err
	}, "the second listener has a backend")

	ginkgo.By("Refusing a conflicting port edit while the new backend still serves its ClusterIP")
	labels := map[string]string{"app": "different-" + suffix}
	other := f.PodClient().CreateSync(framework.MakePod(f.Namespace.Name, "different-"+suffix, labels, nil,
		framework.AgnhostImage, nil, []string{"netexec", "--http-port", "80"}))
	changed := second.DeepCopy()
	changed.Spec.Selector = labels
	changed.Spec.Ports[0].Port = 80
	services.Patch(second, changed)
	refused := services.WaitUntil(second.Name, func(s *corev1.Service) (bool, error) {
		ready := meta.FindStatusCondition(s.Status.Conditions, "fabric.cloudyfolks.io/LoadBalancerReady")
		return ready != nil && ready.Status == metav1.ConditionFalse && ready.Reason == "PortConflict", nil
	}, "the shared listener conflicts", time.Second, time.Minute)
	framework.WaitUntil(time.Second, time.Minute, func(context.Context) (bool, error) {
		vips, err := serviceLBVIPs(lb)
		if err != nil {
			return false, err
		}
		framework.ExpectEqual(vips[net.JoinHostPort(vip, "80")], original, "the conflicting port must not receive the new backend")
		_, stale := vips[net.JoinHostPort(vip, "8080")]
		return !stale && vips[net.JoinHostPort(second.Spec.ClusterIP, "80")] == net.JoinHostPort(other.Status.PodIP, "80"), nil
	}, "the original listener is isolated and the removed port no longer forwards to the old backend")

	ginkgo.By("Restoring the second Service on its own listener")
	restored := refused.DeepCopy()
	restored.Spec.Ports[0].Port = 8080
	services.Patch(refused, restored)
	framework.WaitUntil(time.Second, time.Minute, func(context.Context) (bool, error) {
		vips, err := serviceLBVIPs(lb)
		if err != nil {
			return false, err
		}
		framework.ExpectEqual(vips[net.JoinHostPort(vip, "80")], original)
		return vips[net.JoinHostPort(vip, "8080")] == net.JoinHostPort(other.Status.PodIP, "80"), nil
	}, "both listeners reach their own backends before deletion")
}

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
