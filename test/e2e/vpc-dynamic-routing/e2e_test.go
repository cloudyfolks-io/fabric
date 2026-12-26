package vpc_dynamic_routing

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	dockernetwork "github.com/moby/moby/api/types/network"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/component-base/logs"
	"k8s.io/klog/v2"
	commontest "k8s.io/kubernetes/test/e2e/common"
	k8sframework "k8s.io/kubernetes/test/e2e/framework"
	"k8s.io/kubernetes/test/e2e/framework/config"
	e2ekubectl "k8s.io/kubernetes/test/e2e/framework/kubectl"
	e2enode "k8s.io/kubernetes/test/e2e/framework/node"
	e2epodoutput "k8s.io/kubernetes/test/e2e/framework/pod/output"
	"k8s.io/utils/ptr"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"

	apiv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/util"
	"github.com/cloudyfolks-io/fabric/test/e2e/framework"
	"github.com/cloudyfolks-io/fabric/test/e2e/framework/docker"
	"github.com/cloudyfolks-io/fabric/test/e2e/framework/iproute"
	"github.com/cloudyfolks-io/fabric/test/e2e/framework/kind"
)

const (
	frrImage         = "quay.io/frrouting/frr:10.7.0"
	localASN         = 65002
	peerASN          = 65001
	vrfName          = "ovnvrf1001"
	vrfID            = 1001
	agentVrfName     = "ovnvrf1002"
	agentVrfID       = 1002
	lbVrfName        = "ovnvrf1004"
	lbVrfID          = 1004
	providerName     = "external"
	externalNetworks = "externalnetworks.network.cloudyfolks.io"
	lbPoolCIDR       = "203.0.113.0/24"
	lbTransitCIDR    = "198.51.100.0/24"
	lbTransitGateway = "198.51.100.1"
	remoteLoopbackIP = "198.51.100.1"
	chassisContainer = "container"
)

func init() {
	klog.SetOutput(ginkgo.GinkgoWriter)

	config.CopyFlags(config.Flags, flag.CommandLine)
	k8sframework.RegisterCommonFlags(flag.CommandLine)
	k8sframework.RegisterClusterFlags(flag.CommandLine)
}

func TestE2E(t *testing.T) {
	k8sframework.AfterReadingAllFlags(&k8sframework.TestContext)

	logs.InitLogs()
	defer logs.FlushLogs()
	klog.EnableContextualLogging(true)

	gomega.RegisterFailHandler(k8sframework.Fail)

	suiteConfig, reporterConfig := k8sframework.CreateGinkgoConfig()
	klog.Infof("Starting e2e run %q on Ginkgo node %d", k8sframework.RunID, suiteConfig.ParallelProcess)
	ginkgo.RunSpecs(t, "fabric e2e suite", suiteConfig, reporterConfig)
}

var clusterName string

var _ = ginkgo.SynchronizedBeforeSuite(func() []byte {
	commontest.CurrentSuite = commontest.E2E

	cs, err := k8sframework.LoadClientset()
	framework.ExpectNoError(err)

	ginkgo.By("Getting k8s nodes")
	k8sNodes, err := e2enode.GetReadySchedulableNodes(context.Background(), cs)
	framework.ExpectNoError(err)

	var ok bool
	if clusterName, ok = kind.IsKindProvided(k8sNodes.Items[0].Spec.ProviderID); !ok {
		ginkgo.Fail("vpc-dynamic-routing spec only runs on kind clusters")
	}

	return []byte(clusterName)
}, func(data []byte) {
	clusterName = string(data)
})

type drTopology struct {
	kindNodes          []kind.Node
	nodeIPMap          map[string]string
	gwNodeNames        []string
	torID              string
	torIP              string
	externalSubnetName string
	externalCIDR       string
	externalGateway    string
	floatingIPs        []string
}

type drWorkload struct {
	vpcName            string
	vrfName            string
	tableID            uint32
	internalSubnetName string
	workloadPodName    string
	workloadIP         string
	lrpIP              string
	eipV4              string
	natCreated         bool
}

