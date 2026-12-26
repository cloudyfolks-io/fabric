package network

import (
	"context"
	"encoding/json"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	e2epodoutput "k8s.io/kubernetes/test/e2e/framework/pod/output"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/util"
	"github.com/cloudyfolks-io/fabric/test/e2e/framework"
)

// A platform on the network API as Bedrock sets one up: the management Subnets of the tenant
// pods in its own namespace, a second interface by the NetworkAttachmentDefinition
// kube-system/vpc, and in each project a Network, a Subnet and a SecurityGroup named default.
// Every tenant pod carries the annotations that Bedrock renders, with its management routes.
const (
	projectPlatformNamespace = "bedrock-system"
	projectTenantLabel       = "bedrock.cloudyfolks.io/tenant"

	projectWorkloadSubnet  = "tenant-workload"
	projectManagedSubnet   = "tenant-managed"
	projectWorkloadCIDR    = "100.72.0.0/16"
	projectWorkloadGateway = "100.72.0.1"
	projectManagedCIDR     = "100.80.0.0/16"
	projectManagedGateway  = "100.80.0.1"

	projectCIDR    = "10.40.0.0/16"
	projectSubnet  = "10.40.0.0/24"
	projectPeerIP  = "10.40.0.50"
	projectDefault = "default"

	// The ranges of the cluster: pods of the platform and their join network.
	projectJoinCIDR    = "100.64.0.0/16"
	projectPodCIDR     = "10.16.0.0/16"
	projectServiceCIDR = "10.96.0.0/12"

	projectNet1 = "vpc.kube-system.fabric.cloudyfolks.io/"
	projectEth0 = "fabric.cloudyfolks.io/"
)

