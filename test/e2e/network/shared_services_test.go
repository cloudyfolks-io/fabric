package network

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/onsi/ginkgo/v2"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/util"
	"github.com/cloudyfolks-io/fabric/test/e2e/framework"
	"github.com/cloudyfolks-io/fabric/test/e2e/framework/docker"
	"github.com/cloudyfolks-io/fabric/test/e2e/framework/kind"
)

// The services network is a docker network. A container on it is the service, and
// reachableCIDRs opens that one address.
var _ = framework.SerialDescribe("[group:network] shared services", func() {
	f := framework.NewDefaultFramework("shared-services")

	const externalName = "shared-e2e" // Leave room for the provider bridge prefix.
	var (
		dockerNetworkName string
		serverID          string
		c                 client.Client
		cluster           string
		nodes             []kind.Node
		network           string
		objects           []client.Object
	)

	create := func(objs ...client.Object) {
		ginkgo.GinkgoHelper()
		for _, obj := range objs {
			framework.ExpectNoError(c.Create(context.Background(), obj), "create %T %s", obj, obj.GetName())
			objects = append(objects, obj)
		}
	}

	ginkgo.BeforeEach(func() {
		scheme, err := netapi.NewScheme()
		framework.ExpectNoError(err)
		c, err = client.New(f.ClientConfig(), client.Options{Scheme: scheme})
		framework.ExpectNoError(err)

		node, err := f.ClientSet.CoreV1().Nodes().List(context.Background(), metav1.ListOptions{Limit: 1})
		framework.ExpectNoError(err)
		var ok bool
		cluster, ok = kind.IsKindProvided(node.Items[0].Spec.ProviderID)
		if !ok {
			ginkgo.Skip("the shared services network needs a kind cluster")
		}
		dockerNetworkName = cluster + "-shared-services"
		dockerNetwork, err := docker.NetworkCreate(dockerNetworkName, true, false)
		framework.ExpectNoError(err)
		network = dockerNetwork.ID
		nodes, err = kind.ListNodes(cluster, "")
		framework.ExpectNoError(err)
		framework.ExpectNoError(kind.NetworkConnect(network, nodes))
		objects = nil
	})

	ginkgo.AfterEach(func() {
		// The Networks leave before the ExternalNetwork, and it before its ProviderNetwork.
		for _, obj := range slices.Backward(objects) {
			framework.ExpectNoError(client.IgnoreNotFound(c.Delete(context.Background(), obj)))
			framework.WaitUntil(time.Second, 2*time.Minute, func(ctx context.Context) (bool, error) {
				return apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(obj), obj)), nil
			}, fmt.Sprintf("%T %s is gone", obj, obj.GetName()))
		}
		if serverID != "" {
			framework.ExpectNoError(docker.ContainerRemove(serverID))
		}
		if network != "" {
			framework.ExpectNoError(kind.NetworkDisconnect(network, nodes))
			framework.ExpectNoError(docker.NetworkRemove(network))
		}
	})

	ginkgo.It("gives each network an identity that a service sees as the source", func() {
		ginkgo.By("Starting the service")
		server, err := docker.ContainerCreate(dockerNetworkName+"-server", framework.AgnhostImage, dockerNetworkName, []string{"netexec", "--http-port=8080"})
		framework.ExpectNoError(err)
		serverID = server.ID
		serverIP := server.NetworkSettings.Networks[dockerNetworkName].IPAddress

		inspect, err := docker.NetworkInspect(dockerNetworkName)
		framework.ExpectNoError(err)
		var pool netip.Prefix
		var gateway netip.Addr
		for _, config := range inspect.IPAM.Config {
			if config.Subnet.Addr().Is4() {
				pool, gateway = config.Subnet, config.Gateway
			}
		}
		framework.ExpectTrue(pool.IsValid() && pool.Bits() <= 16, "the docker network has no IPv4 range of /16 or larger")
		block := func(third byte) netip.Addr {
			b := pool.Addr().As4()
			b[2] = third
			return netip.AddrFrom4(b)
		}
		identities := netip.PrefixFrom(block(200), 24)

		ginkgo.By("Finding the interface of the nodes")
		nodes, err = kind.ListNodes(cluster, "")
		framework.ExpectNoError(err)
		var iface string
		links, err := nodes[0].ListLinks()
		framework.ExpectNoError(err)
		for _, link := range links {
			if link.Address == nodes[0].NetworkSettings.Networks[dockerNetworkName].MacAddress.String() {
				iface = link.IfName
			}
		}
		framework.ExpectNotEmpty(iface)

		ginkgo.By("Creating the shared services network")
		extLast := block(200).As4()
		extLast[3] = 255
		ext := &netv1.ExternalNetwork{
			ObjectMeta: metav1.ObjectMeta{Name: externalName},
			Spec: netv1.ExternalNetworkSpec{
				ProviderNetworkRef: &netv1.LocalRef{Name: externalName},
				CIDRs:              []string{pool.String()},
				Gateways:           []string{gateway.String()},
				// Docker gives its addresses from the start of the range.
				ExcludeIPs: []string{
					pool.Addr().Next().String() + ".." + block(1).String(),
					block(200).String() + ".." + netip.AddrFrom4(extLast).String(),
				},
				Purpose:        netv1.PurposeSharedServices,
				SharedServices: &netv1.SharedServices{IdentityRange: identities.String(), ReachableCIDRs: []string{serverIP.String() + "/32"}},
			},
		}
		create(&netv1.ProviderNetwork{
			ObjectMeta: metav1.ObjectMeta{Name: externalName},
			Spec:       netv1.ProviderNetworkSpec{DefaultInterface: iface},
		}, ext)
		framework.WaitNetReady(c, ext, &ext.Status.Status)

		ns := f.Namespace.Name
		networks := make([]*netv1.Network, 2)
		for i, cidr := range []string{"10.71.0.0/16", "10.72.0.0/16"} {
			name := fmt.Sprintf("net%d", i)
			networks[i] = &netv1.Network{
				ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
				Spec:       netv1.NetworkSpec{CIDRs: []string{cidr}},
			}
			create(networks[i], &netv1.Subnet{
				ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
				Spec: netv1.SubnetSpec{
					NetworkRef: netv1.ObjectRef{Name: name},
					CIDRs:      []string{strings.Replace(cidr, "0.0/16", "1.0/24", 1)},
				},
			})
		}

		identity := make([]string, 2)
		pods := make([]*corev1.Pod, 2)
		for i, n := range networks {
			framework.WaitUntil(time.Second, 2*time.Minute, func(ctx context.Context) (bool, error) {
				if err := c.Get(ctx, client.ObjectKeyFromObject(n), n); err != nil {
					return false, err
				}
				return len(n.Status.SharedServices) == 1, nil
			}, "Network "+n.Name+" has an identity")
			identity[i] = n.Status.SharedServices[0].Identity
			framework.ExpectTrue(identities.Contains(netip.MustParseAddr(identity[i])))

			annotations := map[string]string{util.LogicalSwitchAnnotation: ns + "/" + n.Name}
			pods[i] = f.PodClient().CreateSync(framework.MakePod(ns, "client-"+n.Name, nil, annotations, framework.AgnhostImage, nil, []string{"pause"}))
			objects = append(objects, pods[i])
		}
		framework.ExpectNotEqual(identity[0], identity[1])

		curl := func(pod *corev1.Pod, address string) (string, error) {
			stdout, _, err := framework.ExecShellInPod(context.Background(), f, ns, pod.Name, "curl -sS --max-time 5 http://"+net.JoinHostPort(address, "8080")+"/clientip")
			return stdout, err
		}
		for i, pod := range pods {
			ginkgo.By("Reaching the service from " + pod.Name)
			framework.WaitUntil(2*time.Second, time.Minute, func(context.Context) (bool, error) {
				stdout, err := curl(pod, serverIP.String())
				return err == nil && strings.HasPrefix(stdout, identity[i]+":"), nil
			}, "the service sees "+identity[i])

			ginkgo.By("Reaching neither the identity nor the router leg of the other network from " + pod.Name)
			other := networks[1-i]
			leg, _, err := framework.NBExec(fmt.Sprintf("ovn-nbctl --bare --columns=networks find logical_router_port name=%s-%s", other.Status.OVNName, externalName))
			framework.ExpectNoError(err)
			legAddress, _, ok := strings.Cut(strings.TrimSpace(string(leg)), "/")
			framework.ExpectTrue(ok, "the router of %s has no port on the services network", other.Name)
			for _, target := range []string{identity[1-i], legAddress} {
				_, _, err := framework.ExecShellInPod(context.Background(), f, ns, pod.Name, "ping -c 2 -W 2 "+target)
				framework.ExpectError(err, "%s reaches %s", pod.Name, target)
			}
		}
	})
})