var _ = framework.SerialDescribe("[group:vpc-dynamic-routing]", func() {
	f := framework.NewDefaultFramework("vpc-dynamic-routing")

	framework.ConformanceIt("should advertise NAT addresses and learn fabric routes via FRR", func() {
		f.SkipVersionPriorTo(1, 17, "dynamic routing requires v1.17+")
		if !f.HasIPv4() {
			ginkgo.Skip("dynamic routing e2e test requires IPv4 support")
		}

		topo := setupTopology(f, 1, false)
		gwNodeName := topo.gwNodeNames[0]
		w := setupVpcWorkload(f, topo, "vpc-"+framework.RandomSuffix(), vrfName, vrfID, true, framework.RandomCIDR(f.ClusterIPFamily), "", []apiv1.RedistributeType{apiv1.RedistributeNAT})

		var gwNode kind.Node
		for _, node := range topo.kindNodes {
			if node.Name() == gwNodeName {
				gwNode = node
			}
		}

		ginkgo.By("Verifying ovn-controller mirrors the advertised route into VRF " + vrfName + " on node " + gwNodeName)
		framework.WaitUntil(2*time.Second, 2*time.Minute, func(_ context.Context) (bool, error) {
			stdout, _, err := gwNode.Exec("ip", "route", "show", "vrf", vrfName)
			if err != nil {
				return false, nil
			}
			return strings.Contains(string(stdout), w.eipV4) && strings.Contains(string(stdout), "proto ovn"), nil
		}, "advertised route mirrored into VRF kernel table")

		namespaceName := f.Namespace.Name
		podClient := f.PodClient()

		chassisPodName := "frr-chassis-" + framework.RandomSuffix()
		ginkgo.By("Creating chassis FRR pod " + chassisPodName + " on node " + gwNodeName)
		chassisPod := framework.MakePrivilegedPod(namespaceName, chassisPodName, nil, nil, frrImage, []string{"sh", "-c", "sleep infinity"}, nil)
		chassisPod.Spec.HostNetwork = true
		chassisPod.Spec.NodeName = gwNodeName
		chassisPod.Spec.DNSPolicy = corev1.DNSClusterFirstWithHostNet
		_ = podClient.CreateSync(chassisPod)
		ginkgo.DeferCleanup(func() {
			ginkgo.By("Deleting chassis FRR pod " + chassisPodName)
			podClient.DeleteSync(chassisPodName)
		})

		ginkgo.By("Configuring FRR on chassis pod")
		chassisConf := fmt.Sprintf(`frr defaults datacenter
router bgp %d vrf %s
 address-family ipv4 unicast
  redistribute kernel
  redistribute static
  redistribute connected
  import vrf default
 exit-address-family
router bgp %d
 bgp router-id %s
 no bgp ebgp-requires-policy
 neighbor %s remote-as %d
 address-family ipv4 unicast
  neighbor %s activate
  neighbor %s route-map LRP-NEXTHOP out
  import vrf %s
 exit-address-family
route-map LRP-NEXTHOP permit 10
 set ip next-hop %s
route-map OVN-NO-FIB deny 10
ip protocol bgp route-map OVN-NO-FIB
`, localASN, vrfName,
			localASN, topo.nodeIPMap[gwNodeName], topo.torIP, peerASN, topo.torIP, topo.torIP, vrfName, w.lrpIP)
		startFRRInPod(f, namespaceName, chassisPodName, chassisConf)

		ginkgo.By("Waiting for BGP session between chassis and ToR")
		framework.WaitUntil(3*time.Second, 3*time.Minute, func(_ context.Context) (bool, error) {
			stdout, _, err := framework.ExecCommandInContainer(f, namespaceName, chassisPodName, chassisContainer, "vtysh", "-c", "show bgp summary")
			if err != nil {
				return false, nil
			}
			return strings.Contains(stdout, topo.torIP) &&
				!strings.Contains(stdout, "Active") && !strings.Contains(stdout, "Connect") && !strings.Contains(stdout, "Idle"), nil
		}, "BGP session established between chassis and ToR")

		ginkgo.By("Verifying ToR learns the EIP with the LRP as next hop")
		framework.WaitUntil(3*time.Second, 2*time.Minute, func(_ context.Context) (bool, error) {
			stdout, _, err := docker.Exec(topo.torID, nil, "vtysh", "-c", "show ip route bgp")
			if err != nil {
				return false, nil
			}
			return strings.Contains(string(stdout), w.eipV4+"/32") && strings.Contains(string(stdout), "via "+w.lrpIP), nil
		}, "ToR learned EIP route via the VPC LRP")

		ginkgo.By("Verifying the fabric route is learned into the VRF kernel table")
		framework.WaitUntil(3*time.Second, 2*time.Minute, func(_ context.Context) (bool, error) {
			stdout, _, err := gwNode.Exec("ip", "route", "show", "vrf", vrfName)
			if err != nil {
				return false, nil
			}
			return strings.Contains(string(stdout), remoteLoopbackIP), nil
		}, "fabric route learned into VRF kernel table")

		ginkgo.By("Testing egress connectivity from workload pod to fabric loopback " + remoteLoopbackIP)
		framework.WaitUntil(3*time.Second, 3*time.Minute, func(_ context.Context) (bool, error) {
			output, err := e2epodoutput.RunHostCmd(namespaceName, w.workloadPodName,
				fmt.Sprintf("ping -c 3 -W 2 %s", remoteLoopbackIP))
			if err != nil {
				return false, nil
			}
			return strings.Contains(output, " 0% packet loss"), nil
		}, "workload pod reaches fabric loopback via learned route")

		ginkgo.By("Testing ingress connectivity from fabric loopback to EIP " + w.eipV4)
		framework.WaitUntil(3*time.Second, 2*time.Minute, func(_ context.Context) (bool, error) {
			stdout, _, err := docker.Exec(topo.torID, nil, "ping", "-c", "3", "-W", "2", "-I", remoteLoopbackIP, w.eipV4)
			if err != nil {
				return false, nil
			}
			return strings.Contains(string(stdout), " 0% packet loss"), nil
		}, "fabric reaches EIP via advertised route")

		deleteNatAndVerifyWithdrawal(topo, w, func() (string, error) {
			stdout, _, err := gwNode.Exec("ip", "route", "show", "vrf", vrfName)
			return string(stdout), err
		})
	})

	framework.ConformanceIt("should manage FRR via fabric-frr agent with gateway failover", func() {
		f.SkipVersionPriorTo(1, 17, "dynamic routing requires v1.17+")
		if !f.HasIPv4() {
			ginkgo.Skip("dynamic routing e2e test requires IPv4 support")
		}

		topo := setupTopology(f, 2, false)
		if len(topo.gwNodeNames) < 2 {
			ginkgo.Skip("gateway failover requires two gateway nodes")
		}
		w := setupVpcWorkload(f, topo, "vpc-"+framework.RandomSuffix(), agentVrfName, agentVrfID, false, framework.RandomCIDR(f.ClusterIPFamily), "", []apiv1.RedistributeType{apiv1.RedistributeNAT})
		deployAgent(f, topo)

		ginkgo.By("Verifying ToR learns the EIP with the LRP as next hop")
		framework.WaitUntil(3*time.Second, 3*time.Minute, func(_ context.Context) (bool, error) {
			stdout, _, err := docker.Exec(topo.torID, nil, "vtysh", "-c", "show ip route bgp")
			if err != nil {
				return false, nil
			}
			return strings.Contains(string(stdout), w.eipV4+"/32") && strings.Contains(string(stdout), "via "+w.lrpIP), nil
		}, "ToR learned EIP route via the VPC LRP")

		ginkgo.By("Verifying the advertise filter suppresses non-host routes")
		stdout, _, err := docker.Exec(topo.torID, nil, "vtysh", "-c", "show ip route bgp")
		framework.ExpectNoError(err)
		framework.ExpectFalse(strings.Contains(string(stdout), topo.externalCIDR), "external subnet CIDR must not be advertised")

		ginkgo.By("Testing ingress connectivity from ToR to EIP " + w.eipV4)
		framework.WaitUntil(3*time.Second, 2*time.Minute, func(_ context.Context) (bool, error) {
			stdout, _, err := docker.Exec(topo.torID, nil, "ping", "-c", "3", "-W", "2", w.eipV4)
			if err != nil {
				return false, nil
			}
			return strings.Contains(string(stdout), " 0% packet loss"), nil
		}, "ToR reaches EIP via advertised route")

		nodeByName := make(map[string]kind.Node, len(topo.kindNodes))
		for _, node := range topo.kindNodes {
			nodeByName[node.Name()] = node
		}
		var activeName, standbyName string
		ginkgo.By("Locating the active gateway chassis")
		framework.WaitUntil(2*time.Second, 2*time.Minute, func(_ context.Context) (bool, error) {
			activeName, standbyName = "", ""
			for _, gwName := range topo.gwNodeNames {
				if strings.Contains(nodeTableRoutes(topo, gwName, w.tableID), w.eipV4) {
					activeName = gwName
				} else {
					standbyName = gwName
				}
			}
			return activeName != "" && standbyName != "", nil
		}, "one gateway chassis holds the EIP route and the other is on standby")
		framework.Logf("active chassis: %s, standby chassis: %s", activeName, standbyName)
		activeNode := nodeByName[activeName]
		standbyNode := nodeByName[standbyName]

		ginkgo.By("Routing the fabric loopback " + remoteLoopbackIP + " through the ToR")
		setVpcStaticRoutes(f, w.vpcName, []*apiv1.StaticRoute{{
			Policy:    apiv1.PolicyDst,
			CIDR:      remoteLoopbackIP + "/32",
			NextHopIP: topo.torIP,
		}})

		ginkgo.By("Testing egress connectivity from workload pod to fabric loopback " + remoteLoopbackIP)
		framework.WaitUntil(3*time.Second, 3*time.Minute, func(_ context.Context) (bool, error) {
			output, err := e2epodoutput.RunHostCmd(f.Namespace.Name, w.workloadPodName,
				fmt.Sprintf("ping -c 3 -W 2 %s", remoteLoopbackIP))
			if err != nil {
				return false, nil
			}
			return strings.Contains(output, " 0% packet loss"), nil
		}, "workload pod reaches the fabric loopback and the reply follows the advertised EIP route")

		ginkgo.By("Taking the external gateway label off " + activeNode.Name())
		failOverGatewayNode(f, topo, []string{w.vpcName}, activeNode.Name())

		ginkgo.By("Verifying the routes move to " + standbyNode.Name())
		framework.WaitUntil(2*time.Second, 2*time.Minute, func(_ context.Context) (bool, error) {
			return strings.Contains(nodeTableRoutes(topo, standbyNode.Name(), w.tableID), w.eipV4), nil
		}, "advertised route mirrored on the standby chassis")

		ginkgo.By("Verifying the ToR keeps the EIP through the failover")
		waitTorLearnsEip(topo, w)

		deleteNatAndVerifyWithdrawal(topo, w, nil)
	})

	framework.ConformanceIt("should announce a loadbalancer service vip over BGP", func() {
		f.SkipVersionPriorTo(1, 17, "dynamic routing requires v1.17+")
		if !f.HasIPv4() {
			ginkgo.Skip("dynamic routing e2e test requires IPv4 support")
		}
		if !ovnLbSvcEnabled(f) {
			ginkgo.Skip("the ovn loadbalancer service mode is disabled on this cluster")
		}

		useExternalNetworks := e2ekubectl.RunKubectlOrDie("", "get", "crd", externalNetworks, "--ignore-not-found", "-o", "name") != ""
		topo := setupTopology(f, 1, useExternalNetworks)
		w := setupVpcWorkload(f, topo, "vpc-"+framework.RandomSuffix(), lbVrfName, lbVrfID, false, framework.RandomCIDR(f.ClusterIPFamily), "",
			[]apiv1.RedistributeType{apiv1.RedistributeNAT, apiv1.RedistributeLB})
		deployAgent(f, topo)

		namespaceName := f.Namespace.Name
		backendName := "lb-backend-" + framework.RandomSuffix()
		backendLabels := map[string]string{"app": backendName}
		ginkgo.By("Creating backend pod " + backendName + " in " + w.internalSubnetName)
		backend := framework.MakePod(namespaceName, backendName, backendLabels,
			map[string]string{util.LogicalSwitchAnnotation: w.internalSubnetName},
			framework.AgnhostImage, nil, []string{"netexec", "--http-port", "80"})
		_ = f.PodClient().CreateSync(backend)
		ginkgo.DeferCleanup(func() {
			ginkgo.By("Deleting backend pod " + backendName)
			f.PodClient().DeleteSync(backendName)
		})

		createBGPPool(f, useExternalNetworks)

		svcName := "lb-svc-" + framework.RandomSuffix()
		ginkgo.By("Creating loadbalancer service " + svcName)
		ports := []corev1.ServicePort{{
			Name:       "http",
			Port:       80,
			TargetPort: intstr.FromInt32(80),
			Protocol:   corev1.ProtocolTCP,
		}}
		svc := framework.MakeService(svcName, corev1.ServiceTypeLoadBalancer, nil, backendLabels, ports, "")
		svc.Spec.LoadBalancerClass = ptr.To(util.LoadBalancerClass)
		svc.Spec.IPFamilyPolicy = ptr.To(corev1.IPFamilyPolicySingleStack)
		svc = f.ServiceClient().CreateSync(svc, func(s *corev1.Service) (bool, error) {
			return len(s.Status.LoadBalancer.Ingress) != 0 && s.Status.LoadBalancer.Ingress[0].IP != "", nil
		}, "the loadbalancer service has an ingress ip")
		ginkgo.DeferCleanup(func() {
			ginkgo.By("Deleting loadbalancer service " + svcName)
			f.ServiceClient().DeleteSync(svcName)
		})

		vip := svc.Status.LoadBalancer.Ingress[0].IP
		framework.Logf("loadbalancer service VIP: %s", vip)
		framework.ExpectTrue(util.CIDRContainIP(lbPoolCIDR, vip), "the VIP must come from the BGP pool, got "+vip)

		ginkgo.By("Verifying the service keeps its cluster ip programmed next to the vip")
		framework.ExpectNotEmpty(svc.Spec.ClusterIP)
		framework.ExpectNotEqual(svc.Spec.ClusterIP, corev1.ClusterIPNone)

		ginkgo.By("Verifying ToR learns the VIP with the LRP as next hop")
		framework.WaitUntil(3*time.Second, 3*time.Minute, func(_ context.Context) (bool, error) {
			stdout, _, err := docker.Exec(topo.torID, nil, "vtysh", "-c", "show ip route bgp")
			if err != nil {
				return false, nil
			}
			return strings.Contains(string(stdout), vip+"/32") && strings.Contains(string(stdout), "via "+w.lrpIP), nil
		}, "ToR learned the loadbalancer VIP via the VPC LRP")

		ginkgo.By("Reaching the VIP from the fabric")
		framework.WaitUntil(3*time.Second, 3*time.Minute, func(_ context.Context) (bool, error) {
			stdout, _, err := docker.Exec(topo.torID, nil, "wget", "-q", "-O", "-", "--timeout=2",
				fmt.Sprintf("http://%s/hostname", net.JoinHostPort(vip, "80")))
			if err != nil {
				return false, nil
			}
			return strings.Contains(string(stdout), backendName), nil
		}, "the fabric reaches the loadbalancer service through the advertised VIP")

		ginkgo.By("Deleting the service and verifying the VIP is withdrawn")
		f.ServiceClient().DeleteSync(svcName)
		framework.WaitUntil(3*time.Second, 2*time.Minute, func(_ context.Context) (bool, error) {
			stdout, _, err := docker.Exec(topo.torID, nil, "vtysh", "-c", "show ip route bgp")
			if err != nil {
				return false, nil
			}
			return !strings.Contains(string(stdout), vip+"/32"), nil
		}, "the loadbalancer VIP is withdrawn on the ToR")
	})

	framework.ConformanceIt("should isolate multiple VPCs with overlapping subnets via fabric-frr agent", func() {
		f.SkipVersionPriorTo(1, 17, "dynamic routing requires v1.17+")
		if !f.HasIPv4() {
			ginkgo.Skip("dynamic routing e2e test requires IPv4 support")
		}

		topo := setupTopology(f, 2, false)
		if len(topo.gwNodeNames) < 2 {
			ginkgo.Skip("multi-vpc isolation test requires at least 2 gateway nodes")
		}

		sharedCIDR := "10.100.0.0/24"
		sharedPodIP := "10.100.0.100"
		static := []apiv1.RedistributeType{apiv1.RedistributeStatic}
		fromNode, toNode := topo.gwNodeNames[0], topo.gwNodeNames[1]
		wa := setupVpcWorkload(f, topo, vpcNameBoundTo(f, topo, fromNode), "ovnvrf1101", 1101, false, sharedCIDR, sharedPodIP, static)
		wb := setupVpcWorkload(f, topo, vpcNameBoundTo(f, topo, fromNode), "ovnvrf1102", 1102, false, sharedCIDR, sharedPodIP, static)
		wc := setupVpcWorkload(f, topo, vpcNameBoundTo(f, topo, toNode), "ovnvrf1103", 1103, false, "10.200.0.0/24", "", static)

		for _, w := range []*drWorkload{wa, wb, wc} {
			ginkgo.By("Adding per-EIP static route for VPC " + w.vpcName)
			setVpcStaticRoutes(f, w.vpcName, []*apiv1.StaticRoute{eipStaticRoute(w, topo)})
		}

		deployAgent(f, topo)

		for _, w := range []*drWorkload{wa, wb, wc} {
			waitTorLearnsEip(topo, w)
		}

		ginkgo.By("Verifying no tenant subnet or pool CIDR is advertised")
		stdout, _, err := docker.Exec(topo.torID, nil, "vtysh", "-c", "show ip route bgp")
		framework.ExpectNoError(err)
		for _, forbidden := range []string{sharedCIDR, "10.200.0.0/24", topo.externalCIDR} {
			framework.ExpectFalse(strings.Contains(string(stdout), forbidden), "CIDR "+forbidden+" must not be advertised")
		}

		ginkgo.By("Verifying per-VPC kernel table isolation on the binding chassis")
		bindings := make(map[string]string, 3)
		for _, w := range []*drWorkload{wa, wb, wc} {
			framework.WaitUntil(2*time.Second, 2*time.Minute, func(_ context.Context) (bool, error) {
				node := bindingNode(topo, w)
				if node == "" {
					return false, nil
				}
				bindings[w.vpcName] = node
				return strings.Contains(nodeTableRoutes(topo, node, w.tableID), w.eipV4), nil
			}, "VPC "+w.vpcName+" table holds its own EIP on the binding chassis")
		}

		layout := fmt.Sprintf("intended layout: %s and %s bind %s, %s binds %s",
			wa.vpcName, wb.vpcName, fromNode, wc.vpcName, toNode)
		ginkgo.By("Verifying the discovered bindings match the intended layout")
		framework.ExpectEqual(bindings[wa.vpcName], fromNode, layout)
		framework.ExpectEqual(bindings[wb.vpcName], fromNode, layout)
		framework.ExpectEqual(bindings[wc.vpcName], toNode, layout)
		for _, w := range []*drWorkload{wa, wb, wc} {
			routes := nodeTableRoutes(topo, bindings[w.vpcName], w.tableID)
			for _, other := range []*drWorkload{wa, wb, wc} {
				if other == w {
					continue
				}
				framework.ExpectFalse(strings.Contains(routes, other.eipV4),
					"VPC "+w.vpcName+" table must not contain EIP of "+other.vpcName)
			}
		}

		ginkgo.By("Testing ingress connectivity to all EIPs with overlapping internal addresses")
		for _, w := range []*drWorkload{wa, wb, wc} {
			framework.WaitUntil(3*time.Second, 2*time.Minute, func(_ context.Context) (bool, error) {
				stdout, _, err := docker.Exec(topo.torID, nil, "ping", "-c", "3", "-W", "2", w.eipV4)
				if err != nil {
					return false, nil
				}
				return strings.Contains(string(stdout), " 0% packet loss"), nil
			}, "ToR reaches EIP "+w.eipV4)
		}

		ginkgo.By("Deleting the FRR agent pod on " + bindings[wa.vpcName] + " and verifying recovery")
		agentPod, err := f.DaemonSetClientNS(framework.FabricNamespace).GetPodOnNode(
			f.DaemonSetClientNS(framework.FabricNamespace).Get("fabric-frr-e2e"), bindings[wa.vpcName],
		)
		framework.ExpectNoError(err, "finding agent pod on binding chassis")
		f.PodClientNS(framework.FabricNamespace).DeleteSync(agentPod.Name)
		framework.WaitUntil(2*time.Second, 2*time.Minute, func(_ context.Context) (bool, error) {
			stdout, _, err := docker.Exec(topo.torID, nil, "vtysh", "-c", "show ip route bgp")
			if err != nil {
				return false, nil
			}
			return !strings.Contains(string(stdout), wa.eipV4+"/32"), nil
		}, "EIP of "+wa.vpcName+" withdrawn while its chassis agent pod is down")
		f.DaemonSetClientNS(framework.FabricNamespace).RolloutStatus("fabric-frr-e2e")
		for _, w := range []*drWorkload{wa, wb, wc} {
			waitTorLearnsEip(topo, w)
		}

		ginkgo.By("Failing over " + fromNode + ", the chassis of " + wa.vpcName + " and " + wb.vpcName)
		failOverGatewayNode(f, topo, []string{wa.vpcName, wb.vpcName}, fromNode)

		ginkgo.By("Verifying " + wa.vpcName + " and " + wb.vpcName + " are advertised from " + toNode)
		for _, w := range []*drWorkload{wa, wb} {
			framework.WaitUntil(3*time.Second, 3*time.Minute, func(_ context.Context) (bool, error) {
				return strings.Contains(nodeTableRoutes(topo, toNode, w.tableID), w.eipV4), nil
			}, "EIP of "+w.vpcName+" present in its own kernel table on "+toNode)
			framework.WaitUntil(3*time.Second, 3*time.Minute, func(_ context.Context) (bool, error) {
				stdout, _, err := docker.Exec(topo.torID, nil, "vtysh", "-c", "show bgp ipv4 unicast "+w.eipV4+"/32")
				if err != nil {
					return false, nil
				}
				return bgpPathFromPeer(string(stdout), topo.nodeIPMap[toNode]), nil
			}, "ToR path for EIP of "+w.vpcName+" comes from "+toNode)
		}

		ginkgo.By("Verifying " + wc.vpcName + " is still advertised from " + toNode)
		framework.WaitUntil(3*time.Second, 3*time.Minute, func(_ context.Context) (bool, error) {
			stdout, _, err := docker.Exec(topo.torID, nil, "vtysh", "-c", "show bgp ipv4 unicast "+wc.eipV4+"/32")
			if err != nil {
				return false, nil
			}
			return bgpPathFromPeer(string(stdout), topo.nodeIPMap[toNode]), nil
		}, "ToR path for EIP of "+wc.vpcName+" comes from "+toNode)

		ginkgo.By("Verifying every VPC table on " + toNode + " holds only its own EIP")
		for _, w := range []*drWorkload{wa, wb, wc} {
			routes := nodeTableRoutes(topo, toNode, w.tableID)
			framework.ExpectTrue(strings.Contains(routes, w.eipV4), "VPC "+w.vpcName+" table on "+toNode+" must hold its own EIP")
			for _, other := range []*drWorkload{wa, wb, wc} {
				if other == w {
					continue
				}
				framework.ExpectFalse(strings.Contains(routes, other.eipV4),
					"VPC "+w.vpcName+" table on "+toNode+" must not contain EIP of "+other.vpcName)
			}
		}

		ginkgo.By("Withdrawing " + wc.vpcName + ", the VPC native to " + toNode)
		setVpcStaticRoutes(f, wc.vpcName, nil)
		deleteFloatingIP(wc)
		framework.WaitUntil(2*time.Second, 2*time.Minute, func(_ context.Context) (bool, error) {
			stdout, _, err := docker.Exec(topo.torID, nil, "vtysh", "-c", "show ip route bgp")
			if err != nil {
				return false, nil
			}
			return !strings.Contains(string(stdout), wc.eipV4+"/32"), nil
		}, "EIP of "+wc.vpcName+" withdrawn on ToR")

		ginkgo.By("Verifying " + wa.vpcName + " and " + wb.vpcName + " keep their path after the withdrawal")
		for _, w := range []*drWorkload{wa, wb} {
			framework.WaitUntil(3*time.Second, 3*time.Minute, func(_ context.Context) (bool, error) {
				stdout, _, err := docker.Exec(topo.torID, nil, "vtysh", "-c", "show ip route bgp")
				if err != nil {
					return false, nil
				}
				if !strings.Contains(string(stdout), w.eipV4+"/32") || !strings.Contains(string(stdout), "via "+w.lrpIP) {
					return false, nil
				}
				stdout, _, err = docker.Exec(topo.torID, nil, "vtysh", "-c", "show bgp ipv4 unicast "+w.eipV4+"/32")
				if err != nil {
					return false, nil
				}
				return bgpPathFromPeer(string(stdout), topo.nodeIPMap[toNode]), nil
			}, "EIP of "+w.vpcName+" stays on the ToR from "+toNode+" after "+wc.vpcName+" is withdrawn")
		}
	})

	framework.ConformanceIt("should survive an ovs-ovn restart on a gateway node", func() {
		f.SkipVersionPriorTo(1, 17, "dynamic routing requires v1.17+")
		if !f.HasIPv4() {
			ginkgo.Skip("dynamic routing e2e test requires IPv4 support")
		}

		topo := setupTopology(f, 2, false)
		if len(topo.gwNodeNames) < 2 {
			ginkgo.Skip("the ovs-ovn restart test requires at least 2 gateway nodes")
		}

		restartNode, peerNode := topo.gwNodeNames[0], topo.gwNodeNames[1]
		nat := []apiv1.RedistributeType{apiv1.RedistributeNAT}
		wa := setupVpcWorkload(f, topo, vpcNameBoundTo(f, topo, restartNode), "ovnvrf1201", 1201, false,
			framework.RandomCIDR(f.ClusterIPFamily), "", nat)
		wb := setupVpcWorkload(f, topo, vpcNameBoundTo(f, topo, peerNode), "ovnvrf1202", 1202, false,
			framework.RandomCIDR(f.ClusterIPFamily), "", nat)

		deployAgent(f, topo)
		waitTorLearnsEip(topo, wa)
		waitTorLearnsEip(topo, wb)

		var boundA, boundB string
		framework.WaitUntil(2*time.Second, 2*time.Minute, func(_ context.Context) (bool, error) {
			boundA, boundB = bindingNode(topo, wa), bindingNode(topo, wb)
			return boundA != "" && boundB != "", nil
		}, "each VPC table holds its own EIP on a gateway chassis")

		layout := fmt.Sprintf("intended layout: %s binds %s, %s binds %s", wa.vpcName, restartNode, wb.vpcName, peerNode)
		ginkgo.By("Verifying the discovered bindings match the intended layout")
		framework.ExpectEqual(boundA, restartNode, layout)
		framework.ExpectEqual(boundB, peerNode, layout)

		dsClient := f.DaemonSetClientNS(framework.FabricNamespace)
		ovsPod, err := dsClient.GetPodOnNode(dsClient.Get(framework.DaemonSetOvsOvn), restartNode)
		framework.ExpectNoError(err, "finding the ovs-ovn pod on "+restartNode)

		ginkgo.By("Deleting ovs-ovn pod " + ovsPod.Name + " on " + restartNode)
		f.PodClientNS(framework.FabricNamespace).DeleteSync(ovsPod.Name)
		framework.WaitUntil(2*time.Second, 3*time.Minute, func(_ context.Context) (bool, error) {
			stdout, _, err := docker.Exec(topo.torID, nil, "vtysh", "-c", "show ip route bgp")
			if err != nil {
				return false, nil
			}
			routes := string(stdout)
			if !strings.Contains(routes, wb.eipV4+"/32") {
				return false, fmt.Errorf("EIP %s of %s left the ToR while ovs-ovn restarted on %s", wb.eipV4, wb.vpcName, restartNode)
			}
			return strings.Contains(routes, wa.eipV4+"/32") && strings.Contains(routes, "via "+wa.lrpIP), nil
		}, "EIP of "+wa.vpcName+" back on the ToR within three minutes while the EIP of "+wb.vpcName+" never left")

		dsClient.RolloutStatus(framework.DaemonSetOvsOvn)
		waitTorLearnsEip(topo, wa)
		waitTorLearnsEip(topo, wb)

		ginkgo.By("Verifying the ToR still learns the EIP of " + wb.vpcName + " from " + peerNode)
		stdout, _, err := docker.Exec(topo.torID, nil, "vtysh", "-c", "show bgp ipv4 unicast "+wb.eipV4+"/32")
		framework.ExpectNoError(err, "reading the ToR path of EIP "+wb.eipV4)
		framework.ExpectTrue(bgpPathFromPeer(string(stdout), topo.nodeIPMap[peerNode]),
			"ToR path for EIP of "+wb.vpcName+" must come from "+peerNode)

		deleteNatAndVerifyWithdrawal(topo, wa, nil)
	})
})

