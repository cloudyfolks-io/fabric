package switch_lb_rule

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/onsi/ginkgo/v2"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	e2epodoutput "k8s.io/kubernetes/test/e2e/framework/pod/output"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/request"
	"github.com/cloudyfolks-io/fabric/pkg/util"
	"github.com/cloudyfolks-io/fabric/test/e2e/framework"
)

func generateSwitchLBRuleName(ruleName string) string {
	return "lr-" + ruleName
}

func generateServiceName(slrName string) string {
	return "slr-" + slrName
}

func generateVpcName(name string) string {
	return "vpc-" + name
}

func generateSubnetName(name string) string {
	return "subnet-" + name
}

func curlSvc(f *framework.Framework, clientPodName, vip string, port int32) {
	ginkgo.GinkgoHelper()
	cmd := "curl -q -s --connect-timeout 5 --max-time 5 " + util.JoinHostPort(vip, port)
	ginkgo.By(fmt.Sprintf(`Executing %q in pod %s/%s`, cmd, f.Namespace.Name, clientPodName))
	framework.WaitUntil(time.Second, 30*time.Second, func(_ context.Context) (bool, error) {
		_, err := e2epodoutput.RunHostCmd(f.Namespace.Name, clientPodName, cmd)
		return err == nil, nil
	}, fmt.Sprintf("%s:%d is reachable", vip, port))
}

func isMultusInstalled(f *framework.Framework) bool {
	_, err := f.ExtClientSet.ApiextensionsV1().CustomResourceDefinitions().Get(context.TODO(), "network-attachment-definitions.k8s.cni.cncf.io", metav1.GetOptions{})
	return err == nil
}

