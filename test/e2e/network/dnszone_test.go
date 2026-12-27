package network

import (
	"context"
	"errors"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	k8sframework "k8s.io/kubernetes/test/e2e/framework"
	e2epodoutput "k8s.io/kubernetes/test/e2e/framework/pod/output"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/onsi/ginkgo/v2"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/util"
	"github.com/cloudyfolks-io/fabric/test/e2e/framework"
)

const (
	dnsZoneDomain  = "e2e.internal"
	dnsZoneCIDR    = "10.215.0.0/24"
	dnsZoneGateway = "10.215.0.1"
)

var _ = framework.Describe("[group:network] dnszone", func() {
	f := framework.NewDefaultFramework("network-dnszone")

	framework.ConformanceIt("should resolve the names of a zone in its Network and not in another", func() {
		c := dnsZoneClient()

		ginkgo.By("Creating two Networks with the same range, each with a zone of the same domain")
		first := dnsZoneTenant(c, f.Namespace.Name, "first", netv1.DNSRecord{Name: "db", IPs: []string{"10.215.0.5"}}, netv1.DNSRecord{Name: "only-first", IPs: []string{"10.215.0.6"}})
		second := dnsZoneTenant(c, f.Namespace.Name, "second", netv1.DNSRecord{Name: "db", IPs: []string{"10.215.0.9"}})

		firstPod := dnsZonePod(f, "first", first)
		secondPod := dnsZonePod(f, "second", second)

		ginkgo.By("Resolving in each Network")
		dnsZoneWaitAnswer(firstPod, "db."+dnsZoneDomain, "10.215.0.5")
		dnsZoneWaitAnswer(firstPod, "only-first."+dnsZoneDomain, "10.215.0.6")
		dnsZoneWaitAnswer(secondPod, "db."+dnsZoneDomain, "10.215.0.9")

		ginkgo.By("Asking the other Network for a name of the first")
		for range 3 {
			out, _ := dnsZoneQuery(secondPod, "only-first."+dnsZoneDomain)
			framework.ExpectNotContainSubstring(out, "10.215.0.6")
		}
	})
})

func dnsZoneClient() client.Client {
	ginkgo.GinkgoHelper()

	config, err := k8sframework.LoadConfig()
	framework.ExpectNoError(err)
	scheme := runtime.NewScheme()
	framework.ExpectNoError(errors.Join(clientgoscheme.AddToScheme(scheme), netv1.AddToScheme(scheme)))
	c, err := client.New(config, client.Options{Scheme: scheme})
	framework.ExpectNoError(err)
	return c
}

// dnsZoneTenant creates a Network, a Subnet and the zone that the Subnet names, and
// returns the OVN name of the Subnet.
func dnsZoneTenant(c client.Client, namespace, name string, records ...netv1.DNSRecord) string {
	ginkgo.GinkgoHelper()

	object := metav1.ObjectMeta{Namespace: namespace, Name: name}
	network := &netv1.Network{ObjectMeta: object, Spec: netv1.NetworkSpec{CIDRs: []string{dnsZoneCIDR}}}
	zone := &netv1.DNSZone{ObjectMeta: object, Spec: netv1.DNSZoneSpec{Zone: dnsZoneDomain, Records: records}}
	subnet := &netv1.Subnet{ObjectMeta: object, Spec: netv1.SubnetSpec{
		NetworkRef:  netv1.ObjectRef{Name: name},
		CIDRs:       []string{dnsZoneCIDR},
		DNSZoneRefs: []netv1.LocalRef{{Name: name}},
	}}
	for _, obj := range []client.Object{network, zone, subnet} {
		framework.ExpectNoError(c.Create(context.Background(), obj))
	}
	dnsZoneWaitReady(c, subnet, &subnet.Status.Conditions)
	dnsZoneWaitReady(c, zone, &zone.Status.Conditions)
	return subnet.Status.OVNName
}

func dnsZoneWaitReady(c client.Client, obj client.Object, conditions *[]metav1.Condition) {
	ginkgo.GinkgoHelper()

	framework.WaitUntil(2*time.Second, 2*time.Minute, func(ctx context.Context) (bool, error) {
		if err := c.Get(ctx, client.ObjectKeyFromObject(obj), obj); err != nil {
			return false, err
		}
		return meta.IsStatusConditionTrue(*conditions, netv1.ConditionReady), nil
	}, "Ready of "+obj.GetName())
}

func dnsZonePod(f *framework.Framework, name, ovnName string) *corev1.Pod {
	ginkgo.GinkgoHelper()

	pod := framework.MakePod(f.Namespace.Name, name, nil,
		map[string]string{util.LogicalSwitchAnnotation: ovnName},
		framework.AgnhostImage, nil, []string{"pause"})
	return f.PodClient().CreateSync(pod)
}

// dnsZoneQuery asks the gateway, where no server listens: only OVN answers.
func dnsZoneQuery(pod *corev1.Pod, name string) (string, error) {
	return e2epodoutput.RunHostCmd(pod.Namespace, pod.Name, "dig +short +time=2 +tries=1 "+name+" @"+dnsZoneGateway)
}

func dnsZoneWaitAnswer(pod *corev1.Pod, name, address string) {
	ginkgo.GinkgoHelper()

	framework.WaitUntil(2*time.Second, 2*time.Minute, func(_ context.Context) (bool, error) {
		out, err := dnsZoneQuery(pod, name)
		return err == nil && strings.TrimSpace(out) == address, nil
	}, name+" resolves to "+address+" in pod "+pod.Name)
}