// Create each resource separately so a failure creating the pool still cleans
// up its transit network. Ginkgo deletes them in reverse dependency order.
func createNetworkResource(manifest string) {
	ginkgo.GinkgoHelper()

	e2ekubectl.RunKubectlOrDieInput("", manifest, "create", "-f", "-")
	ginkgo.DeferCleanup(func() {
		e2ekubectl.RunKubectlOrDieInput("", manifest, "delete", "-f", "-", "--ignore-not-found", "--timeout=2m")
	})
}

func createBGPPool(f *framework.Framework, useExternalNetworks bool) {
	ginkgo.GinkgoHelper()

	poolName := "lbpool-" + framework.RandomSuffix()
	if !useExternalNetworks {
		subnetName := poolName + "-subnet"
		ginkgo.By("Creating the provider-less pool subnet " + subnetName)
		subnet := framework.MakeSubnet(subnetName, "", lbPoolCIDR, "", "", "lb-pool.default", nil, nil, nil)
		_ = f.SubnetClient().CreateSync(subnet)
		ginkgo.DeferCleanup(func() {
			ginkgo.By("Deleting pool subnet " + subnetName)
			f.SubnetClient().DeleteSync(subnetName)
		})

		ginkgo.By("Creating BGP LoadBalancerPool " + poolName)
		createNetworkResource(fmt.Sprintf(`apiVersion: fabric.cloudyfolks.io/v1
kind: LoadBalancerPool
metadata:
  name: %s
spec:
  subnet: %s
  announce: bgp
  default: true
`, poolName, subnetName))
		return
	}

	transitName := poolName + "-transit"
	ginkgo.By("Creating transit network " + transitName)
	createNetworkResource(fmt.Sprintf(`apiVersion: network.cloudyfolks.io/v1
kind: ExternalNetwork
metadata:
  name: %s
spec:
  providerNetworkRef:
    name: %s
  cidrs: [%s]
  gateways: [%s]
  purpose: Transit
`, transitName, providerName, lbTransitCIDR, lbTransitGateway))

	ginkgo.By("Creating BGP ExternalNetwork " + poolName)
	createNetworkResource(fmt.Sprintf(`apiVersion: network.cloudyfolks.io/v1
kind: ExternalNetwork
metadata:
  name: %s
spec:
  cidrs: [%s]
  announce: BGP
  bgpTransitRef:
    name: %s
  default: true
`, poolName, lbPoolCIDR, transitName))
	for _, network := range []string{transitName, poolName} {
		framework.WaitUntil(2*time.Second, 2*time.Minute, func(_ context.Context) (bool, error) {
			name := e2ekubectl.RunKubectlOrDie("", "get", externalNetworks, network, "-o", "jsonpath={.status.ovnName}")
			return name != "", nil
		}, "external network "+network+" has its OVN record")
	}
}

