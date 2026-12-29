package network

import (
	"context"
	"encoding/base64"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	k8sframework "k8s.io/kubernetes/test/e2e/framework"
	e2enode "k8s.io/kubernetes/test/e2e/framework/node"
	e2epodoutput "k8s.io/kubernetes/test/e2e/framework/pod/output"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/onsi/ginkgo/v2"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/client/clientset/versioned"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/util"
	"github.com/cloudyfolks-io/fabric/test/e2e/framework"
	"github.com/cloudyfolks-io/fabric/test/e2e/framework/docker"
	"github.com/cloudyfolks-io/fabric/test/e2e/framework/iproute"
	"github.com/cloudyfolks-io/fabric/test/e2e/framework/kind"
)

const (
	providerNetworkName = "provider"
	externalNetworkName = "external"

	frrImage   = "quay.io/frrouting/frr:10.7.0"
	clusterASN = 65002
	peerASN    = 65001

	outsidePort = 80
)

type environment struct {
	// CIDR and Gateway are those of the physical network.
	CIDR    string
	Gateway string
	// Nodes are the addresses of the cluster nodes on the physical network.
	Nodes []string
	// OutsideID and OutsideIP are of the container that serves HTTP on outsidePort.
	OutsideID string
	OutsideIP string
	// PeerID and PeerIP are of the FRR container. It accepts BGP sessions of peerASN
	// from every address of the physical network with the ASN clusterASN.
	PeerID string
	PeerIP string
}

// setupEnvironment connects the nodes to a second docker network, starts the containers
// on it and creates the ProviderNetwork and the ExternalNetwork of the suite. A spec that
// needs them ready waits with framework.WaitNetReady.
func setupEnvironment() environment {
	ginkgo.GinkgoHelper()

	cs, err := k8sframework.LoadClientset()
	framework.ExpectNoError(err)
	k8sNodes, err := e2enode.GetReadySchedulableNodes(context.Background(), cs)
	framework.ExpectNoError(err)
	framework.ExpectNotEmpty(k8sNodes.Items, "the suite needs a schedulable node")
	clusterName, ok := kind.IsKindProvided(k8sNodes.Items[0].Spec.ProviderID)
	if !ok {
		ginkgo.Fail("the network suite only runs on kind clusters")
	}

	// The external ports of the suite need a gateway chassis before any spec starts.
	gateway := k8sNodes.Items[0]
	if label, exists := gateway.Labels[util.ExGatewayLabel]; label != "true" {
		e2enode.AddOrUpdateLabelOnNode(cs, gateway.Name, util.ExGatewayLabel, "true")
		ginkgo.DeferCleanup(func() {
			if exists {
				e2enode.AddOrUpdateLabelOnNode(cs, gateway.Name, util.ExGatewayLabel, label)
			} else {
				e2enode.RemoveLabelOffNode(cs, gateway.Name, util.ExGatewayLabel)
			}
		})
	}

	networkName := clusterName + "-provider"
	ginkgo.By("Creating docker network " + networkName)
	dockerNetwork, err := docker.NetworkCreate(networkName, false, true)
	framework.ExpectNoError(err)
	ginkgo.DeferCleanup(func() {
		nodes, err := kind.ListNodes(clusterName, "")
		framework.ExpectNoError(err)
		framework.ExpectNoError(kind.NetworkDisconnect(dockerNetwork.ID, nodes))
		framework.ExpectNoError(docker.NetworkRemove(dockerNetwork.ID))
	})

	nodes, err := kind.ListNodes(clusterName, "")
	framework.ExpectNoError(err)
	framework.ExpectNoError(kind.NetworkConnect(dockerNetwork.ID, nodes))
	nodes, err = kind.ListNodes(clusterName, "")
	framework.ExpectNoError(err)

	var e environment
	interfaces := make(map[string]string, len(nodes))
	for _, node := range nodes {
		endpoint := node.NetworkSettings.Networks[networkName]
		links, err := node.ListLinks()
		framework.ExpectNoError(err)
		i := indexByMAC(links, endpoint.MacAddress.String())
		framework.ExpectNotEqual(i, -1, "interface of node "+node.Name()+" on "+networkName)
		interfaces[node.Name()] = links[i].IfName
		e.Nodes = append(e.Nodes, endpoint.IPAddress.String())
	}

	outside := startContainer(clusterName+"-outside", framework.AgnhostImage, networkName,
		[]string{"netexec", "--http-port", strconv.Itoa(outsidePort)})
	e.OutsideID, e.OutsideIP = outside.id, outside.ip
	peer := startContainer(clusterName+"-peer", frrImage, networkName, []string{"sleep", "infinity"})
	e.PeerID, e.PeerIP = peer.id, peer.ip

	dockerNetwork, err = docker.NetworkInspect(networkName)
	framework.ExpectNoError(err)
	var exclude []string
	for _, config := range dockerNetwork.IPAM.Config {
		if config.Subnet.Addr().Is4() {
			e.CIDR, e.Gateway = config.Subnet.String(), config.Gateway.String()
		}
	}
	framework.ExpectNotEmpty(e.CIDR)
	for _, c := range dockerNetwork.Containers {
		exclude = append(exclude, c.IPv4Address.Addr().String())
	}

	startBGPPeer(e)
	createFabricNetworks(e, interfaces, exclude)
	return e
}

