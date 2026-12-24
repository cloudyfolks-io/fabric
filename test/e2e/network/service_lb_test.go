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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	k8sframework "k8s.io/kubernetes/test/e2e/framework"
	e2epodoutput "k8s.io/kubernetes/test/e2e/framework/pod/output"
	"k8s.io/utils/ptr"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/util"
	"github.com/cloudyfolks-io/fabric/test/e2e/framework"
)

var _ = framework.SerialDescribe("[group:service-lb]", func() {
	f := framework.NewDefaultFramework("service-lb")

	framework.ConformanceIt("should give a loadbalancer service an address of an external network and keep it over a restart", func() {
		externalNetwork := serviceLBExternalNetwork()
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
		svc := framework.MakeService("lb-"+suffix, corev1.ServiceTypeLoadBalancer,
			map[string]string{util.LoadBalancerPoolAnnotation: externalNetwork.Name}, labels, ports, "")
		svc.Spec.LoadBalancerClass = ptr.To(util.LoadBalancerClass)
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

		ginkgo.By("Deleting the service")
		f.ServiceClient().DeleteSync(svc.Name)
	})
})

// serviceLBExternalNetwork returns an external network for addresses of the cluster, to
// which the default VPC is attached. It skips the spec without one.
func serviceLBExternalNetwork() netv1.ExternalNetwork {
	config, err := k8sframework.LoadConfig()
	framework.ExpectNoError(err)
	scheme := runtime.NewScheme()
	framework.ExpectNoError(netv1.AddToScheme(scheme))
	reader, err := ctrlclient.New(config, ctrlclient.Options{Scheme: scheme})
	framework.ExpectNoError(err)
	list := &netv1.ExternalNetworkList{}
	framework.ExpectNoError(reader.List(context.TODO(), list))
	for _, network := range list.Items {
		if network.Spec.Default && network.Status.OVNName != "" {
			return network
		}
	}
	ginkgo.Skip("there is no default external network")
	return netv1.ExternalNetwork{}
}