var _ = framework.SerialDescribe("[group:network] a project of a platform", func() {
	f := framework.NewDefaultFramework("netapi-project")

	framework.ConformanceIt("should wire tenant pods on their management and project interfaces and keep projects apart", func(ctx context.Context) {
		c := framework.NewNetClient()

		ginkgo.By("Naming the namespace of the platform in the configuration")
		projectPlatform(ctx, f)

		ginkgo.By("Making the management Subnets and their SecurityGroups")
		nodeCIDR := env.CIDR
		platform := []string{nodeCIDR, projectJoinCIDR, projectPodCIDR}
		for _, plane := range []struct {
			name, cidr, gateway string
			to                  []string
		}{
			{projectWorkloadSubnet, projectWorkloadCIDR, projectWorkloadGateway, nil},
			{projectManagedSubnet, projectManagedCIDR, projectManagedGateway, []string{projectServiceCIDR}},
		} {
			subnet := &netv1.Subnet{
				ObjectMeta: metav1.ObjectMeta{Namespace: projectPlatformNamespace, Name: plane.name},
				Spec: netv1.SubnetSpec{
					NetworkRef:          netv1.ObjectRef{Namespace: netapi.ClusterNetwork.Namespace, Name: netapi.ClusterNetwork.Name},
					CIDRs:               []string{plane.cidr},
					Gateway:             plane.gateway,
					DHCP:                &netv1.DHCP{MTU: 1500},
					Isolated:            true,
					IsolationExceptions: &netv1.IsolationExceptions{From: platform, To: plane.to},
					AllowedNamespaces: netv1.AllowedNamespaces{
						From: netv1.NamespacesFromSelector,
						Selector: &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{
							{Key: projectTenantLabel, Operator: metav1.LabelSelectorOpExists},
						}},
					},
				},
			}
			group := &netv1.SecurityGroup{ObjectMeta: metav1.ObjectMeta{Namespace: projectPlatformNamespace, Name: plane.name}}
			for _, cidr := range platform {
				group.Spec.Ingress = append(group.Spec.Ingress, netv1.IngressRule{RuleMatch: projectRule(), From: netv1.Peer{CIDR: cidr}})
			}
			for _, cidr := range plane.to {
				group.Spec.Egress = append(group.Spec.Egress, netv1.EgressRule{RuleMatch: projectRule(), To: netv1.Peer{CIDR: cidr}})
			}
			projectCreate(ctx, c, subnet, &subnet.Status.Status)
			projectCreate(ctx, c, group, &group.Status.Status)
		}

		ginkgo.By("Making the NetworkAttachmentDefinition of the second interface")
		nad := framework.MakeNetworkAttachmentDefinition("vpc", netapi.ConfigMapNamespace,
			`{"cniVersion":"0.3.1","type":"fabric","server_socket":"/run/openvswitch/fabric-daemon.sock","provider":"vpc.kube-system.fabric"}`)
		f.NetworkAttachmentDefinitionClientNS(netapi.ConfigMapNamespace).Create(nad)
		ginkgo.DeferCleanup(func() {
			f.NetworkAttachmentDefinitionClientNS(netapi.ConfigMapNamespace).Delete("vpc")
		})

		ginkgo.By("Making two projects with the same ranges")
		first := f.Namespace.Name
		other, err := f.CreateNamespace(ctx, f.BaseName+"-other", nil)
		framework.ExpectNoError(err)
		second := other.Name
		for _, namespace := range []string{first, second} {
			projectLabel(ctx, f, namespace)
			projectObjects(ctx, c, namespace)
		}

		ginkgo.By("Starting a server of the platform behind a Service")
		server := framework.MakePod(projectPlatformNamespace, "platform", map[string]string{"app": "platform"}, nil,
			framework.AgnhostImage, nil, []string{"netexec", "--http-port", strconv.Itoa(podPort)})
		server = projectStart(ctx, f, server)
		service := &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{Namespace: projectPlatformNamespace, Name: "platform"},
			Spec: corev1.ServiceSpec{
				Selector: map[string]string{"app": "platform"},
				Ports:    []corev1.ServicePort{{Port: podPort}},
			},
		}
		service, err = f.ClientSet.CoreV1().Services(projectPlatformNamespace).Create(ctx, service, metav1.CreateOptions{})
		framework.ExpectNoError(err)
		ginkgo.DeferCleanup(func(ctx context.Context) {
			err := f.ClientSet.CoreV1().Services(projectPlatformNamespace).Delete(ctx, service.Name, metav1.DeleteOptions{})
			framework.ExpectNoError(err)
		})

		ginkgo.By("Starting the tenant pods")
		platformRoutes := []string{nodeCIDR, projectJoinCIDR, projectPodCIDR}
		managedRoutes := append(slices.Clone(platformRoutes), projectServiceCIDR)
		workload := projectClassPod(first, "workload", projectWorkloadSubnet, projectWorkloadGateway, platformRoutes, "")
		peer := projectClassPod(first, "peer", projectWorkloadSubnet, projectWorkloadGateway, platformRoutes, projectPeerIP)
		managed := projectClassPod(first, "managed", projectManagedSubnet, projectManagedGateway, managedRoutes, "")
		managed.Labels["network.cloudyfolks.com/class"] = "managed"
		foreign := projectClassPod(second, "workload", projectWorkloadSubnet, projectWorkloadGateway, platformRoutes, "")
		workload = projectStart(ctx, f, workload)
		peer = projectStart(ctx, f, peer)
		managed = projectStart(ctx, f, managed)
		foreign = projectStart(ctx, f, foreign)

		ginkgo.By("Checking both interfaces and the management routes")
		for _, pod := range []*corev1.Pod{workload, peer, managed, foreign} {
			gateway, routes := projectWorkloadGateway, platformRoutes
			if pod.Name == managed.Name && pod.Namespace == managed.Namespace {
				gateway, routes = projectManagedGateway, managedRoutes
			}
			table, err := e2epodoutput.RunHostCmd(pod.Namespace, pod.Name, "ip -4 route")
			framework.ExpectNoError(err)
			gomega.Expect(table).To(gomega.MatchRegexp(`default via 10\.40\.0\.1 dev net1`), "pod %s/%s: %s", pod.Namespace, pod.Name, table)
			for _, destination := range routes {
				gomega.Expect(table).To(gomega.ContainSubstring(destination+" via "+gateway+" dev eth0"), "pod %s/%s", pod.Namespace, pod.Name)
			}
		}

		ginkgo.By("Reaching a pod of the same project on the project network")
		curlFrom(fromPod(workload), projectPeerIP, podPort, "hostname")

		ginkgo.By("Not reaching it from the other project")
		_, err = e2epodoutput.RunHostCmd(foreign.Namespace, foreign.Name, curl(projectPeerIP, podPort, "hostname"))
		gomega.Expect(err).To(gomega.HaveOccurred())

		ginkgo.By("Reaching a tenant pod on its management interface from the platform")
		curlFrom(fromPod(server), projectAddress(workload, util.IPAddressAnnotation), podPort, "hostname")

		ginkgo.By("Not reaching it on that interface from a tenant pod")
		for _, from := range []*corev1.Pod{peer, foreign} {
			noRoute(fromPod(from), projectAddress(workload, util.IPAddressAnnotation), podPort)
		}

		ginkgo.By("Not reaching the platform from a workload pod")
		noRoute(fromPod(workload), service.Spec.ClusterIP, podPort)
		noRoute(fromPod(workload), server.Status.PodIP, podPort)

		ginkgo.By("Reaching a service of the platform by the management routes of a managed pod")
		answer := curlFrom(fromPod(managed), service.Spec.ClusterIP, podPort, "clientip")
		gomega.Expect(clientAddress(answer)).To(gomega.Equal(projectAddress(managed, util.IPAddressAnnotation)))

		ginkgo.By("Refusing a platform group on the project interface and a route past the gateway")
		for name, change := range map[string]func(map[string]string){
			"platform-group": func(a map[string]string) {
				a[projectNet1+"security_groups"] = projectPlatformNamespace + "/" + projectWorkloadSubnet
			},
			"other-gateway": func(a map[string]string) {
				a[projectEth0+"routes"] = `[{"dst":"10.16.0.0/16","gw":"100.72.0.9"}]`
			},
		} {
			pod := projectClassPod(first, name, projectWorkloadSubnet, projectWorkloadGateway, platformRoutes, "")
			change(pod.Annotations)
			projectPod(ctx, f, pod)
			admissionWaitRefused(f, first, name)
		}
	})
})