func setupTopology(f *framework.Framework, gwNodeCount int, useExternalNetworks bool) *drTopology {
	ginkgo.GinkgoHelper()

	ginkgo.By("Checking VRF kernel support")
	kindNodes, err := kind.ListNodes(clusterName, "")
	framework.ExpectNoError(err)
	framework.ExpectNotEmpty(kindNodes)
	if _, _, err = kindNodes[0].Exec("ip", "link", "add", "vrf-probe", "type", "vrf", "table", "9999"); err != nil {
		ginkgo.Skip("VRF kernel module not available (modprobe vrf on the host), skipping dynamic routing test")
	}
	_, _, _ = kindNodes[0].Exec("ip", "link", "del", "vrf-probe")

	subnetClient := f.SubnetClient()
	vlanClient := f.VlanClient()

	dockerNetworkName := clusterName + "-dynamic-routing"
	ginkgo.By("Ensuring docker network " + dockerNetworkName + " exists")
	network, err := docker.NetworkCreate(dockerNetworkName, true, true)
	framework.ExpectNoError(err, "creating docker network "+dockerNetworkName)

	ginkgo.By("Connecting kind nodes to docker network " + dockerNetworkName)
	framework.ExpectNoError(kind.NetworkConnect(network.ID, kindNodes))
	kindNodes, err = kind.ListNodes(clusterName, "")
	framework.ExpectNoError(err)

	linkMap := make(map[string]*iproute.Link, len(kindNodes))
	nodeIPMap := make(map[string]string, len(kindNodes))
	for _, node := range kindNodes {
		links, err := node.ListLinks()
		framework.ExpectNoError(err)
		endpoint := node.NetworkSettings.Networks[dockerNetworkName]
		for _, link := range links {
			if link.Address == endpoint.MacAddress.String() {
				linkMap[node.Name()] = &link
				break
			}
		}
		framework.ExpectHaveKey(linkMap, node.Name())
		nodeIPMap[node.Name()] = endpoint.IPAddress.String()
	}

	if gwNodeCount > len(kindNodes) {
		gwNodeCount = len(kindNodes)
	}
	gwNodeNames := make([]string, 0, gwNodeCount)
	for _, node := range kindNodes[:gwNodeCount] {
		gwNodeName := node.Name()
		ginkgo.By("Labeling node " + gwNodeName + " as external gateway node")
		e2enode.AddOrUpdateLabelOnNode(f.ClientSet, gwNodeName, util.ExGatewayLabel, "true")
		ginkgo.DeferCleanup(func() {
			ginkgo.By("Removing external gateway label from node " + gwNodeName)
			e2enode.RemoveLabelOffNode(f.ClientSet, gwNodeName, util.ExGatewayLabel)
		})
		gwNodeNames = append(gwNodeNames, gwNodeName)
	}

	ginkgo.By("Creating provider network " + providerName)
	var defaultInterface string
	customInterfaces := make(map[string][]string)
	for node, link := range linkMap {
		if defaultInterface == "" {
			defaultInterface = link.IfName
		} else if link.IfName != defaultInterface {
			customInterfaces[link.IfName] = append(customInterfaces[link.IfName], node)
		}
	}
	pn := framework.MakeProviderNetwork(providerName, false, defaultInterface, customInterfaces, nil)
	if useExternalNetworks {
		// The transit network references a network v1 ProviderNetwork. Its
		// controller creates the fabric ProviderNetwork with the same name.
		spec, err := json.Marshal(pn.Spec)
		framework.ExpectNoError(err)
		createNetworkResource(fmt.Sprintf(`apiVersion: network.cloudyfolks.io/v1
kind: ProviderNetwork
metadata:
  name: %s
spec: %s
`, pn.Name, spec))
		e2ekubectl.RunKubectlOrDie("", "wait", "providernetworks.network.cloudyfolks.io", pn.Name, "--for=condition=Ready", "--timeout=2m")
	} else {
		_ = f.ProviderNetworkClient().CreateSync(pn)
		ginkgo.DeferCleanup(func() {
			ginkgo.By("Deleting provider network " + providerName)
			f.ProviderNetworkClient().DeleteSync(providerName)
		})
	}

	vlanName := "vlan-" + framework.RandomSuffix()
	ginkgo.By("Creating vlan " + vlanName)
	vlan := framework.MakeVlan(vlanName, providerName, 0)
	_ = vlanClient.Create(vlan)
	ginkgo.DeferCleanup(func() {
		ginkgo.By("Deleting vlan " + vlanName)
		vlanClient.Delete(vlanName)
	})

	torName := "dynamic-routing-tor-" + framework.RandomSuffix()
	ginkgo.By("Creating FRR ToR container " + torName)
	torInfo, err := docker.ContainerCreate(torName, frrImage, dockerNetworkName, []string{"sleep", "infinity"})
	framework.ExpectNoError(err, "creating FRR ToR container")
	ginkgo.DeferCleanup(func() {
		ginkgo.By("Deleting FRR ToR container " + torName)
		framework.ExpectNoError(docker.ContainerRemove(torInfo.ID))
	})
	torIP := torInfo.NetworkSettings.Networks[dockerNetworkName].IPAddress.String()
	framework.ExpectNotEmpty(torIP)
	framework.Logf("ToR IP: %s", torIP)
	network, err = docker.NetworkInspect(dockerNetworkName)
	framework.ExpectNoError(err)

	externalSubnetName := "external"
	ginkgo.By("Creating external subnet " + externalSubnetName)
	externalSubnet := generateSubnetFromDockerNetwork(externalSubnetName, network)
	externalSubnet.Spec.Vlan = vlanName
	floatingIPs := reserveFloatingIPs(externalSubnet)
	_ = subnetClient.CreateSync(externalSubnet)
	ginkgo.DeferCleanup(func() {
		ginkgo.By("Deleting external subnet " + externalSubnetName)
		subnetClient.DeleteSync(externalSubnetName)
	})

	ginkgo.By("Ensuring node addresses are present on the external bridge")
	prefixLen := strings.Split(externalSubnet.Spec.CIDRBlock, "/")[1]
	bridgeName := "br-" + providerName
	for _, node := range kindNodes {
		nodeAddr := nodeIPMap[node.Name()] + "/" + prefixLen
		framework.WaitUntil(2*time.Second, 2*time.Minute, func(_ context.Context) (bool, error) {
			if _, _, err := node.Exec("ip", "link", "show", bridgeName); err != nil {
				return false, nil
			}
			_, _, err := node.Exec("ip", "addr", "replace", nodeAddr, "dev", bridgeName)
			return err == nil, nil
		}, "node address "+nodeAddr+" present on "+bridgeName)
	}

	ginkgo.By("Configuring FRR on ToR container")
	torConf := fmt.Sprintf(`frr defaults datacenter
router bgp %d
 bgp router-id %s
 no bgp ebgp-requires-policy
 neighbor CHASSIS peer-group
 neighbor CHASSIS remote-as %d
 bgp listen range %s peer-group CHASSIS
 address-family ipv4 unicast
  redistribute connected
 exit-address-family
`, peerASN, torIP, localASN, externalSubnet.Spec.CIDRBlock)
	startFRRInDockerContainer(torInfo.ID, torConf)
	_, _, err = docker.Exec(torInfo.ID, nil, "ip", "addr", "add", remoteLoopbackIP+"/32", "dev", "lo")
	framework.ExpectNoError(err, "adding loopback address on ToR")
	_, _, err = docker.Exec(torInfo.ID, nil, "sysctl", "-w", "net.ipv4.ip_forward=1")
	framework.ExpectNoError(err, "enabling ip forwarding on ToR")

	return &drTopology{
		kindNodes:          kindNodes,
		nodeIPMap:          nodeIPMap,
		gwNodeNames:        gwNodeNames,
		torID:              torInfo.ID,
		torIP:              torIP,
		externalSubnetName: externalSubnetName,
		externalCIDR:       externalSubnet.Spec.CIDRBlock,
		externalGateway:    externalSubnet.Spec.Gateway,
		floatingIPs:        floatingIPs,
	}
}

