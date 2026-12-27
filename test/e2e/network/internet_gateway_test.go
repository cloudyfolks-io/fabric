package network

import (
	"context"
	"net"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	k8sframework "k8s.io/kubernetes/test/e2e/framework"
	e2enode "k8s.io/kubernetes/test/e2e/framework/node"
	e2epodoutput "k8s.io/kubernetes/test/e2e/framework/pod/output"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/onsi/ginkgo/v2"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/util"
	"github.com/cloudyfolks-io/fabric/test/e2e/framework"
	"github.com/cloudyfolks-io/fabric/test/e2e/framework/docker"
	"github.com/cloudyfolks-io/fabric/test/e2e/framework/kind"
)

var _ = framework.Describe("[group:network] internet gateway", func() {
	f := framework.NewDefaultFramework("network-igw")

	framework.ConformanceIt("should let two subnets of one network leave with two addresses", func() {
		c := internetGatewayClient()
		ns := f.Namespace.Name
		outside := internetGatewayOutside()
		meta := func(name string) metav1.ObjectMeta { return metav1.ObjectMeta{Namespace: ns, Name: name} }

		network := &netv1.Network{ObjectMeta: meta("net"), Spec: netv1.NetworkSpec{CIDRs: []string{"10.211.0.0/16"}}}
		internetGatewayCreate(c, network)
		a := &netv1.Subnet{ObjectMeta: meta("a"), Spec: netv1.SubnetSpec{NetworkRef: netv1.ObjectRef{Name: network.Name}, CIDRs: []string{"10.211.1.0/24"}}}
		b := &netv1.Subnet{ObjectMeta: meta("b"), Spec: netv1.SubnetSpec{NetworkRef: netv1.ObjectRef{Name: network.Name}, CIDRs: []string{"10.211.2.0/24"}}}
		internetGatewayCreate(c, a)
		internetGatewayCreate(c, b)
		internetGatewayReady(c, a, &a.Status.Status)
		internetGatewayReady(c, b, &b.Status.Status)

		whole := &netv1.ElasticIP{ObjectMeta: meta("whole")}
		own := &netv1.ElasticIP{ObjectMeta: meta("own")}
		internetGatewayCreate(c, whole)
		internetGatewayCreate(c, own)
		main := &netv1.InternetGateway{ObjectMeta: meta("main"), Spec: netv1.InternetGatewaySpec{
			NetworkRef: netv1.LocalRef{Name: network.Name}, ElasticIPRef: netv1.LocalRef{Name: whole.Name},
		}}
		override := &netv1.InternetGateway{ObjectMeta: meta("b"), Spec: netv1.InternetGatewaySpec{
			NetworkRef: netv1.LocalRef{Name: network.Name}, ElasticIPRef: netv1.LocalRef{Name: own.Name},
			SubnetRefs: []netv1.LocalRef{{Name: b.Name}},
		}}
		internetGatewayCreate(c, main)
		internetGatewayCreate(c, override)
		internetGatewayReady(c, main, &main.Status.Status)
		internetGatewayReady(c, override, &override.Status.Status)
		framework.ExpectNotEqual(main.Status.Address, override.Status.Address)

		ginkgo.By("Leaving from each subnet")
		pod := func(name string, subnet *netv1.Subnet) *corev1.Pod {
			p := framework.MakePod(ns, name, nil, map[string]string{util.LogicalSwitchAnnotation: subnet.Status.OVNName},
				framework.AgnhostImage, nil, []string{"pause"})
			p = f.PodClient().CreateSync(p)
			// A Subnet is not deleted while it has pods.
			ginkgo.DeferCleanup(func() { f.PodClient().DeleteSync(p.Name) })
			return p
		}
		inA, inB := pod("in-a", a), pod("in-b", b)
		internetGatewayLeavesAs(inA, outside, main.Status.Address)
		internetGatewayLeavesAs(inB, outside, override.Status.Address)

		ginkgo.By("Falling back to the gateway of the network")
		internetGatewayDelete(c, override)
		internetGatewayLeavesAs(inB, outside, main.Status.Address)
	})
})

func internetGatewayClient() client.Client {
	ginkgo.GinkgoHelper()

	config, err := k8sframework.LoadConfig()
	framework.ExpectNoError(err)
	// Custom resources have no protobuf.
	config.ContentType, config.AcceptContentTypes = "", ""
	scheme := runtime.NewScheme()
	framework.ExpectNoError(clientgoscheme.AddToScheme(scheme))
	framework.ExpectNoError(netv1.AddToScheme(scheme))
	c, err := client.New(config, client.Options{Scheme: scheme})
	framework.ExpectNoError(err)
	return c
}

// internetGatewayOutside is the address of the HTTP server on the physical network that
// the suite starts.
func internetGatewayOutside() string {
	ginkgo.GinkgoHelper()

	cs, err := k8sframework.LoadClientset()
	framework.ExpectNoError(err)
	nodes, err := e2enode.GetReadySchedulableNodes(context.Background(), cs)
	framework.ExpectNoError(err)
	cluster, ok := kind.IsKindProvided(nodes.Items[0].Spec.ProviderID)
	framework.ExpectTrue(ok, "the network suite runs on kind clusters")
	info, err := docker.ContainerInspect(cluster + "-outside")
	framework.ExpectNoError(err)
	ip := info.NetworkSettings.Networks[cluster+"-provider"].IPAddress
	framework.ExpectTrue(ip.IsValid(), "address of the container outside")
	return ip.String()
}

func internetGatewayCreate(c client.Client, obj client.Object) {
	ginkgo.GinkgoHelper()

	framework.ExpectNoError(c.Create(context.Background(), obj))
	ginkgo.DeferCleanup(func() { internetGatewayDelete(c, obj) })
}

func internetGatewayDelete(c client.Client, obj client.Object) {
	ginkgo.GinkgoHelper()

	framework.ExpectNoError(client.IgnoreNotFound(c.Delete(context.Background(), obj)))
	framework.WaitUntil(2*time.Second, 2*time.Minute, func(ctx context.Context) (bool, error) {
		err := c.Get(ctx, client.ObjectKeyFromObject(obj), obj)
		if apierrors.IsNotFound(err) {
			return true, nil
		}
		return false, err
	}, "deletion of "+obj.GetName())
}

func internetGatewayReady(c client.Client, obj client.Object, status *netv1.Status) {
	ginkgo.GinkgoHelper()

	framework.WaitUntil(2*time.Second, 2*time.Minute, func(ctx context.Context) (bool, error) {
		if err := c.Get(ctx, client.ObjectKeyFromObject(obj), obj); err != nil {
			return false, err
		}
		return meta.IsStatusConditionTrue(status.Conditions, netv1.ConditionReady), nil
	}, "Ready of "+obj.GetName())
}

// internetGatewayLeavesAs waits until the server outside sees the pod with the address.
func internetGatewayLeavesAs(pod *corev1.Pod, outside, address string) {
	ginkgo.GinkgoHelper()

	command := "curl -sS --max-time 3 http://" + net.JoinHostPort(outside, "80") + "/clientip"
	framework.WaitUntil(2*time.Second, 2*time.Minute, func(context.Context) (bool, error) {
		out, err := e2epodoutput.RunHostCmd(pod.Namespace, pod.Name, command)
		if err != nil {
			return false, nil
		}
		seen, _, err := net.SplitHostPort(strings.TrimSpace(out))
		return err == nil && seen == address, nil
	}, pod.Name+" leaving as "+address)
}
