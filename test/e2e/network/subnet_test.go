package network

import (
	"context"
	"net"
	"net/netip"
	"strings"
	"time"

	"github.com/onsi/ginkgo/v2"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	e2epodoutput "k8s.io/kubernetes/test/e2e/framework/pod/output"
	"sigs.k8s.io/controller-runtime/pkg/client"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/util"
	"github.com/cloudyfolks-io/fabric/test/e2e/framework"
)

const subnetSpecPort = "8080"

func subnetSpecClient(f *framework.Framework) client.Client {
	ginkgo.GinkgoHelper()
	scheme, err := netapi.NewScheme()
	framework.ExpectNoError(err)
	c, err := client.New(f.ClientConfig(), client.Options{Scheme: scheme})
	framework.ExpectNoError(err)
	return c
}

func subnetSpecCreate(c client.Client, obj client.Object) {
	ginkgo.GinkgoHelper()
	framework.ExpectNoError(c.Create(context.Background(), obj))
	ginkgo.DeferCleanup(func() {
		framework.ExpectNoError(client.IgnoreNotFound(c.Delete(context.Background(), obj)))
		framework.WaitUntil(2*time.Second, 2*time.Minute, func(ctx context.Context) (bool, error) {
			err := c.Get(ctx, client.ObjectKeyFromObject(obj), obj)
			return client.IgnoreNotFound(err) == nil && err != nil, nil
		}, obj.GetName()+" is gone")
	})
}

// subnetSpecWait reads the Subnet until its condition has the reason.
func subnetSpecWait(c client.Client, s *netv1.Subnet, condition, reason string) {
	ginkgo.GinkgoHelper()
	framework.WaitUntil(2*time.Second, 2*time.Minute, func(ctx context.Context) (bool, error) {
		if err := c.Get(ctx, client.ObjectKeyFromObject(s), s); err != nil {
			return false, err
		}
		got := meta.FindStatusCondition(s.Status.Conditions, condition)
		return got != nil && got.Reason == reason, nil
	}, s.Name+" is "+reason)
}

func subnetSpecPod(f *framework.Framework, name, ovnName string) *corev1.Pod {
	ginkgo.GinkgoHelper()
	pod := framework.MakePod(f.Namespace.Name, name, nil, map[string]string{util.LogicalSwitchAnnotation: ovnName},
		framework.AgnhostImage, nil, []string{"netexec", "--http-port", subnetSpecPort})
	return f.PodClient().CreateSync(pod)
}