func projectRule() netv1.RuleMatch {
	return netv1.RuleMatch{Action: netv1.RuleAllow, Priority: 500, Protocol: netv1.RuleProtocolAll}
}

// projectPlatform makes bedrock-system a namespace of the platform, and gives the
// configuration back afterwards.
func projectPlatform(ctx context.Context, f *framework.Framework) {
	ginkgo.GinkgoHelper()

	namespaces := f.ClientSet.CoreV1().Namespaces()
	_, err := namespaces.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: projectPlatformNamespace}}, metav1.CreateOptions{})
	framework.ExpectNoError(err)
	ginkgo.DeferCleanup(func(ctx context.Context) {
		framework.ExpectNoError(namespaces.Delete(ctx, projectPlatformNamespace, metav1.DeleteOptions{}))
		framework.WaitUntil(2*time.Second, 3*time.Minute, func(ctx context.Context) (bool, error) {
			_, err := namespaces.Get(ctx, projectPlatformNamespace, metav1.GetOptions{})
			return k8serrors.IsNotFound(err), client.IgnoreNotFound(err)
		}, "the namespace "+projectPlatformNamespace+" to be gone")
	})

	maps := f.ClientSet.CoreV1().ConfigMaps(netapi.ConfigMapNamespace)
	value := projectPlatformNamespace + "," + netapi.ConfigMapNamespace
	config, err := maps.Get(ctx, netapi.ConfigMapName, metav1.GetOptions{})
	switch {
	case k8serrors.IsNotFound(err):
		config = &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: netapi.ConfigMapName},
			Data:       map[string]string{netapi.ConfigPlatformNamespaces: value},
		}
		_, err = maps.Create(ctx, config, metav1.CreateOptions{})
		framework.ExpectNoError(err)
		ginkgo.DeferCleanup(func(ctx context.Context) {
			framework.ExpectNoError(maps.Delete(ctx, netapi.ConfigMapName, metav1.DeleteOptions{}))
		})
	default:
		framework.ExpectNoError(err)
		before := config.DeepCopy()
		if config.Data == nil {
			config.Data = map[string]string{}
		}
		config.Data[netapi.ConfigPlatformNamespaces] = value
		_, err = maps.Update(ctx, config, metav1.UpdateOptions{})
		framework.ExpectNoError(err)
		ginkgo.DeferCleanup(func(ctx context.Context) {
			current, err := maps.Get(ctx, netapi.ConfigMapName, metav1.GetOptions{})
			framework.ExpectNoError(err)
			current.Data = before.Data
			_, err = maps.Update(ctx, current, metav1.UpdateOptions{})
			framework.ExpectNoError(err)
		})
	}
}

func projectLabel(ctx context.Context, f *framework.Framework, namespace string) {
	ginkgo.GinkgoHelper()

	ns, err := f.ClientSet.CoreV1().Namespaces().Get(ctx, namespace, metav1.GetOptions{})
	framework.ExpectNoError(err)
	ns.Labels[projectTenantLabel] = namespace
	_, err = f.ClientSet.CoreV1().Namespaces().Update(ctx, ns, metav1.UpdateOptions{})
	framework.ExpectNoError(err)
}

// projectObjects makes the default Network, Subnet and SecurityGroup of a project.
func projectObjects(ctx context.Context, c client.Client, namespace string) {
	ginkgo.GinkgoHelper()

	meta := metav1.ObjectMeta{Namespace: namespace, Name: projectDefault}
	network := &netv1.Network{ObjectMeta: meta, Spec: netv1.NetworkSpec{
		CIDRs:             []string{projectCIDR},
		AllowedNamespaces: netv1.AllowedNamespaces{From: netv1.NamespacesFromSame},
	}}
	subnet := &netv1.Subnet{ObjectMeta: meta, Spec: netv1.SubnetSpec{
		NetworkRef: netv1.ObjectRef{Name: projectDefault},
		CIDRs:      []string{projectSubnet},
		DHCP:       &netv1.DHCP{Enabled: true},
	}}
	group := &netv1.SecurityGroup{ObjectMeta: meta, Spec: netv1.SecurityGroupSpec{
		// The members of the group reach each other.
		Ingress: []netv1.IngressRule{{RuleMatch: projectRule(), From: netv1.Peer{SecurityGroupRef: &netv1.LocalRef{Name: projectDefault}}}},
		Egress:  []netv1.EgressRule{{RuleMatch: netv1.RuleMatch{Action: netv1.RuleAllow}, To: netv1.Peer{CIDR: "0.0.0.0/0"}}},
	}}
	projectCreate(ctx, c, network, &network.Status.Status)
	projectCreate(ctx, c, subnet, &subnet.Status.Status)
	projectCreate(ctx, c, group, &group.Status.Status)
}