// recordAdmin is only for specs that build the records of an earlier release.
// The suite keeps admission enabled, including when a converter adopts a record.
func recordAdmin(f *framework.Framework) client.Client {
	ginkgo.GinkgoHelper()

	config := f.ClientConfig()
	config.Impersonate = rest.ImpersonationConfig{UserName: "network-admin", Groups: []string{"system:masters"}}
	scheme, err := netapi.NewScheme()
	framework.ExpectNoError(err)
	c, err := client.New(config, client.Options{Scheme: scheme})
	framework.ExpectNoError(err)
	original := f.FabricClientSet
	f.FabricClientSet, err = versioned.NewForConfig(config)
	framework.ExpectNoError(err)
	ginkgo.DeferCleanup(func() { f.FabricClientSet = original })
	return c
}

func indexByMAC(links []iproute.Link, mac string) int {
	for i := range links {
		if links[i].Address == mac {
			return i
		}
	}
	return -1
}

type runningContainer struct{ id, ip string }

func startContainer(name, image, networkName string, cmd []string) runningContainer {
	ginkgo.GinkgoHelper()

	ginkgo.By("Starting container " + name)
	info, err := docker.ContainerCreate(name, image, networkName, cmd)
	framework.ExpectNoError(err, "creating container "+name)
	ginkgo.DeferCleanup(func() {
		framework.ExpectNoError(docker.ContainerRemove(info.ID))
	})
	ip := info.NetworkSettings.Networks[networkName].IPAddress
	framework.ExpectTrue(ip.IsValid(), "address of container "+name)
	return runningContainer{id: info.ID, ip: ip.String()}
}

func startBGPPeer(e environment) {
	ginkgo.GinkgoHelper()

	conf := fmt.Sprintf(`frr defaults datacenter
router bgp %d
 bgp router-id %s
 no bgp ebgp-requires-policy
 neighbor CLUSTER peer-group
 neighbor CLUSTER remote-as %d
 bgp listen range %s peer-group CLUSTER
 address-family ipv4 unicast
  redistribute connected
 exit-address-family
`, peerASN, e.PeerIP, clusterASN, e.CIDR)
	for _, script := range []string{
		"sed -i -e 's/^bgpd=no/bgpd=yes/' /etc/frr/daemons && touch /etc/frr/vtysh.conf",
		fmt.Sprintf("echo '%s' | base64 -d > /etc/frr/frr.conf", base64.StdEncoding.EncodeToString([]byte(conf))),
		"nohup /usr/lib/frr/docker-start > /dev/null 2>&1 &",
		"sysctl -w net.ipv4.ip_forward=1",
	} {
		_, _, err := docker.Exec(e.PeerID, nil, "sh", "-c", script)
		framework.ExpectNoError(err, "starting the BGP peer")
	}
}

