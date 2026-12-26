package vpc_dynamic_routing

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/netip"
	"os"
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
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/component-base/logs"
	"k8s.io/klog/v2"
	podutil "k8s.io/kubernetes/pkg/api/v1/pod"
	commontest "k8s.io/kubernetes/test/e2e/common"
	k8sframework "k8s.io/kubernetes/test/e2e/framework"
	"k8s.io/kubernetes/test/e2e/framework/config"
	e2ekubectl "k8s.io/kubernetes/test/e2e/framework/kubectl"
	e2enode "k8s.io/kubernetes/test/e2e/framework/node"
	e2epodoutput "k8s.io/kubernetes/test/e2e/framework/pod/output"
	"k8s.io/utils/ptr"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/ginkgo/v2/types"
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

const (
	natCase       = "routing-nat"
	failoverCase  = "routing-gateway-failover"
	lbCase        = "routing-load-balancer"
	isolationCase = "routing-isolation"
	restartCase   = "routing-ovs-restart"
)

func routingCI() bool {
	ci := os.Getenv("CI")
	return os.Getenv("GITHUB_ACTIONS") == "true" || ci != "" && ci != "false" && ci != "0"
}

func routingPrerequisite(ok bool, reason string) {
	ginkgo.GinkgoHelper()

	if ok {
		return
	}
	if routingCI() {
		ginkgo.Fail(reason)
	}
	ginkgo.Skip(reason)
}

// --fail-on-empty checks selection before execution. The combined report
// also catches partial runs, including filtered, pending and skipped cases.
var _ = ginkgo.ReportAfterSuite("All dynamic routing cases passed in CI", func(report ginkgo.Report) {
	if routingCI() {
		if missing := missingRoutingCases(report.SpecReports); len(missing) != 0 {
			ginkgo.Fail("required dynamic routing cases did not pass: " + strings.Join(missing, ", "))
		}
	}
})

