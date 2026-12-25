package network

import (
	"context"
	"fmt"
	"net/netip"
	"strings"
	"time"

	dockernetwork "github.com/moby/moby/api/types/network"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sframework "k8s.io/kubernetes/test/e2e/framework"
	e2epodoutput "k8s.io/kubernetes/test/e2e/framework/pod/output"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/util"
	"github.com/cloudyfolks-io/fabric/test/e2e/framework"
	"github.com/cloudyfolks-io/fabric/test/e2e/framework/docker"
	"github.com/cloudyfolks-io/fabric/test/e2e/framework/kind"
)

// The public ExternalNetwork is untagged on a docker network of its own, the shared
// services network is a VLAN on it, and a container on the docker network is the
// internet. It answers on the blocked port too.
var _ = ginkgo.Describe("[group:network-api] EgressGateway", ginkgo.Serial, ginkgo.Ordered, func() {
	f := framework.NewDefaultFramework("egress-gateway")

	var (
		api     client.Client
		suffix  string
		peer    string
		peerID  string
		netID   string
		pool    []string
		created []client.Object
	)

	create := func(obj client.Object) {
		ginkgo.GinkgoHelper()
		framework.ExpectNoError(api.Create(context.Background(), obj))
		created = append(created, obj)
	}

	ginkgo.BeforeEach(func() {
		config, err := k8sframework.LoadConfig()
		framework.ExpectNoError(err)
		scheme, err := netapi.NewScheme()
		framework.ExpectNoError(err)
		api, err = client.New(config, client.Options{Scheme: scheme})
		framework.ExpectNoError(err)
		suffix = framework.RandomSuffix()
	})

	ginkgo.AfterEach(func() {
		for i := len(created) - 1; i >= 0; i-- {
			obj := created[i]
			framework.ExpectNoError(client.IgnoreNotFound(api.Delete(context.Background(), obj)))
			gomega.Eventually(func() error {
				return api.Get(context.Background(), client.ObjectKeyFromObject(obj), obj)
			}, 2*time.Minute, time.Second).ShouldNot(gomega.Succeed())
		}
		created = nil
		if peerID != "" {
			framework.ExpectNoError(docker.ContainerRemove(peerID))
		}
		if netID != "" {
			nodes, err := egressNodes(f)
			framework.ExpectNoError(err)
			framework.ExpectNoError(kind.NetworkDisconnect(netID, nodes))
			framework.ExpectNoError(docker.NetworkRemove(netID))
		}
	})

	ginkgo.It("leads the Networks without a gateway of their own out with the pool addresses", func() {
		ginkgo.By("Creating the outside network and the peer")
		outside, err := docker.NetworkCreate("egress-"+suffix, false, true)
		framework.ExpectNoError(err)
		netID = outside.ID
		subnet, gateway, err := egressRange(outside)
		framework.ExpectNoError(err)
		// Docker hands out the low addresses, the test the high ones.
		pool = []string{egressOffset(subnet, 1000).String(), egressOffset(subnet, 1001).String()}
		own := egressOffset(subnet, 1002).String()

		info, err := docker.ContainerCreate("egress-peer-"+suffix, framework.AgnhostImage, outside.Name, []string{
			"netexec", "--http-port=8080", "--udp-port=8081",
		})
		framework.ExpectNoError(err)
		peerID = info.ID
		peer = info.NetworkSettings.Networks[outside.Name].IPAddress.String()
		_, _, err = docker.Exec(peerID, nil, "sh", "-c", "nohup /agnhost netexec --http-port=25 --udp-port=8082 >/dev/null 2>&1 &")
		framework.ExpectNoError(err)

		nodes, err := egressNodes(f)
		framework.ExpectNoError(err)
		framework.ExpectNoError(kind.NetworkConnect(netID, nodes))
		iface, err := egressInterface(f, netID)
		framework.ExpectNoError(err)

		ginkgo.By("Creating the ExternalNetworks and the EgressGateway")
		provider, public, shared := "pn-"+suffix, "public-"+suffix, "shared-"+suffix
		create(&netv1.ProviderNetwork{ObjectMeta: metav1.ObjectMeta{Name: provider}, Spec: netv1.ProviderNetworkSpec{DefaultInterface: iface}})
		create(&netv1.ExternalNetwork{ObjectMeta: metav1.ObjectMeta{Name: public}, Spec: netv1.ExternalNetworkSpec{
			ProviderNetworkRef: &netv1.LocalRef{Name: provider},
			CIDRs:              []string{subnet.String()},
			Gateways:           []string{gateway.String()},
			ExcludeIPs:         []string{fmt.Sprintf("%s..%s", egressOffset(subnet, 1), egressOffset(subnet, 999))},
		}})
		create(&netv1.ExternalNetwork{ObjectMeta: metav1.ObjectMeta{Name: shared}, Spec: netv1.ExternalNetworkSpec{
			ProviderNetworkRef: &netv1.LocalRef{Name: provider},
			VlanID:             100,
			CIDRs:              []string{"100.66.0.0/16"},
			Gateways:           []string{"100.66.0.1"},
			ExcludeIPs:         []string{"100.66.128.0..100.66.255.255"},
			Purpose:            netv1.PurposeSharedServices,
			SharedServices:     &netv1.SharedServices{IdentityRange: "100.66.128.0/17"},
		}})
		label := map[string]string{"egress": suffix}
		create(&netv1.EgressGateway{ObjectMeta: metav1.ObjectMeta{Name: "egw-" + suffix}, Spec: netv1.EgressGatewaySpec{
			ExternalNetworkRef: netv1.LocalRef{Name: public},
			ViaRef:             netv1.LocalRef{Name: shared},
			Addresses:          pool,
			NetworkSelector:    &metav1.LabelSelector{MatchLabels: label},
		}})

		ginkgo.By("Creating the Networks with a pod each")
		workload := func(name, internet string) (namespace string) {
			ginkgo.GinkgoHelper()
			ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "egress-" + name + "-" + suffix, Labels: map[string]string{
				"egress":                             suffix,
				"pod-security.kubernetes.io/enforce": "privileged",
			}}}
			create(ns)
			create(&netv1.Network{ObjectMeta: metav1.ObjectMeta{Namespace: ns.Name, Name: "net"}, Spec: netv1.NetworkSpec{
				CIDRs: []string{"10.0.0.0/16"}, InternetAccess: internet,
			}})
			create(&netv1.Subnet{ObjectMeta: metav1.ObjectMeta{Namespace: ns.Name, Name: "sub"}, Spec: netv1.SubnetSpec{
				NetworkRef: netv1.ObjectRef{Name: "net"}, CIDRs: []string{"10.0.1.0/24"},
			}})
			pod := framework.MakePod(ns.Name, "client", nil, map[string]string{util.LogicalSwitchAnnotation: ns.Name + "/sub"},
				framework.AgnhostImage, nil, []string{"pause"})
			f.PodClientNS(ns.Name).CreateSync(pod)
			return ns.Name
		}
		first := workload("first", netv1.InternetAccessShared)
		second := workload("second", netv1.InternetAccessShared)
		private := workload("private", netv1.InternetAccessPrivate)
		dedicated := workload("dedicated", netv1.InternetAccessShared)
		create(&netv1.ElasticIP{
			ObjectMeta: metav1.ObjectMeta{Namespace: dedicated, Name: "own"},
			Spec:       netv1.ElasticIPSpec{ExternalNetworkRef: &netv1.LocalRef{Name: public}, Address: own},
		})
		create(&netv1.InternetGateway{
			ObjectMeta: metav1.ObjectMeta{Namespace: dedicated, Name: "own"},
			Spec:       netv1.InternetGatewaySpec{NetworkRef: netv1.LocalRef{Name: "net"}, ElasticIPRef: netv1.LocalRef{Name: "own"}},
		})

		source := func(namespace string, port int) (string, error) {
			out, err := e2epodoutput.RunHostCmd(namespace, "client", fmt.Sprintf("curl -s -m 3 http://%s:%d/clientip", peer, port))
			host, _, _ := strings.Cut(strings.TrimSpace(out), ":")
			return host, err
		}
		for _, namespace := range []string{first, second} {
			gomega.Eventually(func() (string, error) { return source(namespace, 8080) }, 3*time.Minute, 2*time.Second).
				Should(gomega.BeElementOf(pool), namespace)
		}
		gomega.Eventually(func() (string, error) { return source(dedicated, 8080) }, 3*time.Minute, 2*time.Second).Should(gomega.Equal(own))

		ginkgo.By("Checking the blocked port and the Network without internet")
		// The port answers from an address that does not use the shared egress.
		gomega.Eventually(func() (string, error) { return source(dedicated, 25) }, time.Minute, 2*time.Second).Should(gomega.Equal(own))
		_, err = source(first, 25)
		framework.ExpectError(err)
		_, err = source(private, 8080)
		framework.ExpectError(err)
	})
})