var _ = framework.Describe("[group:slr]", func() {
	f := framework.NewDefaultFramework("slr")

	var (
		switchLBRuleClient *framework.SwitchLBRuleClient
		endpointsClient    *framework.EndpointsClient
		serviceClient      *framework.ServiceClient
		stsClient          *framework.StatefulSetClient
		podClient          *framework.PodClient
		subnetClient       *framework.SubnetClient
		vpcClient          *framework.VpcClient
		nadClient          *framework.NetworkAttachmentDefinitionClient

		namespaceName, suffix                     string
		vpcName, subnetName, clientPodName, label string
		stsName, stsSvcName                       string
		selSlrName, selSvcName                    string
		epSlrName, epSvcName                      string
		nadName                                   string
		loadBalancerName                          string
		loadBalancerCreated                       bool
		overlaySubnetCidr, vip                    string
		failureDiagnostics                        func()
		secondaryVIPNames                         []string

		frontPort, selSlrFrontPort, epSlrFrontPort, backendPort int32
	)

	ginkgo.BeforeEach(func() {
		switchLBRuleClient = f.SwitchLBRuleClient()
		endpointsClient = f.EndpointClient()
		serviceClient = f.ServiceClient()
		stsClient = f.StatefulSetClient()
		podClient = f.PodClient()
		subnetClient = f.SubnetClient()
		vpcClient = f.VpcClient()
		nadClient = f.NetworkAttachmentDefinitionClient()
		suffix = framework.RandomSuffix()
		namespaceName = f.Namespace.Name
		selSlrName = "sel-" + generateSwitchLBRuleName(suffix)
		selSvcName = generateServiceName(selSlrName)
		epSlrName = "ep-" + generateSwitchLBRuleName(suffix)
		epSvcName = generateServiceName(epSlrName)
		stsName = "sts-" + suffix
		stsSvcName = stsName
		label = "slr-" + suffix
		clientPodName = "client-" + suffix
		subnetName = generateSubnetName(suffix)
		nadName = subnetName
		loadBalancerName = "test-" + suffix
		loadBalancerCreated = false
		failureDiagnostics = nil
		secondaryVIPNames = nil
		vpcName = generateVpcName(suffix)
		frontPort = 8090
		selSlrFrontPort = 8091
		epSlrFrontPort = 8092
		backendPort = 80
		vip = ""
		overlaySubnetCidr = framework.RandomCIDR(f.ClusterIPFamily)
		ginkgo.By("Creating custom vpc")
		vpc := framework.MakeVpc(vpcName, "", false, false, []string{namespaceName})
		_ = vpcClient.CreateSync(vpc)
	})

	ginkgo.JustAfterEach(func() {
		if ginkgo.CurrentSpecReport().Failed() && failureDiagnostics != nil {
			failureDiagnostics()
		}
	})

	ginkgo.AfterEach(func() {
		for _, name := range secondaryVIPNames {
			f.VipClient().DeleteSync(name)
		}
		if loadBalancerCreated {
			ginkgo.By("Deleting load balancer " + loadBalancerName)
			err := f.FabricClientSet.FabricV1().LoadBalancers().Delete(context.Background(), loadBalancerName, metav1.DeleteOptions{})
			if err != nil && !k8serrors.IsNotFound(err) {
				framework.ExpectNoError(err)
			}
			framework.ExpectNoError(switchLBRuleClient.WaitToDisappear("flb-"+loadBalancerName, 0, 2*time.Minute))
		}
		ginkgo.By("Deleting client pod " + clientPodName)
		podClient.DeleteGracefully(clientPodName)
		ginkgo.By("Deleting statefulset " + stsName)
		stsClient.Delete(stsName)
		ginkgo.By("Deleting switch-lb-rule " + selSlrName)
		switchLBRuleClient.Delete(selSlrName)
		ginkgo.By("Deleting switch-lb-rule " + epSlrName)
		switchLBRuleClient.Delete(epSlrName)
		ginkgo.By("Deleting service " + stsSvcName)
		serviceClient.Delete(stsSvcName)
		ginkgo.By("Deleting network attachment definition " + nadName)
		nadClient.Delete(nadName)

		podClient.WaitForNotFound(clientPodName)
		framework.ExpectNoError(stsClient.WaitToDisappear(stsName, 0, 2*time.Minute))
		framework.ExpectNoError(switchLBRuleClient.WaitToDisappear(selSlrName, 0, 2*time.Minute))
		framework.ExpectNoError(switchLBRuleClient.WaitToDisappear(epSlrName, 0, 2*time.Minute))
		framework.ExpectNoError(serviceClient.WaitToDisappear(stsSvcName, 0, 2*time.Minute))

		ginkgo.By("Deleting subnet " + subnetName)
		subnetClient.DeleteSync(subnetName)

		ginkgo.By("Deleting vpc " + vpcName)
		vpcClient.DeleteSync(vpcName)
	})

	ginkgo.DescribeTable("Test SLR connectivity", ginkgo.Label("Conformance"), func(customProvider bool) {
		f.SkipVersionPriorTo(1, 12, "This feature was introduced in v1.12")

		var provider string
		annotations := make(map[string]string)

		if customProvider {
			f.SkipVersionPriorTo(1, 15, "This feature was introduced in v1.15")

			if !isMultusInstalled(f) {
				ginkgo.Skip("Multus must be activated to run the SLR tests with custom providers")
			}

			provider = fmt.Sprintf("%s.%s.%s", subnetName, f.Namespace.Name, util.OvnProvider)
			annotations[fmt.Sprintf(util.LogicalSwitchAnnotationTemplate, provider)] = subnetName
			annotations[util.DefaultNetworkAnnotation] = fmt.Sprintf("%s/%s", f.Namespace.Name, nadName)
		} else {
			annotations[util.LogicalSwitchAnnotation] = subnetName
		}

		ginkgo.By("Creating custom overlay subnet")

		overlaySubnet := framework.MakeSubnet(subnetName, "", overlaySubnetCidr, "", vpcName, provider, nil, nil, nil)
		_ = subnetClient.CreateSync(overlaySubnet)

		if customProvider {
			nad := framework.MakeOVNNetworkAttachmentDefinition(subnetName, f.Namespace.Namespace, provider, []request.Route{})
			nadClient.Create(nad)
		}

		ginkgo.By("Creating client pod " + clientPodName)
		newClientPod := framework.MakePod(namespaceName, clientPodName, nil, annotations, framework.AgnhostImage, nil, nil)
		podClient.CreateSync(newClientPod)

		ginkgo.By("1. Creating sts svc with slr")
		var (
			clientPod             *corev1.Pod
			err                   error
			stsSvc, selSvc, epSvc *corev1.Service
			selSlrEps, epSlrEps   *corev1.Endpoints
		)
		replicas := 1
		labels := map[string]string{"app": label}
		ginkgo.By("Creating statefulset " + stsName + " with subnet " + subnetName)
		sts := framework.MakeStatefulSet(stsName, stsSvcName, int32(replicas), labels, framework.AgnhostImage)
		ginkgo.By("Creating sts " + stsName)

		sts.Spec.Template.Annotations = annotations

		portStr := strconv.Itoa(80)
		webServerCmd := []string{"/agnhost", "netexec", "--http-port", portStr}
		sts.Spec.Template.Spec.Containers[0].Command = webServerCmd
		_ = stsClient.CreateSync(sts)
		ginkgo.By("Creating service " + stsSvcName)
		ports := []corev1.ServicePort{{
			Name:       "http",
			Protocol:   corev1.ProtocolTCP,
			Port:       frontPort,
			TargetPort: intstr.FromInt32(80),
		}}
		selector := map[string]string{"app": label}
		svcAnnotations := map[string]string{
			util.LogicalSwitchAnnotation: subnetName,
		}
		stsSvc = framework.MakeService(stsSvcName, corev1.ServiceTypeClusterIP, svcAnnotations, selector, ports, corev1.ServiceAffinityNone)
		stsSvc = serviceClient.CreateSync(stsSvc, func(s *corev1.Service) (bool, error) {
			return len(s.Spec.ClusterIPs) != 0, nil
		}, "cluster ips are not empty")

		ginkgo.By("Waiting for sts service " + stsSvcName + " to be ready")
		framework.WaitUntil(time.Second, time.Minute, func(_ context.Context) (bool, error) {
			stsSvc, err = serviceClient.ServiceInterface.Get(context.TODO(), stsSvcName, metav1.GetOptions{})
			if err == nil {
				return true, nil
			}
			if k8serrors.IsNotFound(err) {
				return false, nil
			}
			return false, err
		}, fmt.Sprintf("service %s is created", stsSvcName))
		framework.ExpectNotNil(stsSvc)

		ginkgo.By("Get client pod " + clientPodName)
		clientPod, err = podClient.Get(context.TODO(), clientPodName, metav1.GetOptions{})
		framework.ExpectNil(err)
		framework.ExpectNotNil(clientPod)
		ginkgo.By("Checking sts service " + stsSvc.Name)
		for _, ip := range stsSvc.Spec.ClusterIPs {
			curlSvc(f, clientPodName, ip, frontPort)
		}
		vip = stsSvc.Spec.ClusterIP

		ginkgo.By("2. Creating switch-lb-rule with selector with lb front vip " + vip)
		ginkgo.By("Creating selector SwitchLBRule " + epSlrName)
		var (
			selRule           *fabricv1.SwitchLBRule
			slrSelector       []string
			slrPorts, epPorts []fabricv1.SwitchLBRulePort
			sessionAffinity   corev1.ServiceAffinity
		)
		sessionAffinity = corev1.ServiceAffinityNone
		slrPorts = []fabricv1.SwitchLBRulePort{
			{
				Name:       "http",
				Port:       selSlrFrontPort,
				TargetPort: backendPort,
				Protocol:   "TCP",
			},
		}
		slrSelector = []string{"app:" + label}
		selRule = framework.MakeSwitchLBRule(selSlrName, namespaceName, vip, sessionAffinity, nil, slrSelector, nil, slrPorts)
		_ = switchLBRuleClient.Create(selRule)

		ginkgo.By("Waiting for switch-lb-rule " + selSlrName + " to be ready")
		framework.WaitUntil(time.Second, time.Minute, func(_ context.Context) (bool, error) {
			_, err = switchLBRuleClient.SwitchLBRuleInterface.Get(context.TODO(), selSlrName, metav1.GetOptions{})
			if err == nil {
				return true, nil
			}
			if k8serrors.IsNotFound(err) {
				return false, nil
			}
			return false, err
		}, fmt.Sprintf("switch-lb-rule %s is created", selSlrName))

		ginkgo.By("Waiting for headless service " + selSvcName + " to be ready")
		framework.WaitUntil(time.Second, time.Minute, func(_ context.Context) (bool, error) {
			selSvc, err = serviceClient.ServiceInterface.Get(context.TODO(), selSvcName, metav1.GetOptions{})
			if err == nil {
				return true, nil
			}
			if k8serrors.IsNotFound(err) {
				return false, nil
			}
			return false, err
		}, fmt.Sprintf("service %s is created", selSvcName))
		framework.ExpectNotNil(selSvc)

		ginkgo.By("Waiting for endpoints " + selSvcName + " to be ready")
		framework.WaitUntil(time.Second, time.Minute, func(_ context.Context) (bool, error) {
			selSlrEps, err = endpointsClient.EndpointsInterface.Get(context.TODO(), selSvcName, metav1.GetOptions{})
			if err == nil {
				return true, nil
			}
			if k8serrors.IsNotFound(err) {
				return false, nil
			}
			return false, err
		}, fmt.Sprintf("endpoints %s is created", selSvcName))
		framework.ExpectNotNil(selSlrEps)

		pods := stsClient.GetPods(sts)
		framework.ExpectHaveLen(pods.Items, replicas)

		for i, subset := range selSlrEps.Subsets {
			var (
				ips       []string
				tps       []int32
				protocols = make(map[int32]string)
			)

			ginkgo.By("Checking endpoint address")
			for _, address := range subset.Addresses {
				ips = append(ips, address.IP)
			}
			framework.ExpectContainElement(ips, pods.Items[i].Status.PodIP)

			ginkgo.By("Checking endpoint ports")
			for _, port := range subset.Ports {
				tps = append(tps, port.Port)
				protocols[port.Port] = string(port.Protocol)
			}
			for _, port := range slrPorts {
				framework.ExpectContainElement(tps, port.TargetPort)
				framework.ExpectHaveKeyWithValue(protocols, port.TargetPort, port.Protocol)
			}
		}

		ginkgo.By("Checking selector switch lb service " + selSvc.Name)
		curlSvc(f, clientPodName, vip, selSlrFrontPort)

		ginkgo.By("3. Creating switch-lb-rule with endpoints with lb front vip " + vip)
		ginkgo.By("Creating endpoint SwitchLBRule " + epSlrName)
		sessionAffinity = corev1.ServiceAffinityClientIP
		epPorts = []fabricv1.SwitchLBRulePort{
			{
				Name:       "http",
				Port:       epSlrFrontPort,
				TargetPort: backendPort,
				Protocol:   "TCP",
			},
		}
		presetEndpoints := []string{}
		for _, pod := range pods.Items {
			presetEndpoints = append(presetEndpoints, pod.Status.PodIP)
		}
		epRule := framework.MakeSwitchLBRule(epSlrName, namespaceName, vip, sessionAffinity, annotations, nil, presetEndpoints, epPorts)
		_ = switchLBRuleClient.Create(epRule)

		ginkgo.By("Waiting for switch-lb-rule " + epSlrName + " to be ready")
		framework.WaitUntil(time.Second, time.Minute, func(_ context.Context) (bool, error) {
			_, err := switchLBRuleClient.SwitchLBRuleInterface.Get(context.TODO(), epSlrName, metav1.GetOptions{})
			if err == nil {
				return true, nil
			}
			if k8serrors.IsNotFound(err) {
				return false, nil
			}
			return false, err
		}, fmt.Sprintf("switch-lb-rule %s is created", epSlrName))

		ginkgo.By("Waiting for headless service " + epSvcName + " to be ready")
		framework.WaitUntil(time.Second, time.Minute, func(_ context.Context) (bool, error) {
			epSvc, err = serviceClient.ServiceInterface.Get(context.TODO(), epSvcName, metav1.GetOptions{})
			if err == nil {
				return true, nil
			}
			if k8serrors.IsNotFound(err) {
				return false, nil
			}
			return false, err
		}, fmt.Sprintf("service %s is created", epSvcName))
		framework.ExpectNotNil(epSvc)

		ginkgo.By("Waiting for endpoints " + epSvcName + " to be ready")
		framework.WaitUntil(time.Second, time.Minute, func(_ context.Context) (bool, error) {
			epSlrEps, err = endpointsClient.EndpointsInterface.Get(context.TODO(), epSvcName, metav1.GetOptions{})
			if err == nil {
				return true, nil
			}
			if k8serrors.IsNotFound(err) {
				return false, nil
			}
			return false, err
		}, fmt.Sprintf("endpoints %s is created", epSvcName))
		framework.ExpectNotNil(epSlrEps)

		for i, subset := range epSlrEps.Subsets {
			var (
				ips       []string
				tps       []int32
				protocols = make(map[int32]string)
			)

			ginkgo.By("Checking endpoint address")
			for _, address := range subset.Addresses {
				ips = append(ips, address.IP)
			}
			framework.ExpectContainElement(ips, pods.Items[i].Status.PodIP)

			ginkgo.By("Checking endpoint ports")
			for _, port := range subset.Ports {
				tps = append(tps, port.Port)
				protocols[port.Port] = string(port.Protocol)
			}
			for _, port := range epPorts {
				framework.ExpectContainElement(tps, port.TargetPort)
				framework.ExpectHaveKeyWithValue(protocols, port.TargetPort, port.Protocol)
			}
		}
		ginkgo.By("Checking endpoint switch lb service " + epSvc.Name)
		curlSvc(f, clientPodName, vip, epSlrFrontPort)
	},
		ginkgo.Entry("SLR with default provider", false),
		ginkgo.Entry("SLR with custom provider", true),
	)

	ginkgo.It("should use the secondary interface address as backend for a VPC rule", func() {
		if !isMultusInstalled(f) {
			ginkgo.Skip("Multus must be activated to run this test")
		}
		if f.IsDual() {
			ginkgo.Skip("This test requires a single-stack cluster")
		}

		provider := fmt.Sprintf("%s.%s.%s", nadName, namespaceName, util.OvnProvider)

		ginkgo.By("Creating subnet " + subnetName + " in VPC " + vpcName)
		overlaySubnet := framework.MakeSubnet(subnetName, "", overlaySubnetCidr, "", vpcName, "", nil, nil, nil)
		_ = subnetClient.CreateSync(overlaySubnet)

		ginkgo.By("Creating network attachment definition " + nadName)
		nad := framework.MakeOVNNetworkAttachmentDefinition(nadName, namespaceName, provider, []request.Route{})
		nadClient.Create(nad)

		podAnnotations := map[string]string{
			"k8s.v1.cni.cncf.io/networks":                               fmt.Sprintf("%s/%s", namespaceName, nadName),
			fmt.Sprintf(util.LogicalSwitchAnnotationTemplate, provider): subnetName,
		}
		ginkgo.By("Creating statefulset " + stsName + " with a secondary interface in subnet " + subnetName)
		sts := framework.MakeStatefulSet(stsName, stsSvcName, 2, map[string]string{"app": label}, framework.AgnhostImage)
		sts.Spec.Template.Annotations = podAnnotations
		sts.Spec.Template.Spec.Affinity = &corev1.Affinity{PodAntiAffinity: &corev1.PodAntiAffinity{
			RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{{
				LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": label}},
				TopologyKey:   "kubernetes.io/hostname",
			}},
		}}
		sts.Spec.Template.Spec.Containers[0].Command = []string{"/agnhost", "netexec", "--http-port", "80"}
		_ = stsClient.CreateSync(sts)
		pods := stsClient.GetPods(sts)
		framework.ExpectHaveLen(pods.Items, 2)
		secondaryIP := pods.Items[0].Annotations[fmt.Sprintf(util.IPAddressAnnotationTemplate, provider)]
		secondIP := pods.Items[1].Annotations[fmt.Sprintf(util.IPAddressAnnotationTemplate, provider)]
		framework.ExpectIPInCIDR(secondaryIP, overlaySubnetCidr)
		framework.ExpectIPInCIDR(secondIP, overlaySubnetCidr)
		framework.ExpectNotEqual(pods.Items[0].Status.PodIP, secondaryIP)

		// the pods have two addresses of this subnet already
		vips := slices.DeleteFunc(strings.Split(framework.RandomIPs(overlaySubnetCidr, ";", 4), ";"), func(ip string) bool {
			return ip == secondaryIP || ip == secondIP
		})
		vip, secondVIP := vips[0], vips[1]
		v4, v6 := vip, ""
		secondV4, secondV6 := secondVIP, ""
		if f.IsIPv6() {
			v4, v6 = "", vip
			secondV4, secondV6 = "", secondVIP
		}
		vipName := "address-" + suffix
		vipClient := f.VipClient()
		secondaryVIPNames = append(secondaryVIPNames, vipName)
		vipClient.CreateSync(framework.MakeVip(namespaceName, vipName, subnetName, v4, v6, util.SwitchLBRuleVip))
		secondVIPName := "address-second-" + suffix
		secondaryVIPNames = append(secondaryVIPNames, secondVIPName)
		vipClient.CreateSync(framework.MakeVip(namespaceName, secondVIPName, subnetName, secondV4, secondV6, util.SwitchLBRuleVip))
		ginkgo.By("Keeping the gateway MAC owned only by the router port")
		for _, name := range []string{vipName, secondVIPName} {
			output, _, err := framework.NBExec(fmt.Sprintf("ovn-nbctl --if-exists get logical_switch_port %s.%s addresses", name, namespaceName))
			framework.ExpectNoError(err)
			framework.ExpectEqual(strings.TrimSpace(string(output)), "")
		}
		ginkgo.By("Advertising both VIPs with an unambiguous router MAC prefix")
		routerMAC, _, err := framework.NBExec(fmt.Sprintf("ovn-nbctl get logical_router_port %s-%s mac", vpcName, subnetName))
		framework.ExpectNoError(err)
		mac := strings.Trim(strings.TrimSpace(string(routerMAC)), "\"")
		framework.ExpectNotEmpty(mac)
		proxy, _, err := framework.NBExec(fmt.Sprintf("ovn-nbctl get logical_switch_port %s-%s options:arp_proxy", subnetName, vpcName))
		framework.ExpectNoError(err)
		proxyValue := strings.Trim(strings.TrimSpace(string(proxy)), "\"")
		framework.ExpectTrue(strings.HasPrefix(proxyValue, mac+" "))
		framework.ExpectContainSubstring(proxyValue, vip)
		framework.ExpectContainSubstring(proxyValue, secondVIP)
		failureDiagnostics = func() {
			// Capture datapath evidence before the suite tears the fixture down.
			// These commands are diagnostic only; never turn a failed assertion
			// into a pass or hide the original failure.
			for _, pod := range []string{clientPodName, pods.Items[0].Name, pods.Items[1].Name} {
				current, err := f.ClientSet.CoreV1().Pods(namespaceName).Get(context.Background(), pod, metav1.GetOptions{})
				fmt.Fprintf(ginkgo.GinkgoWriter, "diagnostic pod=%s object=%+v error=%v\n", pod, current, err)
				for _, command := range []string{"ip -br address", "ip route show table all", "ip -6 route show table all", "ip neigh show", "ip -6 neigh show"} {
					output, err := e2epodoutput.RunHostCmd(namespaceName, pod, command)
					fmt.Fprintf(ginkgo.GinkgoWriter, "diagnostic pod=%s command=%q output=%q error=%v\n", pod, command, output, err)
				}
			}
			for _, target := range []string{secondaryIP, secondIP, vip} {
				command := fmt.Sprintf("curl -q -v --connect-timeout 3 --max-time 3 %s", util.JoinHostPort(target, backendPort))
				if target == vip {
					command = fmt.Sprintf("curl -q -v --connect-timeout 3 --max-time 3 %s", util.JoinHostPort(target, selSlrFrontPort))
				}
				output, err := e2epodoutput.RunHostCmd(namespaceName, clientPodName, command)
				fmt.Fprintf(ginkgo.GinkgoWriter, "diagnostic client=%s command=%q output=%q error=%v\n", clientPodName, command, output, err)
			}
			output, stderr, err := framework.NBExec("ovn-nbctl show")
			fmt.Fprintf(ginkgo.GinkgoWriter, "diagnostic ovn-nbctl show: stdout=%s stderr=%s error=%v\n", output, stderr, err)
		}
		client := framework.MakePod(namespaceName, clientPodName, nil, podAnnotations, f.FabricImage, []string{"sleep", "infinity"}, nil)
		client.Spec.NodeName = pods.Items[0].Spec.NodeName
		_ = podClient.CreateSync(client)
		ginkgo.By("Creating selector SwitchLBRule " + selSlrName + " with vip " + vip)
		slrPorts := []fabricv1.SwitchLBRulePort{{Name: "http", Port: selSlrFrontPort, TargetPort: backendPort, Protocol: "TCP"}}
		slrAnnotations := map[string]string{
			util.LogicalRouterAnnotation: vpcName,
			util.LogicalSwitchAnnotation: subnetName,
			util.ServiceHealthCheck:      "false",
		}
		selectorKey := "statefulset.kubernetes.io/pod-name:"
		rule := framework.MakeSwitchLBRule(selSlrName, namespaceName, vip, corev1.ServiceAffinityNone, slrAnnotations, []string{selectorKey + pods.Items[0].Name}, nil, slrPorts)
		_ = switchLBRuleClient.Create(rule)

		ginkgo.By("Waiting for the VPC load balancer to use the secondary interface address as backend")
		lbName := vpcClient.Get(vpcName).Status.TCPLoadBalancer
		framework.ExpectNotEmpty(lbName)
		cmd := fmt.Sprintf("ovn-nbctl --format=list --data=bare --no-heading --columns=vips find load_balancer name=%s", lbName)
		wantVIP := util.JoinHostPort(vip, selSlrFrontPort)
		wantBackend := util.JoinHostPort(secondaryIP, backendPort)
		framework.WaitUntil(2*time.Second, time.Minute, func(_ context.Context) (bool, error) {
			output, _, err := framework.NBExec(cmd)
			if err != nil {
				return false, err
			}
			vips := string(output)
			return strings.Contains(vips, wantVIP) && strings.Contains(vips, wantBackend), nil
		}, fmt.Sprintf("load balancer %s maps %s to %s", lbName, wantVIP, wantBackend))

		output, _, err := framework.NBExec(cmd)
		framework.ExpectNoError(err)
		framework.ExpectNotContainSubstring(string(output), util.JoinHostPort(pods.Items[0].Status.PodIP, backendPort))
		curlSvc(f, clientPodName, vip, selSlrFrontPort)

		ginkgo.By("Moving the selector to the second secondary interface")
		updated := rule.DeepCopy()
		updated.Spec.Selector = []string{selectorKey + pods.Items[1].Name}
		_ = switchLBRuleClient.Patch(rule, updated)
		secondBackend := util.JoinHostPort(secondIP, backendPort)
		framework.WaitUntil(2*time.Second, time.Minute, func(_ context.Context) (bool, error) {
			output, _, err := framework.NBExec(cmd)
			if err != nil {
				return false, err
			}
			return strings.Contains(string(output), secondBackend) && !strings.Contains(string(output), wantBackend), nil
		}, "the selector moves the backend to the second interface")
		curlSvc(f, clientPodName, vip, selSlrFrontPort)

		ginkgo.By("Creating a LoadBalancer with the same secondary interface selector")
		lb := &fabricv1.LoadBalancer{
			ObjectMeta: metav1.ObjectMeta{Name: loadBalancerName},
			Spec: fabricv1.LoadBalancerSpec{
				Vpc:       vpcName,
				Frontend:  fabricv1.LoadBalancerFrontend{Vip: secondVIP},
				Namespace: namespaceName,
				Selector:  []string{selectorKey + pods.Items[1].Name},
				Ports:     []fabricv1.LoadBalancerPort{{Name: "http", Port: epSlrFrontPort, TargetPort: backendPort, Protocol: "TCP"}},
			},
		}
		_, err = f.FabricClientSet.FabricV1().LoadBalancers().Create(context.Background(), lb, metav1.CreateOptions{})
		framework.ExpectNoError(err)
		loadBalancerCreated = true
		framework.WaitUntil(2*time.Second, time.Minute, func(_ context.Context) (bool, error) {
			output, _, err := framework.NBExec(cmd)
			if err != nil {
				return false, err
			}
			for mapping := range strings.FieldsSeq(string(output)) {
				if strings.Contains(mapping, util.JoinHostPort(secondVIP, epSlrFrontPort)) && strings.Contains(mapping, secondBackend) {
					return !strings.Contains(mapping, util.JoinHostPort(pods.Items[1].Status.PodIP, backendPort)), nil
				}
			}
			return false, nil
		}, "the LoadBalancer uses the secondary interface")
		curlSvc(f, clientPodName, secondVIP, epSlrFrontPort)
		curlSvc(f, clientPodName, vip, selSlrFrontPort)
	})

	ginkgo.It("should not delete VIPs in other VPCs when deleting SLR with same VIP IP", func() {
		f.SkipVersionPriorTo(1, 16, "This fix was introduced in v1.16")

		if !f.HasIPv4() {
			ginkgo.Skip("Health check VIPs require IPv4")
		}

		suffix2 := framework.RandomSuffix()
		vpcName2 := generateVpcName(suffix2)
		subnetName2 := generateSubnetName(suffix2)
		cidr2 := framework.RandomCIDR(f.ClusterIPFamily)
		slrName2 := "sel-" + generateSwitchLBRuleName(suffix2)

		ginkgo.By("Creating subnet " + subnetName + " in VPC " + vpcName)
		subnet1 := framework.MakeSubnet(subnetName, "", overlaySubnetCidr, "", vpcName, "", nil, nil, nil)
		_ = subnetClient.CreateSync(subnet1)

		ginkgo.By("Creating VPC " + vpcName2 + " and subnet " + subnetName2)
		vpc2 := framework.MakeVpc(vpcName2, "", false, false, []string{namespaceName})
		_ = vpcClient.CreateSync(vpc2)
		subnet2 := framework.MakeSubnet(subnetName2, "", cidr2, "", vpcName2, "", nil, nil, nil)
		_ = subnetClient.CreateSync(subnet2)

		stsName1 := "sts-a-" + suffix
		stsName2 := "sts-b-" + suffix2
		stsSvcName1 := stsName1
		stsSvcName2 := stsName2
		labels1 := map[string]string{"app": "slr-vpc1"}
		labels2 := map[string]string{"app": "slr-vpc2"}

		ginkgo.By("Creating statefulset " + stsName1 + " in subnet " + subnetName)
		sts1 := framework.MakeStatefulSet(stsName1, stsSvcName1, 1, labels1, framework.AgnhostImage)
		sts1.Spec.Template.Annotations = map[string]string{util.LogicalSwitchAnnotation: subnetName}
		sts1.Spec.Template.Spec.Containers[0].Command = []string{"/agnhost", "netexec", "--http-port", "80"}
		_ = stsClient.CreateSync(sts1)

		ginkgo.By("Creating statefulset " + stsName2 + " in subnet " + subnetName2)
		sts2 := framework.MakeStatefulSet(stsName2, stsSvcName2, 1, labels2, framework.AgnhostImage)
		sts2.Spec.Template.Annotations = map[string]string{util.LogicalSwitchAnnotation: subnetName2}
		sts2.Spec.Template.Spec.Containers[0].Command = []string{"/agnhost", "netexec", "--http-port", "80"}
		_ = stsClient.CreateSync(sts2)

		ports := []corev1.ServicePort{{
			Name:       "http",
			Protocol:   corev1.ProtocolTCP,
			Port:       8090,
			TargetPort: intstr.FromInt32(80),
		}}
		svc1 := framework.MakeService(stsSvcName1, corev1.ServiceTypeClusterIP,
			map[string]string{util.LogicalSwitchAnnotation: subnetName},
			labels1, ports, corev1.ServiceAffinityNone)
		svc1 = serviceClient.CreateSync(svc1, func(s *corev1.Service) (bool, error) {
			return len(s.Spec.ClusterIPs) != 0, nil
		}, "cluster ips are not empty")
		sharedVip := svc1.Spec.ClusterIPs[0]

		slrPorts := []fabricv1.SwitchLBRulePort{{
			Name:       "http",
			Port:       8090,
			TargetPort: 80,
			Protocol:   "TCP",
		}}

		ginkgo.By("Creating SLR " + selSlrName + " in VPC " + vpcName)
		slr1 := framework.MakeSwitchLBRule(selSlrName, namespaceName, sharedVip,
			corev1.ServiceAffinityNone,
			map[string]string{
				util.LogicalSwitchAnnotation: subnetName,
				util.LogicalRouterAnnotation: vpcName,
			},
			[]string{"app:slr-vpc1"}, nil, slrPorts)
		_ = switchLBRuleClient.Create(slr1)

		ginkgo.By("Creating SLR " + slrName2 + " in VPC " + vpcName2)
		slr2 := framework.MakeSwitchLBRule(slrName2, namespaceName, sharedVip,
			corev1.ServiceAffinityNone,
			map[string]string{
				util.LogicalSwitchAnnotation: subnetName2,
				util.LogicalRouterAnnotation: vpcName2,
			},
			[]string{"app:slr-vpc2"}, nil, slrPorts)
		_ = switchLBRuleClient.Create(slr2)

		vipClient := f.VipClient()

		ginkgo.By("Waiting for health check VIP " + subnetName + " to be created and ready")
		framework.WaitUntil(time.Second, 2*time.Minute, func(_ context.Context) (bool, error) {
			vip, err := vipClient.VipInterface.Get(context.TODO(), subnetName, metav1.GetOptions{})
			if err != nil {
				if k8serrors.IsNotFound(err) {
					return false, nil
				}
				return false, err
			}
			return vip.Status.V4ip != "" || vip.Status.V6ip != "", nil
		}, "health check VIP "+subnetName+" is ready")

		ginkgo.By("Waiting for health check VIP " + subnetName2 + " to be created and ready")
		framework.WaitUntil(time.Second, 2*time.Minute, func(_ context.Context) (bool, error) {
			vip, err := vipClient.VipInterface.Get(context.TODO(), subnetName2, metav1.GetOptions{})
			if err != nil {
				if k8serrors.IsNotFound(err) {
					return false, nil
				}
				return false, err
			}
			return vip.Status.V4ip != "" || vip.Status.V6ip != "", nil
		}, "health check VIP "+subnetName2+" is ready")

		ginkgo.By("Deleting SLR " + selSlrName + " and verifying VIP for " + subnetName2 + " survives")
		switchLBRuleClient.Delete(selSlrName)
		framework.ExpectNoError(switchLBRuleClient.WaitToDisappear(selSlrName, 0, 2*time.Minute))

		ginkgo.By("Waiting for VIP " + subnetName + " to disappear")
		framework.ExpectNoError(vipClient.WaitToDisappear(subnetName, 0, 2*time.Minute))

		ginkgo.By("Verifying VIP " + subnetName2 + " still exists")
		vip2, err := vipClient.VipInterface.Get(context.TODO(), subnetName2, metav1.GetOptions{})
		framework.ExpectNoError(err, "VIP "+subnetName2+" should still exist")
		framework.ExpectNotNil(vip2)

		ginkgo.By("Cleaning up cross-VPC test resources")
		switchLBRuleClient.Delete(slrName2)
		framework.ExpectNoError(switchLBRuleClient.WaitToDisappear(slrName2, 0, 2*time.Minute))
		stsClient.Delete(stsName1)
		stsClient.Delete(stsName2)
		serviceClient.Delete(stsSvcName1)
		framework.ExpectNoError(stsClient.WaitToDisappear(stsName1, 0, 2*time.Minute))
		framework.ExpectNoError(stsClient.WaitToDisappear(stsName2, 0, 2*time.Minute))
		framework.ExpectNoError(serviceClient.WaitToDisappear(stsSvcName1, 0, 2*time.Minute))
		subnetClient.DeleteSync(subnetName2)
		vpcClient.DeleteSync(vpcName2)
	})
})
