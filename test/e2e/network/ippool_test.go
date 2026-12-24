package network

import (
	"context"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	e2eframework "k8s.io/kubernetes/test/e2e/framework"
	"sigs.k8s.io/controller-runtime/pkg/client"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/util"
	"github.com/cloudyfolks-io/fabric/test/e2e/framework"
)

const (
	ippoolTimeout = 2 * time.Minute
	ippoolPoll    = time.Second
)

func ippoolClient() client.Client {
	ginkgo.GinkgoHelper()
	config, err := e2eframework.LoadConfig()
	framework.ExpectNoError(err)
	scheme, err := netapi.NewScheme()
	framework.ExpectNoError(err)
	c, err := client.New(config, client.Options{Scheme: scheme})
	framework.ExpectNoError(err)
	return c
}

func ippoolReady(c client.Client, obj client.Object, conditions func() []metav1.Condition) {
	ginkgo.GinkgoHelper()
	gomega.Eventually(func(ctx context.Context) (bool, error) {
		if err := c.Get(ctx, client.ObjectKeyFromObject(obj), obj); err != nil {
			return false, err
		}
		return meta.IsStatusConditionTrue(conditions(), netv1.ConditionReady), nil
	}).WithTimeout(ippoolTimeout).WithPolling(ippoolPoll).Should(gomega.BeTrue())
}

var _ = ginkgo.Describe("[group:network] IPPool and IPAllocation", func() {
	f := framework.NewDefaultFramework("ippool")

	ginkgo.It("gives a pod an address of its pool and shows it as long as the pod has it", func(ctx context.Context) {
		c := ippoolClient()
		ns := f.Namespace.Name
		network := &netv1.Network{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "net"},
			Spec:       netv1.NetworkSpec{CIDRs: []string{"10.77.0.0/16"}},
		}
		subnet := &netv1.Subnet{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "subnet"},
			Spec:       netv1.SubnetSpec{NetworkRef: netv1.ObjectRef{Name: network.Name}, CIDRs: []string{"10.77.1.0/24"}},
		}
		pool := &netv1.IPPool{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "pool"},
			Spec:       netv1.IPPoolSpec{SubnetRef: netv1.LocalRef{Name: subnet.Name}, IPs: []string{"10.77.1.100"}},
		}
		framework.ExpectNoError(c.Create(ctx, network))
		ginkgo.DeferCleanup(func(ctx context.Context) {
			gomega.Eventually(func() bool {
				for _, obj := range []client.Object{pool, subnet, network} {
					if err := c.Delete(ctx, obj); !apierrors.IsNotFound(err) {
						return false
					}
				}
				return true
			}).WithTimeout(ippoolTimeout).WithPolling(ippoolPoll).Should(gomega.BeTrue())
		})
		framework.ExpectNoError(c.Create(ctx, subnet))
		framework.ExpectNoError(c.Create(ctx, pool))
		ippoolReady(c, subnet, func() []metav1.Condition { return subnet.Status.Conditions })
		ippoolReady(c, pool, func() []metav1.Condition { return pool.Status.Conditions })

		ginkgo.By("Creating a pod that names the pool")
		pod := framework.MakePod(ns, "pod", nil, map[string]string{util.IPPoolAnnotation: pool.Name}, framework.PauseImage, nil, nil)
		pod = f.PodClient().CreateSync(pod)
		framework.ExpectEqual(pod.Annotations[util.IPAddressAnnotation], "10.77.1.100")

		allocations := &netv1.IPAllocationList{}
		gomega.Eventually(func() ([]netv1.IPAllocation, error) {
			err := c.List(ctx, allocations, client.InNamespace(ns))
			return allocations.Items, err
		}).WithTimeout(ippoolTimeout).WithPolling(ippoolPoll).Should(gomega.HaveLen(1))
		spec := allocations.Items[0].Spec
		framework.ExpectEqual(spec.SubnetRef, netv1.ObjectRef{Name: subnet.Name})
		framework.ExpectEqual(spec.OwnerKind, "Pod")
		framework.ExpectEqual(spec.OwnerName, pod.Name)
		framework.ExpectEqual(spec.Addresses, []string{"10.77.1.100"})

		ginkgo.By("Deleting the pod")
		f.PodClient().DeleteSync(pod.Name)
		gomega.Eventually(func() ([]netv1.IPAllocation, error) {
			err := c.List(ctx, allocations, client.InNamespace(ns))
			return allocations.Items, err
		}).WithTimeout(ippoolTimeout).WithPolling(ippoolPoll).Should(gomega.BeEmpty())
	})
})