var _ = framework.Describe("[group:network] subnet", func() {
	f := framework.NewDefaultFramework("network-subnet")

	framework.ConformanceIt("should program a Subnet and let another namespace use its Network only when allowed", func() {
		ctx := context.Background()
		c := subnetSpecClient(f)
		namespace := f.Namespace.Name

		network := &netv1.Network{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "net"},
			Spec:       netv1.NetworkSpec{CIDRs: []string{"10.206.0.0/16"}},
		}
		subnetSpecCreate(c, network)

		ginkgo.By("Creating a subnet with DHCP and an MTU of its own")
		own := &netv1.Subnet{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "own"},
			Spec: netv1.SubnetSpec{
				NetworkRef: netv1.ObjectRef{Name: "net"}, CIDRs: []string{"10.206.1.0/24"},
				DHCP: &netv1.DHCP{Enabled: true, MTU: 1300},
			},
		}
		subnetSpecCreate(c, own)
		subnetSpecWait(c, own, netv1.ConditionReady, netv1.ReasonReady)
		record := &fabricv1.Subnet{}
		framework.ExpectNoError(c.Get(ctx, client.ObjectKey{Name: own.Status.OVNName}, record))
		framework.ExpectNotEmpty(record.Status.DHCPv4OptionsUUID)

		server := subnetSpecPod(f, "server", own.Status.OVNName)
		other := subnetSpecPod(f, "client", own.Status.OVNName)
		// The Subnet stays while pods use it, so they go before its cleanup.
		ginkgo.DeferCleanup(func() {
			f.PodClient().DeleteSync(server.Name)
			f.PodClient().DeleteSync(other.Name)
		})
		mtu, err := e2epodoutput.RunHostCmd(namespace, other.Name, "cat /sys/class/net/eth0/mtu")
		framework.ExpectNoError(err)
		framework.ExpectEqual(strings.TrimSpace(mtu), "1300")
		_, err = e2epodoutput.RunHostCmd(namespace, other.Name, "curl -sS --max-time 5 http://"+net.JoinHostPort(server.Status.PodIP, subnetSpecPort)+"/hostname")
		framework.ExpectNoError(err)

		ginkgo.By("Refusing a subnet of a namespace that the network does not allow")
		guest, err := f.CreateNamespace(ctx, "network-subnet-guest", nil)
		framework.ExpectNoError(err)
		foreign := &netv1.Subnet{
			ObjectMeta: metav1.ObjectMeta{Namespace: guest.Name, Name: "guest"},
			Spec: netv1.SubnetSpec{
				NetworkRef: netv1.ObjectRef{Name: "net", Namespace: namespace}, CIDRs: []string{"10.206.2.0/24"},
			},
		}
		subnetSpecCreate(c, foreign)
		subnetSpecWait(c, foreign, netv1.ConditionAccepted, netv1.ReasonNotPermitted)

		ginkgo.By("Allowing the namespace by its labels")
		framework.ExpectNoError(c.Get(ctx, client.ObjectKeyFromObject(network), network))
		before := network.DeepCopy()
		network.Spec.AllowedNamespaces = netv1.AllowedNamespaces{
			From:     netv1.NamespacesFromSelector,
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{corev1.LabelMetadataName: guest.Name}},
		}
		framework.ExpectNoError(c.Patch(ctx, network, client.MergeFrom(before)))
		subnetSpecWait(c, foreign, netv1.ConditionReady, netv1.ReasonReady)
	})

	framework.ConformanceIt("should attach pods that name no Subnet to the default Subnet of a new Network", func() {
		ctx := context.Background()
		c := subnetSpecClient(f)
		namespace := f.Namespace.Name

		subnetSpecCreate(c, &netv1.Network{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "net"},
			Spec:       netv1.NetworkSpec{CIDRs: []string{"10.207.0.0/16"}},
		})
		own := &netv1.Subnet{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "own"},
			Spec:       netv1.SubnetSpec{NetworkRef: netv1.ObjectRef{Name: "net"}, CIDRs: []string{"10.207.1.0/24"}, Default: true},
		}
		subnetSpecCreate(c, own)
		subnetSpecWait(c, own, netv1.ConditionReady, netv1.ReasonReady)
		framework.WaitUntil(2*time.Second, time.Minute, func(ctx context.Context) (bool, error) {
			ns := &corev1.Namespace{}
			err := c.Get(ctx, client.ObjectKey{Name: namespace}, ns)
			return ns.Annotations[util.LogicalSwitchAnnotation] == own.Status.OVNName, err
		}, "the namespace points at the default Subnet")

		pod := f.PodClient().CreateSync(framework.MakePod(namespace, "plain", nil, nil, framework.AgnhostImage, nil, []string{"pause"}))
		ginkgo.DeferCleanup(func() { f.PodClient().DeleteSync(pod.Name) })
		framework.ExpectEqual(pod.Annotations[util.LogicalSwitchAnnotation], own.Status.OVNName)
		address, err := netip.ParseAddr(pod.Status.PodIP)
		framework.ExpectNoError(err)
		framework.ExpectTrue(netip.MustParsePrefix("10.207.1.0/24").Contains(address), pod.Status.PodIP)

		ginkgo.By("Taking the field away")
		framework.ExpectNoError(c.Get(ctx, client.ObjectKeyFromObject(own), own))
		before := own.DeepCopy()
		own.Spec.Default = false
		framework.ExpectNoError(c.Patch(ctx, own, client.MergeFrom(before)))
		framework.WaitUntil(2*time.Second, time.Minute, func(ctx context.Context) (bool, error) {
			ns := &corev1.Namespace{}
			err := c.Get(ctx, client.ObjectKey{Name: namespace}, ns)
			return ns.Annotations[util.LogicalSwitchAnnotation] != own.Status.OVNName, err
		}, "the namespace is bound no longer")
	})
})
