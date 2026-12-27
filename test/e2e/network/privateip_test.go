package network

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/util"
	"github.com/cloudyfolks-io/fabric/test/e2e/framework"
)

var _ = framework.Describe("[group:network] PrivateIP", func() {
	f := framework.NewDefaultFramework("private-ip")
	const address = "10.77.0.100"

	ginkgo.It("should move an address between its holders and keep it from others", func(ctx context.Context) {
		scheme, err := netapi.NewScheme()
		framework.ExpectNoError(err)
		api, err := client.New(f.ClientConfig(), client.Options{Scheme: scheme})
		framework.ExpectNoError(err)
		namespace := f.Namespace.Name

		network := &netv1.Network{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "net"},
			Spec:       netv1.NetworkSpec{CIDRs: []string{"10.77.0.0/16"}},
		}
		subnet := &netv1.Subnet{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "subnet"},
			Spec:       netv1.SubnetSpec{NetworkRef: netv1.ObjectRef{Name: network.Name}, CIDRs: []string{"10.77.0.0/24"}},
		}
		framework.ExpectNoError(api.Create(ctx, network))
		framework.ExpectNoError(api.Create(ctx, subnet))
		// Cleanup runs backwards: the address, then the pods, then the Subnet and its Network.
		ginkgo.DeferCleanup(privateIPDelete, api, subnet, network)
		privateIPWait(ctx, api, subnet, func() bool { return subnet.Status.OVNName != "" })

		podClient := f.PodClient()
		annotations := map[string]string{
			util.LogicalSwitchAnnotation:                                       subnet.Status.OVNName,
			fmt.Sprintf(util.PortSecurityAnnotationTemplate, util.OvnProvider): "true",
		}
		macs := map[string]string{}
		for _, name := range []string{"first", "second", "thief", "probe"} {
			pod := framework.MakePrivilegedPod(namespace, name, nil, annotations, f.FabricImage, []string{"sleep", "infinity"}, nil)
			ginkgo.DeferCleanup(podClient.DeleteSync, name)
			pod = podClient.CreateSync(pod)
			macs[name] = pod.Annotations[util.MacAddressAnnotation]
		}

		ip := &netv1.PrivateIP{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "vip"},
			Spec: netv1.PrivateIPSpec{
				SubnetRef: netv1.LocalRef{Name: subnet.Name},
				Address:   address,
				Holders:   []netv1.WorkloadRef{{Kind: netv1.WorkloadPod, Name: "first"}, {Kind: netv1.WorkloadPod, Name: "second"}},
			},
		}
		framework.ExpectNoError(api.Create(ctx, ip))
		ginkgo.DeferCleanup(privateIPDelete, api, ip)
		privateIPWait(ctx, api, ip, func() bool {
			return len(ip.Status.Conditions) != 0 && privateIPReady(ip)
		})

		exec := func(pod, command string) (string, error) {
			stdout, _, err := framework.ExecShellInPod(ctx, f, namespace, pod, command)
			return stdout, err
		}
		announce := func(pod string) {
			_, err := exec(pod, "ip addr add "+address+"/32 dev eth0")
			framework.ExpectNoError(err)
			// arping fails when nobody answers, which an announcement expects.
			_, err = exec(pod, "arping -c 3 -U -i eth0 -S "+address+" "+address+" || true")
			framework.ExpectNoError(err)
		}
		answers := func(holder string) {
			ginkgo.GinkgoHelper()
			framework.WaitUntil(2*time.Second, time.Minute, func(_ context.Context) (bool, error) {
				out, err := exec("probe", "ip neigh flush to "+address+"; ping -c 1 -W 1 "+address+" >/dev/null && ip neigh show to "+address)
				return err == nil && strings.Contains(strings.ToLower(out), strings.ToLower(macs[holder])), nil
			}, holder+" answers for "+address)
		}

		ginkgo.By("Taking the address in the first holder")
		announce("first")
		answers("first")

		ginkgo.By("Moving it to the second holder")
		_, err = exec("first", "ip addr del "+address+"/32 dev eth0")
		framework.ExpectNoError(err)
		announce("second")
		answers("second")

		ginkgo.By("Announcing it from a pod that does not hold it")
		announce("thief")
		// arping prints every reply, so one of the thief is not hidden behind one of the holder.
		for range 5 {
			out, err := exec("probe", "arping -c 3 -i eth0 "+address)
			framework.ExpectNoError(err)
			replies := strings.ToLower(out)
			gomega.Expect(replies).To(gomega.ContainSubstring(strings.ToLower(macs["second"])))
			gomega.Expect(replies).NotTo(gomega.ContainSubstring(strings.ToLower(macs["thief"])))
			time.Sleep(2 * time.Second)
		}
	})
})

func privateIPReady(ip *netv1.PrivateIP) bool {
	for _, condition := range ip.Status.Conditions {
		if condition.Type == netv1.ConditionReady {
			return condition.Status == metav1.ConditionTrue
		}
	}
	return false
}

func privateIPWait(ctx context.Context, api client.Client, obj client.Object, done func() bool) {
	ginkgo.GinkgoHelper()
	framework.WaitUntil(2*time.Second, 2*time.Minute, func(_ context.Context) (bool, error) {
		if err := api.Get(ctx, client.ObjectKeyFromObject(obj), obj); err != nil {
			return false, err
		}
		return done(), nil
	}, fmt.Sprintf("%T %s", obj, obj.GetName()))
}

func privateIPDelete(ctx context.Context, api client.Client, objects ...client.Object) {
	ginkgo.GinkgoHelper()
	for _, obj := range objects {
		framework.ExpectNoError(client.IgnoreNotFound(api.Delete(ctx, obj)))
		framework.WaitUntil(2*time.Second, 2*time.Minute, func(_ context.Context) (bool, error) {
			err := api.Get(ctx, client.ObjectKeyFromObject(obj), obj.DeepCopyObject().(client.Object))
			return client.IgnoreNotFound(err) == nil && err != nil, nil
		}, fmt.Sprintf("%T %s is gone", obj, obj.GetName()))
	}
}