func projectCreate(ctx context.Context, c client.Client, obj client.Object, status *netv1.Status) {
	ginkgo.GinkgoHelper()

	framework.ExpectNoError(c.Create(ctx, obj))
	// Cleanups run last first, after those of the pods.
	ginkgo.DeferCleanup(func() { framework.DeleteNetSync(c, obj) })
	framework.WaitNetReady(c, obj, status)
}

// projectClassPod is a tenant pod with the annotations that Bedrock renders for a pod of a
// class: eth0 on the management Subnet of the class with routes by its gateway, and net1 on
// the default Subnet of the project.
func projectClassPod(namespace, name, management, gateway string, destinations []string, address string) *corev1.Pod {
	ginkgo.GinkgoHelper()

	type route struct {
		Destination string `json:"dst"`
		Gateway     string `json:"gw"`
	}
	routes := make([]route, 0, len(destinations))
	for _, destination := range destinations {
		_, prefix, err := net.ParseCIDR(destination)
		framework.ExpectNoError(err)
		routes = append(routes, route{Destination: prefix.String(), Gateway: gateway})
	}
	encoded, err := json.Marshal(routes)
	framework.ExpectNoError(err)

	managementRef := projectPlatformNamespace + "/" + management
	own := namespace + "/" + projectDefault
	annotations := map[string]string{
		"k8s.v1.cni.cncf.io/networks":   "kube-system/vpc",
		projectEth0 + "logical_switch":  managementRef,
		projectEth0 + "security_groups": managementRef,
		projectEth0 + "port_security":   "true",
		projectEth0 + "default_route":   "false",
		projectEth0 + "routes":          string(encoded),
		projectNet1 + "logical_switch":  own,
		projectNet1 + "security_groups": own,
		projectNet1 + "port_security":   "true",
		projectNet1 + "default_route":   "true",
	}
	if address != "" {
		annotations[projectNet1+"ip_address"] = address
	}
	return framework.MakePod(namespace, name, map[string]string{"network.cloudyfolks.com/class": "workload"}, annotations,
		framework.AgnhostImage, nil, []string{"netexec", "--http-port", strconv.Itoa(podPort)})
}

// projectPod creates the pod. It is deleted before the objects that it uses: a Subnet
// waits for every pod that has an address of it, a refused one too.
func projectPod(ctx context.Context, f *framework.Framework, pod *corev1.Pod) {
	ginkgo.GinkgoHelper()

	pods := f.ClientSet.CoreV1().Pods(pod.Namespace)
	_, err := pods.Create(ctx, pod, metav1.CreateOptions{})
	framework.ExpectNoError(err)
	ginkgo.DeferCleanup(func(ctx context.Context) {
		framework.ExpectNoError(client.IgnoreNotFound(pods.Delete(ctx, pod.Name, metav1.DeleteOptions{})))
		framework.WaitUntil(2*time.Second, 2*time.Minute, func(ctx context.Context) (bool, error) {
			_, err := pods.Get(ctx, pod.Name, metav1.GetOptions{})
			return k8serrors.IsNotFound(err), client.IgnoreNotFound(err)
		}, "pod "+pod.Name+" to be gone")
	})
}

// projectStart is projectPod that waits until the pod runs.
func projectStart(ctx context.Context, f *framework.Framework, pod *corev1.Pod) *corev1.Pod {
	ginkgo.GinkgoHelper()

	projectPod(ctx, f, pod)
	pods := f.ClientSet.CoreV1().Pods(pod.Namespace)
	framework.WaitUntil(2*time.Second, 2*time.Minute, func(ctx context.Context) (bool, error) {
		current, err := pods.Get(ctx, pod.Name, metav1.GetOptions{})
		if err != nil {
			return false, err
		}
		pod = current
		return pod.Status.Phase == corev1.PodRunning, nil
	}, "pod "+pod.Namespace+"/"+pod.Name+" to run")
	return pod
}

// projectAddress is the IPv4 address of an annotation of the pod.
func projectAddress(pod *corev1.Pod, annotation string) string {
	address, _, _ := strings.Cut(pod.Annotations[annotation], ",")
	gomega.Expect(address).NotTo(gomega.BeEmpty(), "%s of pod %s", annotation, pod.Name)
	return address
}