// Reserve one address per concurrent workload before IPAM assigns router ports.
// The gateway and attached Docker containers are already in excludeIps.
func reserveFloatingIPs(subnet *apiv1.Subnet) []string {
	ginkgo.GinkgoHelper()

	const count = 3 // The overlapping-subnets spec creates three VPCs.
	last, err := util.LastIP(subnet.Spec.CIDRBlock)
	framework.ExpectNoError(err)
	base := netip.MustParsePrefix(subnet.Spec.CIDRBlock).Masked().Addr()
	ips := make([]string, 0, count)
	for ip := netip.MustParseAddr(last); ip.Compare(base) > 0 && len(ips) < count; ip = ip.Prev() {
		if !slices.Contains(subnet.Spec.ExcludeIps, ip.String()) {
			ips = append(ips, ip.String())
		}
	}
	framework.ExpectHaveLen(ips, count, "free floating IPs in "+subnet.Spec.CIDRBlock)
	subnet.Spec.ExcludeIps = append(subnet.Spec.ExcludeIps, ips...)
	return ips
}

// The base branch builds the suite even when the cluster runs a newer API.
// Check the schema, since a new VPC may not have published its ports yet.
func waitForRouterPortIP(vpcName, subnetName string) string {
	ginkgo.GinkgoHelper()

	portType := e2ekubectl.RunKubectlOrDie("", "get", "crd", "vpcs.fabric.cloudyfolks.io", "-o",
		`jsonpath={.spec.versions[?(@.name=="v1")].schema.openAPIV3Schema.properties.status.properties.externalPorts.type}`)
	args := []string{"get", "vpc", vpcName, "-o", fmt.Sprintf(`jsonpath={.status.externalPorts[?(@.subnet==%q)].ip}`, subnetName)}
	if portType == "" {
		args = []string{"get", "ovn-eips.fabric.cloudyfolks.io", vpcName + "-" + subnetName, "--ignore-not-found", "-o", "jsonpath={.status.v4Ip}"}
	}

	var ip string
	framework.WaitUntil(2*time.Second, 2*time.Minute, func(_ context.Context) (bool, error) {
		address := e2ekubectl.RunKubectlOrDie("", args...)
		ip, _ = util.SplitStringIP(strings.TrimSpace(address))
		return ip != "", nil
	}, "VPC "+vpcName+" has an IPv4 router port on "+subnetName)
	return ip
}