func missingRoutingCases(reports types.SpecReports) []string {
	missing := []string{natCase, failoverCase, lbCase, isolationCase, restartCase}
	for _, spec := range reports.WithLeafNodeType(types.NodeTypeIt) {
		if spec.State != types.SpecStatePassed {
			continue
		}
		for i, label := range missing {
			if slices.Contains(spec.LeafNodeLabels, label) {
				missing = slices.Delete(missing, i, i+1)
				break
			}
		}
	}
	return missing
}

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
	framework.ExpectNotEmpty(k8sNodes.Items, "dynamic routing needs a ready schedulable kind node")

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
	workloadNode       string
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

	ginkgo.BeforeEach(func() {
		routingPrerequisite(!f.VersionPriorTo(1, 17), "dynamic routing requires v1.17+")
		routingPrerequisite(f.HasIPv4(), "dynamic routing e2e test requires IPv4 support")
	})

	framework.ConformanceIt("should advertise NAT addresses and learn fabric routes via FRR", ginkgo.Label(natCase), func() {
		topo := setupTopology(f, 1, false, "")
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

		waitTorLearnsEip(topo, w)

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

	framework.ConformanceIt("should manage FRR via fabric-frr agent with gateway failover", ginkgo.Label(failoverCase), func() {
		topo := setupTopology(f, 2, false, "")
		w := setupVpcWorkload(f, topo, "vpc-"+framework.RandomSuffix(), agentVrfName, agentVrfID, false, framework.RandomCIDR(f.ClusterIPFamily), "", []apiv1.RedistributeType{apiv1.RedistributeNAT})
		deployAgent(f, topo)

		waitTorLearnsEip(topo, w)

		ginkgo.By("Verifying the advertise filter suppresses non-host routes")
		table, err := readTorTable(topo)
		framework.ExpectNoError(err)
		framework.ExpectFalse(table.advertised(topo, topo.externalCIDR), "external subnet CIDR must not be advertised")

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

	framework.ConformanceIt("should announce a loadbalancer service vip over BGP", ginkgo.Label(lbCase), func() {
		routingPrerequisite(ovnLbSvcEnabled(f), "the fabric-controller needs --enable-ovn-lb-svc=true and --enable-lb=true")

		useExternalNetworks := e2ekubectl.RunKubectlOrDie("", "get", "crd", externalNetworks, "--ignore-not-found", "-o", "name") != ""
		topo := setupTopology(f, 1, useExternalNetworks, "")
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

		waitTorRoute(topo, vip, w.lrpIP, "")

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
		waitTorWithdrawal(topo, vip)
	})

	framework.ConformanceIt("should isolate multiple VPCs with overlapping subnets via fabric-frr agent", ginkgo.Label(isolationCase), func() {
		topo := setupTopology(f, 2, false, "")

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
		table, err := readTorTable(topo)
		framework.ExpectNoError(err)
		for _, forbidden := range []string{sharedCIDR, "10.200.0.0/24", topo.externalCIDR} {
			framework.ExpectFalse(table.advertised(topo, forbidden), "CIDR "+forbidden+" must not be advertised")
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
		waitTorWithdrawal(topo, wa.eipV4)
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
			waitTorPeer(topo, w, toNode)
		}

		ginkgo.By("Verifying " + wc.vpcName + " is still advertised from " + toNode)
		waitTorPeer(topo, wc, toNode)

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
		waitTorWithdrawal(topo, wc.eipV4)

		ginkgo.By("Verifying " + wa.vpcName + " and " + wb.vpcName + " keep their path after the withdrawal")
		for _, w := range []*drWorkload{wa, wb} {
			waitTorPeer(topo, w, toNode)
		}
	})

	framework.ConformanceIt("should survive an ovs-ovn restart on a gateway node", ginkgo.Label(restartCase), func() {
		// With workloads only on the two gateways, the peer can lose its
		// only BFD tunnel and OVN treats it as isolated. A third, idle kind
		// node is insufficient. Run both workloads on a separate chassis.
		nodes, err := e2enode.GetReadySchedulableNodes(context.Background(), f.ClientSet)
		framework.ExpectNoError(err)
		framework.ExpectNotEmpty(nodes.Items, "the restart test needs a schedulable workload node")
		topo := setupTopology(f, 2, false, nodes.Items[0].Name)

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

		waitTorPeer(topo, wb, peerNode)
		probe := func() error {
			_, _, err := docker.Exec(topo.torID, nil, "ping", "-c", "1", "-W", "1", wb.eipV4)
			return err
		}
		framework.WaitUntil(time.Second, time.Minute, func(_ context.Context) (bool, error) {
			return probe() == nil, nil
		}, "the ToR reaches the peer EIP before restarting OVS")

		dsClient := f.DaemonSetClientNS(framework.FabricNamespace)
		ds := dsClient.Get(framework.DaemonSetOvsOvn)
		ovsPod, err := dsClient.GetPodOnNode(ds, restartNode)
		framework.ExpectNoError(err, "finding the ovs-ovn pod on "+restartNode)

		ginkgo.By("Deleting ovs-ovn pod " + ovsPod.Name + " on " + restartNode)
		// DeleteSync can hide a withdrawal while the old pod terminates.
		// Start sampling on acceptance. The VPC route can recover before
		// the pod, and the pod can be Ready for minReadySeconds before the
		// DaemonSet reports it available. Cover both intervals.
		err = f.ClientSet.CoreV1().Pods(ovsPod.Namespace).Delete(context.Background(), ovsPod.Name, metav1.DeleteOptions{
			GracePeriodSeconds: new(int64(1)),
			Preconditions:      &metav1.Preconditions{UID: &ovsPod.UID},
		})
		framework.ExpectNoError(err)
		err = wait.PollUntilContextTimeout(context.Background(), 200*time.Millisecond, 3*time.Minute, true, func(_ context.Context) (bool, error) {
			table, err := readTorTable(topo)
			if err != nil {
				return false, err
			}
			if err := checkRestartPeer(table, wb, topo.nodeIPMap[peerNode], probe); err != nil {
				return false, err
			}
			current := dsClient.Get(ds.Name)
			if current.UID != ds.UID {
				return false, fmt.Errorf("DaemonSet %s was replaced during the OVS restart", ds.Name)
			}
			if !ovsRolloutAvailable(current) || !table.active(wa.eipV4+"/32", wa.lrpIP, "") {
				return false, nil
			}
			pods, err := dsClient.GetPods(current)
			if err != nil {
				return false, err
			}
			return replacementAvailable(ovsPod, pods.Items, current.Spec.MinReadySeconds, metav1.Now()), nil
		})
		framework.ExpectNoError(err, "recovering "+wa.vpcName+" without interrupting "+wb.vpcName+" during the OVS restart on "+restartNode)

		// The rollout was verified inside the monitored loop. Sample again
		// immediately after those reads, before any recovery waits.
		after, err := readTorTable(topo)
		framework.ExpectNoError(err)
		framework.ExpectNoError(checkRestartPeer(after, wb, topo.nodeIPMap[peerNode], probe))
		waitTorLearnsEip(topo, wa)
		waitTorLearnsEip(topo, wb)

		ginkgo.By("Verifying the ToR still learns the EIP of " + wb.vpcName + " from " + peerNode)
		waitTorPeer(topo, wb, peerNode)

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

func gatewayNodes(nodes []kind.Node, count int, workloadNode string) ([]string, error) {
	gateways := make([]string, 0, count)
	foundWorkload := workloadNode == ""
	for _, node := range nodes {
		name := node.Name()
		if name == workloadNode {
			foundWorkload = true
		} else if len(gateways) < count {
			gateways = append(gateways, name)
		}
	}
	if !foundWorkload || len(gateways) != count {
		return nil, fmt.Errorf("need %d kind gateways separate from workload node %q, found gateways %v", count, workloadNode, gateways)
	}
	return gateways, nil
}

func setupTopology(f *framework.Framework, gwNodeCount int, useExternalNetworks bool, workloadNode string) *drTopology {
	ginkgo.GinkgoHelper()

	ginkgo.By("Checking VRF kernel support")
	kindNodes, err := kind.ListNodes(clusterName, "")
	framework.ExpectNoError(err)
	routingPrerequisite(len(kindNodes) >= gwNodeCount,
		fmt.Sprintf("dynamic routing requires %d gateway nodes, found %d in kind cluster %s", gwNodeCount, len(kindNodes), clusterName))
	probe := "vrf-" + framework.RandomSuffix()[:8]
	if _, stderr, err := kindNodes[0].Exec("ip", "link", "add", probe, "type", "vrf", "table", "9999"); err != nil {
		routingPrerequisite(false, fmt.Sprintf("cannot create a VRF on %s (load vrf on the host): %v %s", kindNodes[0].Name(), err, stderr))
	}
	_, _, err = kindNodes[0].Exec("ip", "link", "del", probe)
	framework.ExpectNoError(err, "removing the VRF probe on "+kindNodes[0].Name())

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

	gwNodeNames, err := gatewayNodes(kindNodes, gwNodeCount, workloadNode)
	framework.ExpectNoError(err)
	for _, gwNodeName := range gwNodeNames {
		ginkgo.By("Labeling node " + gwNodeName + " as external gateway node")
		e2enode.AddOrUpdateLabelOnNode(f.ClientSet, gwNodeName, util.ExGatewayLabel, "true")
		ginkgo.DeferCleanup(func() {
			ginkgo.By("Removing external gateway label from node " + gwNodeName)
			e2enode.RemoveLabelOffNode(f.ClientSet, gwNodeName, util.ExGatewayLabel)
		})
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
		workloadNode:       workloadNode,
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

func routingKubectl(ctx context.Context, namespace string, args ...string) (string, error) {
	timeout := 10 * time.Second
	if deadline, ok := ctx.Deadline(); ok {
		timeout = min(timeout, time.Until(deadline))
	}
	if timeout <= 0 {
		return "", context.DeadlineExceeded
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	return e2ekubectl.NewKubectlCommand(namespace, args...).WithTimeout(timer.C).Exec()
}

// The API can reserve an address before the controller creates the LRP.
// Read the current address on every retry and check the same named port
// that lr-nat-add will use. A different host in the same subnet is stale.
func waitForRouterPortIP(ctx context.Context, interval time.Duration, vpcName, subnetName string,
	kubectl func(context.Context, string, ...string) (string, error),
) (string, error) {
	portName := vpcName + "-" + subnetName
	// The base branch builds the suite even when the cluster runs a newer
	// API. A missing status field on a fresh VPC cannot identify the API.
	portType, err := kubectl(ctx, "", "get", "crd", "vpcs.fabric.cloudyfolks.io", "-o",
		`jsonpath={.spec.versions[?(@.name=="v1")].schema.openAPIV3Schema.properties.status.properties.externalPorts.type}`)
	if err != nil {
		return "", fmt.Errorf("discovering the VPC router port API for %s: %w", portName, err)
	}
	args := []string{"get", "vpcs.fabric.cloudyfolks.io", vpcName, "-o", fmt.Sprintf(`jsonpath={.status.externalPorts[?(@.subnet==%q)].ip}`, subnetName)}
	if strings.TrimSpace(portType) == "" {
		args = []string{"get", "ovn-eips.fabric.cloudyfolks.io", portName, "--ignore-not-found", "-o", "jsonpath={.status.v4Ip}"}
	}

	var address, networks, ip string
	var lastErr error
	err = wait.PollUntilContextCancel(ctx, interval, true, func(ctx context.Context) (bool, error) {
		networks = ""
		address, lastErr = kubectl(ctx, "", args...)
		if lastErr != nil {
			return false, nil
		}
		ip, _ = util.SplitStringIP(strings.TrimSpace(address))
		if ip == "" {
			return false, nil
		}
		networks, lastErr = kubectl(ctx, framework.FabricNamespace, "exec", "svc/ovn-nb", "--",
			"ovn-nbctl", "--timeout=5", "--if-exists", "get", "Logical_Router_Port", portName, "networks")
		return lastErr == nil && routerPortHasIP(networks, ip), nil
	})
	if err != nil {
		return "", fmt.Errorf("waiting for OVN logical router port %s with the IPv4 from %s (status %q, OVN networks %q): %w",
			portName, args[1], address, networks, errors.Join(err, lastErr))
	}
	return ip, nil
}

func routerPortHasIP(networks, ip string) bool {
	want, err := netip.ParseAddr(ip)
	if err != nil || !want.Is4() {
		return false
	}
	// ovn-nbctl get prints a set of quoted CIDRs, possibly dual stack.
	for _, field := range strings.FieldsFunc(networks, func(r rune) bool { return strings.ContainsRune("[]\", \t\r\n", r) }) {
		if prefix, err := netip.ParsePrefix(field); err == nil && prefix.Addr() == want {
			return true
		}
	}
	return false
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
	workloadPod.Spec.NodeName = topo.workloadNode
	workloadPod = podClient.CreateSync(workloadPod)
	ginkgo.DeferCleanup(func() {
		ginkgo.By("Deleting workload pod " + w.workloadPodName)
		podClient.DeleteSync(w.workloadPodName)
	})
	w.workloadIP = workloadPod.Status.PodIP
	framework.Logf("workload pod IP: %s", w.workloadIP)

	ginkgo.By("Waiting for the external router port of VPC " + w.vpcName)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	ip, err := waitForRouterPortIP(ctx, 2*time.Second, w.vpcName, topo.externalSubnetName, routingKubectl)
	framework.ExpectNoError(err)
	w.lrpIP = ip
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

	waitTorWithdrawal(topo, w.eipV4)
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

func ovsRolloutAvailable(ds *appsv1.DaemonSet) bool {
	s := ds.Status
	return s.ObservedGeneration >= ds.Generation && s.DesiredNumberScheduled > 0 &&
		s.UpdatedNumberScheduled == s.DesiredNumberScheduled && s.NumberReady == s.DesiredNumberScheduled &&
		s.NumberAvailable == s.DesiredNumberScheduled && s.NumberUnavailable == 0
}

func replacementAvailable(old *corev1.Pod, pods []corev1.Pod, minReadySeconds int32, now metav1.Time) bool {
	ready := false
	for i := range pods {
		pod := &pods[i]
		if pod.UID == old.UID {
			return false
		}
		if pod.Spec.NodeName == old.Spec.NodeName && pod.DeletionTimestamp == nil && pod.UID != "" {
			// A Pod deletion does not change the DaemonSet generation.
			// Its aggregate status can still describe the original Pod.
			if ready || !podutil.IsPodAvailable(pod, minReadySeconds, now) {
				return false
			}
			ready = true
		}
	}
	return ready
}

func checkRestartPeer(table torTable, peer *drWorkload, source string, probe func() error) error {
	prefix := peer.eipV4 + "/32"
	if source == "" || !table.active(prefix, peer.lrpIP, source) {
		return fmt.Errorf("peer route %s via %s from %s left the ToR during the OVS restart, routes %+v, paths %+v",
			prefix, peer.lrpIP, source, table.routes[prefix], table.paths[prefix])
	}
	if err := probe(); err != nil {
		return fmt.Errorf("peer route %s is installed but the ToR could not reach %s: %w", prefix, peer.vpcName, err)
	}
	return nil
}

type torRoute struct {
	Protocol  string `json:"protocol"`
	Selected  bool   `json:"selected"`
	Installed bool   `json:"installed"`
	Nexthops  []struct {
		IP     string `json:"ip"`
		Active bool   `json:"active"`
		FIB    bool   `json:"fib"`
	} `json:"nexthops"`
}

type torPath struct {
	PeerID    string `json:"peerId"`
	Valid     bool   `json:"valid"`
	Stale     bool   `json:"stale"`
	Best      bool   `json:"bestpath"`
	Multipath bool   `json:"multipath"`
	Nexthops  []struct {
		IP   string `json:"ip"`
		Used bool   `json:"used"`
	} `json:"nexthops"`
}

type torTable struct {
	routes map[string][]torRoute
	paths  map[string][]torPath
}

func readTorTable(topo *drTopology) (torTable, error) {
	routes, _, err := docker.Exec(topo.torID, nil, "vtysh", "-c", "show ip route bgp json")
	if err != nil {
		return torTable{}, fmt.Errorf("reading the ToR forwarding table: %w", err)
	}
	paths, _, err := docker.Exec(topo.torID, nil, "vtysh", "-c", "show bgp ipv4 unicast json")
	if err != nil {
		return torTable{}, fmt.Errorf("reading the ToR BGP paths: %w", err)
	}
	return parseTorTable(routes, paths)
}

func parseTorTable(routes, paths []byte) (torTable, error) {
	var table torTable
	var bgp struct {
		Routes map[string][]torPath `json:"routes"`
	}
	if err := json.Unmarshal(routes, &table.routes); err != nil {
		return torTable{}, fmt.Errorf("invalid ToR forwarding table: %w", err)
	}
	if err := json.Unmarshal(paths, &bgp); err != nil {
		return torTable{}, fmt.Errorf("invalid ToR BGP paths: %w", err)
	}
	if table.routes == nil || bgp.Routes == nil {
		return torTable{}, errors.New("missing ToR forwarding table or BGP paths")
	}
	table.paths = bgp.Routes
	return table, nil
}

// A learned path can remain in BGP during failover. Require the exact
// prefix and gateway in both the current BGP paths and the installed FIB.
// The matching next hop may be any active member of an ECMP group.
func (t torTable) active(prefix, gateway, peer string) bool {
	selected := slices.ContainsFunc(t.routes[prefix], func(r torRoute) bool {
		if r.Protocol != "bgp" || !r.Selected || !r.Installed {
			return false
		}
		for _, hop := range r.Nexthops {
			if hop.IP == gateway && hop.Active && hop.FIB {
				return true
			}
		}
		return false
	})
	if !selected {
		return false
	}
	for _, path := range t.paths[prefix] {
		if !path.Valid || path.Stale || !path.Best && !path.Multipath || peer != "" && path.PeerID != peer {
			continue
		}
		for _, hop := range path.Nexthops {
			if hop.IP == gateway && hop.Used {
				return true
			}
		}
	}
	return false
}

func (t torTable) advertised(topo *drTopology, prefix string) bool {
	// The ToR also originates its directly connected external subnet.
	for _, path := range t.paths[prefix] {
		for _, node := range topo.gwNodeNames {
			if path.PeerID != "" && path.PeerID == topo.nodeIPMap[node] {
				return true
			}
		}
	}
	return len(t.routes[prefix]) != 0
}

func waitTorLearnsEip(topo *drTopology, w *drWorkload) {
	ginkgo.GinkgoHelper()
	waitTorRoute(topo, w.eipV4, w.lrpIP, "")
}

func waitTorPeer(topo *drTopology, w *drWorkload, node string) {
	ginkgo.GinkgoHelper()
	peer := topo.nodeIPMap[node]
	framework.ExpectNotEmpty(peer, "BGP peer address of "+node)
	waitTorRoute(topo, w.eipV4, w.lrpIP, peer)
}

func waitTorRoute(topo *drTopology, ip, gateway, peer string) {
	ginkgo.GinkgoHelper()
	prefix := ip + "/32"
	ginkgo.By("Verifying the ToR installs " + prefix + " via " + gateway)
	gomega.Eventually(func() error {
		table, err := readTorTable(topo)
		if err != nil {
			return err
		}
		if !table.active(prefix, gateway, peer) {
			return fmt.Errorf("no active %s via %s (required peer %q), routes %+v, paths %+v", prefix, gateway, peer, table.routes[prefix], table.paths[prefix])
		}
		return nil
	}, 3*time.Minute, 3*time.Second).Should(gomega.Succeed())
}

func waitTorWithdrawal(topo *drTopology, ip string) {
	ginkgo.GinkgoHelper()
	prefix := ip + "/32"
	ginkgo.By("Verifying the ToR withdraws " + prefix)
	gomega.Eventually(func() error {
		table, err := readTorTable(topo)
		if err != nil {
			return err
		}
		if len(table.routes[prefix]) != 0 || len(table.paths[prefix]) != 0 {
			return fmt.Errorf("ToR still has %s, routes %+v, paths %+v", prefix, table.routes[prefix], table.paths[prefix])
		}
		return nil
	}, 2*time.Minute, 2*time.Second).Should(gomega.Succeed())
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
		if container.Name == "fabric-controller" {
			return controllerLBSvcEnabled(container.Args)
		}
	}
	return false
}

func controllerLBSvcEnabled(args []string) bool {
	lb, service := true, false // controller defaults
	for _, arg := range args {
		name, raw, hasValue := strings.Cut(arg, "=")
		if name != "--enable-lb" && name != "--enable-ovn-lb-svc" {
			continue
		}
		enabled := true
		if hasValue {
			var err error
			if enabled, err = strconv.ParseBool(raw); err != nil {
				return false
			}
		}
		if name == "--enable-lb" {
			lb = enabled
		} else {
			service = enabled
		}
	}
	return lb && service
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