// createFabricNetworks creates the ProviderNetwork and the default ExternalNetwork over
// the docker network. The addresses that docker gave out are excluded.
func createFabricNetworks(e environment, interfaces map[string]string, exclude []string) {
	ginkgo.GinkgoHelper()

	provider := &netv1.ProviderNetwork{ObjectMeta: metav1.ObjectMeta{Name: providerNetworkName}}
	custom := map[string][]string{}
	for node, iface := range interfaces {
		if provider.Spec.DefaultInterface == "" {
			provider.Spec.DefaultInterface = iface
		} else if iface != provider.Spec.DefaultInterface {
			custom[iface] = append(custom[iface], node)
		}
	}
	for iface, nodes := range custom {
		provider.Spec.CustomInterfaces = append(provider.Spec.CustomInterfaces, netv1.CustomInterface{Interface: iface, Nodes: nodes})
	}

	external := &netv1.ExternalNetwork{
		ObjectMeta: metav1.ObjectMeta{Name: externalNetworkName},
		Spec: netv1.ExternalNetworkSpec{
			ProviderNetworkRef: &netv1.LocalRef{Name: providerNetworkName},
			CIDRs:              []string{e.CIDR},
			Gateways:           []string{e.Gateway},
			ExcludeIPs:         exclude,
			Default:            true,
		},
	}

	c := framework.NewNetClient()
	for _, obj := range []client.Object{provider, external} {
		ginkgo.By(fmt.Sprintf("Creating %T %s", obj, obj.GetName()))
		framework.ExpectNoError(c.Create(context.Background(), obj))
		// Cleanups run last first: the ExternalNetwork goes before its ProviderNetwork.
		ginkgo.DeferCleanup(func() { framework.DeleteNetSync(c, obj) })
	}
}

// podIn runs an HTTP server in the OVN subnet of that name, which is the value of
// status.ovnName of a Subnet. The server answers on podPort.
func podIn(f *framework.Framework, name, ovnName string) *corev1.Pod {
	ginkgo.GinkgoHelper()

	pod := framework.MakePod(f.Namespace.Name, name, nil,
		map[string]string{util.LogicalSwitchAnnotation: ovnName},
		framework.AgnhostImage, nil, []string{"netexec", "--http-port", strconv.Itoa(podPort)})
	return f.PodClient().CreateSync(pod)
}

const podPort = 8080

// source runs a command where a connection starts.
type source func(command string) (string, error)

func fromPod(pod *corev1.Pod) source {
	return func(command string) (string, error) {
		return e2epodoutput.RunHostCmd(pod.Namespace, pod.Name, command)
	}
}

func fromContainer(id string) source {
	return func(command string) (string, error) {
		stdout, _, err := docker.Exec(id, nil, "sh", "-c", command)
		return string(stdout), err
	}
}

func curl(address string, port int, path string) string {
	return fmt.Sprintf("curl -sS --max-time 3 http://%s/%s", net.JoinHostPort(address, strconv.Itoa(port)), path)
}

// curlFrom waits until the HTTP server at the address answers and returns the answer.
func curlFrom(from source, address string, port int, path string) string {
	ginkgo.GinkgoHelper()

	var answer string
	framework.WaitUntil(2*time.Second, 2*time.Minute, func(_ context.Context) (bool, error) {
		out, err := from(curl(address, port, path))
		answer = strings.TrimSpace(out)
		return err == nil, nil
	}, "an answer of "+address)
	return answer
}

// curlTimedOut is the exit code of curl when nothing came back within --max-time.
const curlTimedOut = 28

// noRoute expects that no connection from the source to the HTTP server at the address
// gets an answer: curl runs and times out, or finds no neighbor. The caller first makes
// sure that the server answers somewhere else and that the source has a route to the
// address.
func noRoute(from source, address string, port int) {
	ginkgo.GinkgoHelper()

	for range 3 {
		out, err := from(framework.ReportExitCode(curl(address, port, "hostname") + " 2>&1"))
		framework.ExpectNoError(err, "running curl")
		framework.ExpectNoError(framework.CheckUnanswered(out), "%s must not be reached", address)
	}
}

// clientAddress is the address that the HTTP server saw, from the answer of /clientip.
func clientAddress(answer string) string {
	ginkgo.GinkgoHelper()

	address, err := netip.ParseAddrPort(answer)
	framework.ExpectNoError(err, "answer %q", answer)
	return address.Addr().Unmap().String()
}