func setupVpcWorkload(f *framework.Framework, topo *drTopology, vpcName, vrf string, tableID uint32, maintainVrf bool, cidr, podIP string, redistribute []apiv1.RedistributeType) *drWorkload {
	ginkgo.GinkgoHelper()

	namespaceName := f.Namespace.Name
	vpcClient := f.VpcClient()
	subnetClient := f.SubnetClient()
	podClient := f.PodClient()

	w := &drWorkload{vpcName: vpcName, vrfName: vrf, tableID: tableID}

	ginkgo.By("Creating VPC " + w.vpcName + " with dynamic routing enabled")
	vpc := &apiv1.Vpc{
		ObjectMeta: metav1.ObjectMeta{Name: w.vpcName},
		Spec: apiv1.VpcSpec{
			EnableExternal: true,
			DynamicRouting: &apiv1.VpcDynamicRouting{
				Enabled:      true,
				Redistribute: redistribute,
				LocalOnly:    true,
				MaintainVrf:  maintainVrf,
				VrfName:      vrf,
				VrfID:        tableID,
			},
		},
	}
	_ = vpcClient.CreateSync(vpc)
	ginkgo.DeferCleanup(func() {
		ginkgo.By("Deleting VPC " + w.vpcName)
		vpcClient.DeleteSync(w.vpcName)
	})

	internalSubnetName := "int-" + framework.RandomSuffix()
	ginkgo.By("Creating internal subnet " + internalSubnetName + " with CIDR " + cidr)
	w.internalSubnetName = internalSubnetName
	internalSubnet := framework.MakeSubnet(internalSubnetName, "", cidr, "", w.vpcName, "", nil, nil, nil)
	_ = subnetClient.CreateSync(internalSubnet)
	ginkgo.DeferCleanup(func() {
		ginkgo.By("Deleting internal subnet " + internalSubnetName)
		subnetClient.DeleteSync(internalSubnetName)
	})

	w.workloadPodName = "workload-" + framework.RandomSuffix()
	ginkgo.By("Creating workload pod " + w.workloadPodName)
	annotations := map[string]string{util.LogicalSwitchAnnotation: internalSubnetName}
	if podIP != "" {
		annotations[util.IPAddressAnnotation] = podIP
	}
	workloadPod := framework.MakePrivilegedPod(namespaceName, w.workloadPodName, nil, annotations, f.FabricImage, []string{"sleep", "infinity"}, nil)
	workloadPod = podClient.CreateSync(workloadPod)
	ginkgo.DeferCleanup(func() {
		ginkgo.By("Deleting workload pod " + w.workloadPodName)
		podClient.DeleteSync(w.workloadPodName)
	})
	w.workloadIP = workloadPod.Status.PodIP
	framework.Logf("workload pod IP: %s", w.workloadIP)

	ginkgo.By("Waiting for the external router port of VPC " + w.vpcName)
	w.lrpIP = waitForRouterPortIP(w.vpcName, topo.externalSubnetName)
	framework.Logf("VPC external LRP IP: %s", w.lrpIP)

	framework.ExpectNotEmpty(topo.floatingIPs, "floating addresses left")
	w.eipV4, topo.floatingIPs = topo.floatingIPs[0], topo.floatingIPs[1:]
	// Dynamic routing consumes the NAT row directly on both API versions.
	ginkgo.By("Adding a floating IP " + w.eipV4 + " to " + w.workloadIP)
	nbctl("--gateway-port="+w.vpcName+"-"+topo.externalSubnetName, "lr-nat-add", w.vpcName, "dnat_and_snat", w.eipV4, w.workloadIP)
	w.natCreated = true
	ginkgo.DeferCleanup(func() {
		if w.natCreated {
			deleteFloatingIP(w)
		}
	})

	return w
}

func nbctl(args ...string) {
	ginkgo.GinkgoHelper()

	_, _, err := framework.NBExec(append([]string{"ovn-nbctl"}, args...)...)
	framework.ExpectNoError(err)
}

func deleteFloatingIP(w *drWorkload) {
	ginkgo.GinkgoHelper()

	nbctl("--if-exists", "lr-nat-del", w.vpcName, "dnat_and_snat", w.eipV4)
	w.natCreated = false
}

func deleteNatAndVerifyWithdrawal(topo *drTopology, w *drWorkload, vrfRoutes func() (string, error)) {
	ginkgo.GinkgoHelper()

	ginkgo.By("Deleting the floating IP " + w.eipV4 + " to verify route withdrawal")
	deleteFloatingIP(w)

	if vrfRoutes != nil {
		ginkgo.By("Verifying the advertised route is withdrawn from the VRF kernel table")
		framework.WaitUntil(2*time.Second, 2*time.Minute, func(_ context.Context) (bool, error) {
			stdout, err := vrfRoutes()
			if err != nil {
				return false, nil
			}
			return !strings.Contains(stdout, w.eipV4), nil
		}, "advertised route removed from VRF kernel table")
	}

	ginkgo.By("Verifying the route is withdrawn on the ToR")
	framework.WaitUntil(2*time.Second, 2*time.Minute, func(_ context.Context) (bool, error) {
		stdout, _, err := docker.Exec(topo.torID, nil, "vtysh", "-c", "show ip route bgp")
		if err != nil {
			return false, nil
		}
		return !strings.Contains(string(stdout), w.eipV4+"/32"), nil
	}, "EIP route withdrawn on ToR")
}

func makeAgentDaemonSet(name, fabricImage string) *appsv1.DaemonSet {
	nodeNameEnv := corev1.EnvVar{
		Name: "NODE_NAME",
		ValueFrom: &corev1.EnvVarSource{
			FieldRef: &corev1.ObjectFieldSelector{FieldPath: "spec.nodeName"},
		},
	}
	frrVolumeMount := corev1.VolumeMount{Name: "frr-config", MountPath: "/etc/frr"}
	labels := map[string]string{"app": name}

	return &appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: framework.FabricNamespace},
		Spec: appsv1.DaemonSetSpec{
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					HostNetwork:                  true,
					ServiceAccountName:           name,
					AutomountServiceAccountToken: new(false),
					NodeSelector:                 map[string]string{util.ExGatewayLabel: "true"},
					Tolerations:                  []corev1.Toleration{{Operator: corev1.TolerationOpExists}},
					SecurityContext: &corev1.PodSecurityContext{
						SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
					},
					InitContainers: []corev1.Container{{
						Name:         "init-frr",
						Image:        fabricImage,
						Command:      []string{"/fabric/fabric-frr", "init"},
						Env:          []corev1.EnvVar{nodeNameEnv},
						VolumeMounts: []corev1.VolumeMount{frrVolumeMount},
					}},
					Containers: []corev1.Container{{
						Name:    "frr",
						Image:   frrImage,
						Command: []string{"/bin/sh", "-c", "/usr/lib/frr/docker-start & exec sh /etc/frr/fabric-reload.sh"},
						SecurityContext: &corev1.SecurityContext{
							Capabilities: &corev1.Capabilities{
								Add: []corev1.Capability{"NET_ADMIN", "NET_RAW", "NET_BIND_SERVICE", "SYS_ADMIN"},
							},
						},
						VolumeMounts: []corev1.VolumeMount{frrVolumeMount},
					}, {
						Name:    "fabric-frr",
						Image:   fabricImage,
						Command: []string{"/fabric/fabric-frr"},
						Env:     []corev1.EnvVar{nodeNameEnv},
						VolumeMounts: []corev1.VolumeMount{frrVolumeMount, {
							Name:      "fabric-log",
							MountPath: "/var/log/fabric",
						}, {
							Name:      "serviceaccount",
							MountPath: "/var/run/secrets/kubernetes.io/serviceaccount",
							ReadOnly:  true,
						}},
					}},
					Volumes: []corev1.Volume{{
						Name:         "frr-config",
						VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
					}, {
						Name:         "fabric-log",
						VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
					}, {
						Name: "serviceaccount",
						VolumeSource: corev1.VolumeSource{
							Projected: &corev1.ProjectedVolumeSource{
								Sources: []corev1.VolumeProjection{{
									ServiceAccountToken: &corev1.ServiceAccountTokenProjection{
										Path:              "token",
										ExpirationSeconds: new(int64(3600)),
									},
								}, {
									ConfigMap: &corev1.ConfigMapProjection{
										LocalObjectReference: corev1.LocalObjectReference{Name: "kube-root-ca.crt"},
										Items:                []corev1.KeyToPath{{Key: "ca.crt", Path: "ca.crt"}},
									},
								}, {
									DownwardAPI: &corev1.DownwardAPIProjection{
										Items: []corev1.DownwardAPIVolumeFile{{
											Path:     "namespace",
											FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.namespace"},
										}},
									},
								}},
							},
						},
					}},
				},
			},
		},
	}
}

