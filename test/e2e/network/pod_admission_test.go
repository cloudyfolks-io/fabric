package network

import (
	"context"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8sframework "k8s.io/kubernetes/test/e2e/framework"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/onsi/ginkgo/v2"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/util"
	"github.com/cloudyfolks-io/fabric/test/e2e/framework"
)

var _ = framework.Describe("[group:network] pod admission", func() {
	f := framework.NewDefaultFramework("network-admission")

	framework.ConformanceIt("should give no address to a pod that names the Subnet or a group of another namespace", func() {
		c := admissionClient()
		owner := f.Namespace.Name

		ginkgo.By("Creating a Network and a Subnet in the namespace of the owner")
		network := &netv1.Network{
			ObjectMeta: metav1.ObjectMeta{Namespace: owner, Name: "net"},
			Spec:       netv1.NetworkSpec{CIDRs: []string{"10.231.0.0/16"}},
		}
		subnet := &netv1.Subnet{
			ObjectMeta: metav1.ObjectMeta{Namespace: owner, Name: "subnet"},
			Spec:       netv1.SubnetSpec{NetworkRef: netv1.ObjectRef{Name: "net"}, CIDRs: []string{"10.231.1.0/24"}},
		}
		group := &netv1.SecurityGroup{
			ObjectMeta: metav1.ObjectMeta{Namespace: owner, Name: "group"},
			Spec: netv1.SecurityGroupSpec{
				Egress: []netv1.EgressRule{{To: netv1.Peer{CIDR: "0.0.0.0/0"}}},
			},
		}
		for _, obj := range []client.Object{network, subnet, group} {
			framework.ExpectNoError(c.Create(context.Background(), obj))
			ginkgo.DeferCleanup(func() {
				framework.ExpectNoError(client.IgnoreNotFound(c.Delete(context.Background(), obj)))
			})
		}
		admissionWaitReady(c, subnet, &subnet.Status.Status)
		admissionWaitReady(c, group, &group.Status.Status)

		ginkgo.By("Attaching a pod of the owner")
		own := admissionPod(owner, "own", map[string]string{
			util.LogicalSwitchAnnotation:            owner + "/subnet",
			"fabric.cloudyfolks.io/security_groups": owner + "/group",
		})
		own = f.PodClient().CreateSync(own)
		framework.ExpectEqual(own.Annotations[util.LogicalSwitchAnnotation], subnet.Status.OVNName)

		ginkgo.By("Creating another tenant")
		other, err := f.CreateNamespace(context.Background(), "network-admission-other", nil)
		framework.ExpectNoError(err)
		otherNetwork := &netv1.Network{
			ObjectMeta: metav1.ObjectMeta{Namespace: other.Name, Name: "net"},
			Spec:       netv1.NetworkSpec{CIDRs: []string{"10.232.0.0/16"}},
		}
		framework.ExpectNoError(c.Create(context.Background(), otherNetwork))
		ginkgo.DeferCleanup(func() {
			framework.ExpectNoError(client.IgnoreNotFound(c.Delete(context.Background(), otherNetwork)))
		})

		for name, annotations := range map[string]map[string]string{
			"foreign-subnet": {util.LogicalSwitchAnnotation: owner + "/subnet"},
			"foreign-group":  {"fabric.cloudyfolks.io/security_groups": group.Status.OVNName},
		} {
			ginkgo.By("Refusing pod " + name)
			pod := admissionPod(other.Name, name, annotations)
			_, err := f.ClientSet.CoreV1().Pods(other.Name).Create(context.Background(), pod, metav1.CreateOptions{})
			framework.ExpectNoError(err)
			admissionWaitRefused(f, other.Name, name)
			got, err := f.ClientSet.CoreV1().Pods(other.Name).Get(context.Background(), name, metav1.GetOptions{})
			framework.ExpectNoError(err)
			framework.ExpectEmpty(got.Annotations[util.IPAddressAnnotation], "a refused pod has no address")
		}
	})
})

func admissionClient() client.Client {
	ginkgo.GinkgoHelper()

	config, err := k8sframework.LoadConfig()
	framework.ExpectNoError(err)
	// Custom resources have no protobuf.
	config.ContentType, config.AcceptContentTypes = "", ""
	scheme := runtime.NewScheme()
	framework.ExpectNoError(netv1.AddToScheme(scheme))
	c, err := client.New(config, client.Options{Scheme: scheme})
	framework.ExpectNoError(err)
	return c
}

func admissionWaitReady(c client.Client, obj client.Object, status *netv1.Status) {
	ginkgo.GinkgoHelper()

	framework.WaitUntil(2*time.Second, 2*time.Minute, func(ctx context.Context) (bool, error) {
		if err := c.Get(ctx, client.ObjectKeyFromObject(obj), obj); err != nil {
			return false, err
		}
		for _, condition := range status.Conditions {
			if condition.Type == netv1.ConditionReady {
				return condition.Status == metav1.ConditionTrue, nil
			}
		}
		return false, nil
	}, "Ready of "+obj.GetName())
}

func admissionPod(namespace, name string, annotations map[string]string) *corev1.Pod {
	return framework.MakePod(namespace, name, nil, annotations, framework.PauseImage, nil, nil)
}

func admissionWaitRefused(f *framework.Framework, namespace, name string) {
	ginkgo.GinkgoHelper()

	selector := fmt.Sprintf("involvedObject.name=%s,reason=PodNetworkAllocationFailed", name)
	framework.WaitUntil(2*time.Second, 2*time.Minute, func(ctx context.Context) (bool, error) {
		events, err := f.ClientSet.CoreV1().Events(namespace).List(ctx, metav1.ListOptions{FieldSelector: selector})
		if err != nil {
			return false, err
		}
		return len(events.Items) != 0, nil
	}, "the refusal event of pod "+name)
}