func egressNodes(f *framework.Framework) ([]kind.Node, error) {
	node, err := f.ClientSet.CoreV1().Nodes().List(context.Background(), metav1.ListOptions{Limit: 1})
	if err != nil {
		return nil, err
	}
	cluster, ok := kind.IsKindProvided(node.Items[0].Spec.ProviderID)
	if !ok {
		ginkgo.Skip("the cluster is not a kind cluster")
	}
	return kind.ListNodes(cluster, "")
}

// egressInterface is the name of the interface of the nodes on the docker network.
func egressInterface(f *framework.Framework, networkID string) (string, error) {
	nodes, err := egressNodes(f)
	if err != nil {
		return "", err
	}
	for _, settings := range nodes[0].NetworkSettings.Networks {
		if settings.NetworkID != networkID {
			continue
		}
		links, err := nodes[0].ListLinks()
		if err != nil {
			return "", err
		}
		for _, link := range links {
			if link.Address == settings.MacAddress.String() {
				return link.IfName, nil
			}
		}
	}
	return "", fmt.Errorf("node %s has no interface on the network %s", nodes[0].Name(), networkID)
}

func egressRange(n *dockernetwork.Inspect) (netip.Prefix, netip.Addr, error) {
	for _, c := range n.IPAM.Config {
		if c.Subnet.Addr().Is4() {
			return c.Subnet.Masked(), c.Gateway, nil
		}
	}
	return netip.Prefix{}, netip.Addr{}, fmt.Errorf("docker network %s has no IPv4 range", n.Name)
}

func egressOffset(p netip.Prefix, n int) netip.Addr {
	a := p.Addr()
	for range n {
		a = a.Next()
	}
	return a
}