func deployAgent(f *framework.Framework, topo *drTopology) {
	ginkgo.GinkgoHelper()

	bgpConfName := "fabric-frr-" + framework.RandomSuffix()
	ginkgo.By("Creating BgpConf " + bgpConfName)
	bgpConfClient := f.BgpConfClient()
	bgpConf := &apiv1.BgpConf{
		ObjectMeta: metav1.ObjectMeta{Name: bgpConfName},
		Spec: apiv1.BgpConfSpec{
			LocalASN:        localASN,
			PeerASN:         peerASN,
			NodeSelector:    map[string]string{util.ExGatewayLabel: "true"},
			Peers:           []apiv1.BgpPeer{{Address: topo.torIP}},
			AdvertiseFilter: []string{topo.externalCIDR + " ge 32 le 32"},
		},
	}
	_ = bgpConfClient.Create(bgpConf)
	ginkgo.DeferCleanup(func() {
		ginkgo.By("Deleting BgpConf " + bgpConfName)
		bgpConfClient.Delete(bgpConfName)
	})

	agentName := "fabric-frr-e2e"
	ginkgo.By("Creating RBAC for agent " + agentName)
	sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: agentName, Namespace: framework.FabricNamespace}}
	_, err := f.ClientSet.CoreV1().ServiceAccounts(framework.FabricNamespace).Create(context.TODO(), sa, metav1.CreateOptions{})
	framework.ExpectNoError(err, "creating agent service account")
	ginkgo.DeferCleanup(func() {
		framework.ExpectNoError(f.ClientSet.CoreV1().ServiceAccounts(framework.FabricNamespace).Delete(context.TODO(), agentName, metav1.DeleteOptions{}))
	})
	role := &rbacv1.ClusterRole{
		ObjectMeta: metav1.ObjectMeta{Name: agentName},
		Rules: []rbacv1.PolicyRule{{
			APIGroups: []string{"fabric.cloudyfolks.io"},
			Resources: []string{"bgp-confs", "vpcs", "ovn-eips", "loadbalancer-pools", "subnets"},
			Verbs:     []string{"get", "list", "watch"},
		}, {
			APIGroups: []string{"network.cloudyfolks.io"},
			Resources: []string{"externalnetworks"},
			Verbs:     []string{"get", "list", "watch"},
		}, {
			APIGroups: []string{"fabric.cloudyfolks.io"},
			Resources: []string{"bgp-confs/status"},
			Verbs:     []string{"get", "update", "patch"},
		}, {
			APIGroups: []string{""},
			Resources: []string{"nodes", "pods"},
			Verbs:     []string{"get", "list", "watch"},
		}},
	}
	_, err = f.ClientSet.RbacV1().ClusterRoles().Create(context.TODO(), role, metav1.CreateOptions{})
	framework.ExpectNoError(err, "creating agent cluster role")
	ginkgo.DeferCleanup(func() {
		framework.ExpectNoError(f.ClientSet.RbacV1().ClusterRoles().Delete(context.TODO(), agentName, metav1.DeleteOptions{}))
	})
	binding := &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: agentName},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: agentName},
		Subjects:   []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: agentName, Namespace: framework.FabricNamespace}},
	}
	_, err = f.ClientSet.RbacV1().ClusterRoleBindings().Create(context.TODO(), binding, metav1.CreateOptions{})
	framework.ExpectNoError(err, "creating agent cluster role binding")
	ginkgo.DeferCleanup(func() {
		framework.ExpectNoError(f.ClientSet.RbacV1().ClusterRoleBindings().Delete(context.TODO(), agentName, metav1.DeleteOptions{}))
	})

	ginkgo.By("Deploying agent DaemonSet " + agentName)
	agentDS := makeAgentDaemonSet(agentName, f.FabricImage)
	_, err = f.ClientSet.AppsV1().DaemonSets(framework.FabricNamespace).Create(context.TODO(), agentDS, metav1.CreateOptions{})
	framework.ExpectNoError(err, "creating agent daemonset")
	ginkgo.DeferCleanup(func() {
		ginkgo.By("Deleting agent DaemonSet " + agentName)
		err := f.ClientSet.AppsV1().DaemonSets(framework.FabricNamespace).Delete(context.TODO(), agentName, metav1.DeleteOptions{})
		framework.ExpectNoError(err, "deleting agent daemonset")
	})
	f.DaemonSetClientNS(framework.FabricNamespace).RolloutStatus(agentName)
	ginkgo.DeferCleanup(dumpAgentFrrState, f, topo)
	ginkgo.DeferCleanup(dumpOvnDynamicRoutingState, f)
}

func setVpcStaticRoutes(f *framework.Framework, vpcName string, routes []*apiv1.StaticRoute) {
	ginkgo.GinkgoHelper()

	vpc := f.VpcClient().Get(vpcName).DeepCopy()
	vpc.Spec.StaticRoutes = routes
	_, err := f.FabricClientSet.FabricV1().Vpcs().Update(context.TODO(), vpc, metav1.UpdateOptions{})
	framework.ExpectNoError(err, "updating static routes of vpc "+vpcName)
}

func eipStaticRoute(w *drWorkload, topo *drTopology) *apiv1.StaticRoute {
	return &apiv1.StaticRoute{
		Policy:    apiv1.PolicyDst,
		CIDR:      w.eipV4 + "/32",
		NextHopIP: topo.externalGateway,
	}
}

func vpcNameBoundTo(f *framework.Framework, topo *drTopology, nodeName string) string {
	ginkgo.GinkgoHelper()

	chassises := make([]string, 0, len(topo.gwNodeNames))
	var target string
	for _, gwName := range topo.gwNodeNames {
		chassis := chassisOfNode(f, gwName)
		chassises = append(chassises, chassis)
		if gwName == nodeName {
			target = chassis
		}
	}
	framework.ExpectNotEmpty(target, "node "+nodeName+" must be an external gateway node")

	const candidates = 100
	for range candidates {
		name := "vpc-" + framework.RandomSuffix()
		if !slices.ContainsFunc(chassises, func(chassis string) bool {
			return util.Sha256Hash([]byte(name+chassis)) < util.Sha256Hash([]byte(name+target))
		}) {
			return name
		}
	}
	framework.Failf("none of %d candidate names binds the gateway chassis of node %s", candidates, nodeName)
	return ""
}

func bindingNode(topo *drTopology, w *drWorkload) string {
	for _, gwName := range topo.gwNodeNames {
		if strings.Contains(nodeTableRoutes(topo, gwName, w.tableID), w.eipV4) {
			return gwName
		}
	}
	return ""
}

func nodeTableRoutes(topo *drTopology, nodeName string, tableID uint32) string {
	for _, node := range topo.kindNodes {
		if node.Name() != nodeName {
			continue
		}
		stdout, _, err := node.Exec("ip", "route", "show", "table", strconv.FormatUint(uint64(tableID), 10))
		if err != nil {
			return ""
		}
		return string(stdout)
	}
	return ""
}

func waitTorLearnsEip(topo *drTopology, w *drWorkload) {
	ginkgo.GinkgoHelper()

	ginkgo.By("Verifying ToR learns EIP " + w.eipV4 + " via LRP " + w.lrpIP)
	framework.WaitUntil(3*time.Second, 3*time.Minute, func(_ context.Context) (bool, error) {
		stdout, _, err := docker.Exec(topo.torID, nil, "vtysh", "-c", "show ip route bgp")
		if err != nil {
			return false, nil
		}
		return strings.Contains(string(stdout), w.eipV4+"/32") && strings.Contains(string(stdout), "via "+w.lrpIP), nil
	}, "ToR learned EIP "+w.eipV4+" via the owning VPC LRP")
}

func dumpOvnDynamicRoutingState(f *framework.Framework) {
	if !ginkgo.CurrentSpecReport().Failed() {
		return
	}
	pod := getOvnCentralPod(f)
	for _, cmd := range []string{
		"ovn-nbctl --no-leader-only --format=csv --no-heading --columns=name,options list Logical_Router",
		"ovn-nbctl --no-leader-only --format=csv --no-heading --columns=name,load_balancer list Logical_Router",
		"ovn-nbctl --no-leader-only --format=csv --no-heading --columns=name,vips,options list Load_Balancer",
		"ovn-sbctl --no-leader-only --format=csv --no-heading --columns=ip_prefix,logical_port,tracked_port list Advertised_Route",
	} {
		out, errOut, err := framework.ExecCommandInContainer(f, framework.FabricNamespace, pod, "ovn-central", "sh", "-c", cmd)
		framework.Logf("ovn dump [%s]:\n%s%s (err=%v)", cmd, out, errOut, err)
	}
}

func dumpAgentFrrState(f *framework.Framework, topo *drTopology) {
	if !ginkgo.CurrentSpecReport().Failed() {
		return
	}
	for _, gwName := range topo.gwNodeNames {
		ds := f.DaemonSetClientNS(framework.FabricNamespace).Get("fabric-frr-e2e")
		pod, err := f.DaemonSetClientNS(framework.FabricNamespace).GetPodOnNode(ds, gwName)
		if err != nil {
			framework.Logf("no agent pod on %s: %v", gwName, err)
			continue
		}
		for _, cmd := range [][]string{
			{"cat", "/etc/frr/.fabric-frr-result"},
			{"cat", "/etc/frr/.fabric-frr-applied"},
			{"vtysh", "-c", "show running-config"},
			{"vtysh", "-c", "show bgp vrf all summary"},
			{"vtysh", "-c", "show bgp vrf all ipv4 unicast"},
			{"vtysh", "-c", "show ip route vrf all"},
			{"ip", "-o", "link", "show", "type", "vrf"},
		} {
			out, errOut, err := framework.ExecCommandInContainer(f, framework.FabricNamespace, pod.Name, "frr", cmd...)
			framework.Logf("agent %s %v:\n%s%s (err=%v)", gwName, cmd, out, errOut, err)
		}
	}
}

func ovnLbSvcEnabled(f *framework.Framework) bool {
	ginkgo.GinkgoHelper()

	deploy, err := f.ClientSet.AppsV1().Deployments(framework.FabricNamespace).Get(context.TODO(), "fabric-controller", metav1.GetOptions{})
	framework.ExpectNoError(err, "getting the fabric-controller deployment")
	for _, container := range deploy.Spec.Template.Spec.Containers {
		if slices.Contains(container.Args, "--enable-ovn-lb-svc=true") {
			return true
		}
	}
	return false
}

func chassisOfNode(f *framework.Framework, nodeName string) string {
	ginkgo.GinkgoHelper()

	chassisName, _, err := framework.ExecCommandInContainer(f, framework.FabricNamespace, getOvnCentralPod(f), "ovn-central",
		"ovn-sbctl", "--data=bare", "--no-heading", "--columns=name", "find", "chassis", "hostname="+nodeName)
	framework.ExpectNoError(err, "resolving chassis name")
	chassisName = strings.TrimSpace(chassisName)
	framework.ExpectNotEmpty(chassisName)
	return chassisName
}

func lrpGatewayChassis(f *framework.Framework, lrpName string) string {
	ginkgo.GinkgoHelper()

	stdout, _, err := framework.ExecCommandInContainer(f, framework.FabricNamespace, getOvnCentralPod(f), "ovn-central",
		"ovn-nbctl", "lrp-get-gateway-chassis", lrpName)
	framework.ExpectNoError(err, "reading gateway chassis of "+lrpName)
	return stdout
}

func failOverGatewayNode(f *framework.Framework, topo *drTopology, vpcNames []string, fromNode string) {
	ginkgo.GinkgoHelper()

	chassisName := chassisOfNode(f, fromNode)

	ginkgo.By("Removing the external gateway label from node " + fromNode)
	e2enode.RemoveLabelOffNode(f.ClientSet, fromNode, util.ExGatewayLabel)
	ginkgo.DeferCleanup(func() {
		ginkgo.By("Restoring the external gateway label on node " + fromNode)
		e2enode.AddOrUpdateLabelOnNode(f.ClientSet, fromNode, util.ExGatewayLabel, "true")
	})

	for _, vpcName := range vpcNames {
		lrpName := fmt.Sprintf("%s-%s", vpcName, topo.externalSubnetName)
		ginkgo.By("Waiting for lrp " + lrpName + " to drop chassis " + chassisName)
		framework.WaitUntil(2*time.Second, 3*time.Minute, func(_ context.Context) (bool, error) {
			return !strings.Contains(lrpGatewayChassis(f, lrpName), chassisName), nil
		}, "lrp "+lrpName+" no longer points at the chassis of "+fromNode)
	}
}

func bgpPathFromPeer(showOutput, peerIP string) bool {
	for line := range strings.SplitSeq(showOutput, "\n") {
		if strings.Contains(line, " from ") && strings.Contains(line, peerIP) {
			return true
		}
	}
	return false
}

func getOvnCentralPod(f *framework.Framework) string {
	ginkgo.GinkgoHelper()

	pods, err := f.ClientSet.CoreV1().Pods(framework.FabricNamespace).List(context.TODO(), metav1.ListOptions{
		LabelSelector: "app=ovn-central",
	})
	framework.ExpectNoError(err, "listing ovn-central pods")
	framework.ExpectNotEmpty(pods.Items)
	return pods.Items[0].Name
}

func generateSubnetFromDockerNetwork(subnetName string, network *dockernetwork.Inspect) *apiv1.Subnet {
	ginkgo.GinkgoHelper()

	var cidrV4, gatewayV4 string
	for _, config := range network.IPAM.Config {
		if util.CheckProtocol(config.Subnet.String()) == apiv1.ProtocolIPv4 {
			cidrV4 = config.Subnet.String()
			gatewayV4 = config.Gateway.String()
		}
	}
	framework.ExpectNotEmpty(cidrV4)

	excludeIPs := make([]string, 0, len(network.Containers)+1)
	excludeIPs = append(excludeIPs, gatewayV4)
	for _, container := range network.Containers {
		if container.IPv4Address.IsValid() {
			excludeIPs = append(excludeIPs, container.IPv4Address.Addr().String())
		}
	}

	subnet := framework.MakeSubnet(subnetName, "", cidrV4, gatewayV4, "", "", excludeIPs, nil, nil)
	subnet.Spec.DisableGatewayCheck = true
	return subnet
}

func startFRRInPod(f *framework.Framework, namespace, podName, conf string) {
	ginkgo.GinkgoHelper()

	_, _, err := framework.ExecShellInContainer(f, namespace, podName, chassisContainer,
		"sed -i -e 's/^bgpd=no/bgpd=yes/' /etc/frr/daemons && touch /etc/frr/vtysh.conf")
	framework.ExpectNoError(err, "enabling bgpd on chassis pod")

	encoded := base64.StdEncoding.EncodeToString([]byte(conf))
	_, _, err = framework.ExecShellInContainer(f, namespace, podName, chassisContainer,
		fmt.Sprintf("echo '%s' | base64 -d > /etc/frr/frr.conf", encoded))
	framework.ExpectNoError(err, "writing frr.conf on chassis pod")

	_, _, err = framework.ExecShellInContainer(f, namespace, podName, chassisContainer,
		"nohup /usr/lib/frr/docker-start > /dev/null 2>&1 &")
	framework.ExpectNoError(err, "starting FRR on chassis pod")
}

func startFRRInDockerContainer(containerID, conf string) {
	ginkgo.GinkgoHelper()

	_, _, err := docker.Exec(containerID, nil, "sh", "-c",
		"sed -i -e 's/^bgpd=no/bgpd=yes/' /etc/frr/daemons && touch /etc/frr/vtysh.conf")
	framework.ExpectNoError(err, "enabling bgpd on ToR container")

	encoded := base64.StdEncoding.EncodeToString([]byte(conf))
	_, _, err = docker.Exec(containerID, nil, "sh", "-c",
		fmt.Sprintf("echo '%s' | base64 -d > /etc/frr/frr.conf", encoded))
	framework.ExpectNoError(err, "writing frr.conf on ToR container")

	_, _, err = docker.Exec(containerID, nil, "sh", "-c", "nohup /usr/lib/frr/docker-start > /dev/null 2>&1 &")
	framework.ExpectNoError(err, "starting FRR on ToR container")
}
