// The spec of fabric-api-28: the move of a hub with three spokes. Two spokes leave by
// themselves and reach the third through the hub. The default route of the third goes
// through the hub, which translates its range.
package network

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/rest"
	k8sframework "k8s.io/kubernetes/test/e2e/framework"
	e2enode "k8s.io/kubernetes/test/e2e/framework/node"
	e2epodoutput "k8s.io/kubernetes/test/e2e/framework/pod/output"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/client/clientset/versioned"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/netconvert"
	"github.com/cloudyfolks-io/fabric/pkg/util"
	"github.com/cloudyfolks-io/fabric/test/e2e/framework"
)

var _ = framework.SerialDescribe("[group:network] transit through a peering", func() {
	f := framework.NewDefaultFramework("network-transit")

	framework.ConformanceIt("converts a hub with its spokes while spokes keep reaching each other and the outside", func(ctx context.Context) {
		ns := f.Namespace.Name
		scheme, err := netapi.NewScheme()
		framework.ExpectNoError(err)
		config, err := k8sframework.LoadConfig()
		framework.ExpectNoError(err)
		config.ContentType, config.AcceptContentTypes = "", ""
		// The records of the engine are locked, and only an administrator of the cluster
		// converts them.
		config.Impersonate = rest.ImpersonationConfig{UserName: "transit-admin", Groups: []string{"system:masters"}}
		c, err := client.New(config, client.Options{Scheme: scheme})
		framework.ExpectNoError(err)
		f.FabricClientSet, err = versioned.NewForConfig(config)
		framework.ExpectNoError(err)

		externalSubnet := routerPortsSubnet()

		nodes, err := e2enode.GetReadySchedulableNodes(ctx, f.ClientSet)
		framework.ExpectNoError(err)
		gateway := nodes.Items[0].Name
		framework.ExpectNoError(util.PatchLabels(f.ClientSet.CoreV1().Nodes(), gateway, util.KVPatch{util.ExGatewayLabel: "true"}))
		ginkgo.DeferCleanup(func() {
			framework.ExpectNoError(util.PatchLabels(f.ClientSet.CoreV1().Nodes(), gateway, util.KVPatch{util.ExGatewayLabel: nil}))
		})

		ginkgo.By("Creating the hub and its spokes as the engine has them")
		suffix := framework.RandomSuffix()
		hub, a, b, spoke := "hub-"+suffix, "a-"+suffix, "b-"+suffix, "c-"+suffix
		names := []string{hub, a, b, spoke}
		cidr := map[string]string{hub: "10.221.0.0/24", a: "10.222.0.0/24", b: "10.223.0.0/24", spoke: "10.224.0.0/24"}
		route := func(to, hop string) *fabricv1.StaticRoute {
			return &fabricv1.StaticRoute{Policy: fabricv1.PolicyDst, CIDR: to, NextHopIP: hop}
		}
		peer := func(remote, address string) *fabricv1.VpcPeering {
			return &fabricv1.VpcPeering{RemoteVpc: remote, LocalConnectIP: address}
		}
		out := route("0.0.0.0/0", env.Gateway)
		spec := map[string]fabricv1.VpcSpec{
			hub: {
				StaticRoutes: []*fabricv1.StaticRoute{out, route(cidr[a], "169.254.101.2"), route(cidr[b], "169.254.102.2"), route(cidr[spoke], "169.254.103.2")},
				VpcPeerings:  []*fabricv1.VpcPeering{peer(a, "169.254.101.1/30"), peer(b, "169.254.102.1/30"), peer(spoke, "169.254.103.1/30")},
			},
			a: {
				StaticRoutes: []*fabricv1.StaticRoute{out, route(cidr[hub], "169.254.101.1"), route(cidr[spoke], "169.254.101.1")},
				VpcPeerings:  []*fabricv1.VpcPeering{peer(hub, "169.254.101.2/30")},
			},
			b: {
				StaticRoutes: []*fabricv1.StaticRoute{out, route(cidr[hub], "169.254.102.1"), route(cidr[spoke], "169.254.102.1")},
				VpcPeerings:  []*fabricv1.VpcPeering{peer(hub, "169.254.102.2/30")},
			},
			spoke: {
				StaticRoutes: []*fabricv1.StaticRoute{route("0.0.0.0/0", "169.254.103.1"), route(cidr[hub], "169.254.103.1"), route(cidr[a], "169.254.103.1"), route(cidr[b], "169.254.103.1")},
				VpcPeerings:  []*fabricv1.VpcPeering{peer(hub, "169.254.103.2/30")},
			},
		}
		for _, name := range names {
			// The third spoke has no port on the network of the outside: it would be a
			// connected network of its router, past the hub.
			vpc := framework.MakeVpc(name, "", name != spoke, false, []string{ns})
			if name != spoke {
				vpc.Spec.ExtraExternalSubnets = []string{externalSubnet}
			}
			vpc.Spec.StaticRoutes, vpc.Spec.VpcPeerings = spec[name].StaticRoutes, spec[name].VpcPeerings
			ginkgo.DeferCleanup(func() { f.VpcClient().DeleteSync(name) })
			f.VpcClient().CreateSync(vpc)
		}
		for _, name := range names {
			subnet := name + "-s"
			gw := strings.TrimSuffix(cidr[name], "0/24") + "1"
			ginkgo.DeferCleanup(func() { f.SubnetClient().DeleteSync(subnet) })
			f.SubnetClient().CreateSync(framework.MakeSubnet(subnet, "", cidr[name], gw, name, util.OvnProvider, nil, nil, nil))
		}

		ginkgo.By("Giving the hub and two spokes their SNAT rules, the hub also one for the third spoke")
		snat := func(name, eip, vpc, subnet, source string) {
			ginkgo.DeferCleanup(func() { f.OvnSnatRuleClient().DeleteSync(name) })
			f.OvnSnatRuleClient().CreateSync(framework.MakeOvnSnatRule(name, eip, subnet, "", vpc, source))
		}
		address := map[string]string{}
		for _, name := range []string{hub, a, b} {
			eip := name + "-out"
			ginkgo.DeferCleanup(func() { f.OvnEipClient().DeleteSync(eip) })
			address[name] = f.OvnEipClient().CreateSync(framework.MakeOvnEip(eip, externalSubnet, "", "", "", util.OvnEipTypeNAT)).Status.V4Ip
			snat(eip, eip, "", name+"-s", "")
		}
		snat(hub+"-"+spoke, hub+"-out", hub, "", cidr[spoke])

		pods := map[string]*corev1.Pod{}
		for _, name := range names {
			pods[name] = podIn(f, name, name+"-s")
		}

		ginkgo.By("Keeping traffic running between the spokes and to the outside")
		type flow struct {
			from, to, path, as string
			port               int
		}
		server := func(from, to string) flow {
			return flow{from: from, to: pods[to].Status.PodIP, port: podPort, path: "hostname"}
		}
		outside := func(from, as string) flow {
			return flow{from: from, to: env.OutsideIP, port: outsidePort, path: "clientip", as: as}
		}
		flows := []flow{
			server(a, spoke), server(b, spoke), server(spoke, a), server(spoke, b), server(spoke, hub), server(a, hub),
			outside(spoke, address[hub]), outside(a, address[a]), outside(b, address[b]),
		}
		for i, one := range flows {
			from := pods[one.from]
			answer := curlFrom(fromPod(from), one.to, one.port, one.path)
			if one.as != "" {
				framework.ExpectEqual(clientAddress(answer), one.as, "%s leaves with another address", one.from)
			}
			e2epodoutput.RunHostCmdOrDie(ns, from.Name, fmt.Sprintf(
				"nohup sh -c 'while true; do %s >/dev/null 2>&1 && echo >>/tmp/%d.passed || date >>/tmp/%d.lost; sleep 0.2; done' >/dev/null 2>&1 &",
				curl(one.to, one.port, one.path), i, i,
			))
		}
		count := func(i int, suffix string) int {
			file := fmt.Sprintf("/tmp/%d.%s", i, suffix)
			out := e2epodoutput.RunHostCmdOrDie(ns, pods[flows[i].from].Name, "touch "+file+"; wc -l <"+file)
			n, err := strconv.Atoi(strings.TrimSpace(out))
			framework.ExpectNoError(err)
			return n
		}
		routes := nbRows("Logical_Router_Static_Route", "_uuid,ip_prefix,nexthop")
		nats := nbRows("NAT", "_uuid,type,logical_ip,external_ip")

		ginkgo.By("Stopping fabric-controller")
		deployments := f.ClientSet.AppsV1().Deployments("kube-system")
		scale, err := deployments.GetScale(ctx, "fabric-controller", metav1.GetOptions{})
		framework.ExpectNoError(err)
		replicas := scale.Spec.Replicas
		scaleTo := func(ctx context.Context, n int32) {
			ginkgo.GinkgoHelper()
			scale, err := deployments.GetScale(ctx, "fabric-controller", metav1.GetOptions{})
			framework.ExpectNoError(err)
			scale.Spec.Replicas = n
			_, err = deployments.UpdateScale(ctx, "fabric-controller", scale, metav1.UpdateOptions{})
			framework.ExpectNoError(err)
			gomega.Eventually(func() (bool, error) {
				d, err := deployments.Get(ctx, "fabric-controller", metav1.GetOptions{})
				return err == nil && d.Status.Replicas == n && d.Status.AvailableReplicas == n, err
			}).WithTimeout(3 * time.Minute).Should(gomega.BeTrue())
		}
		start := func(ctx context.Context) { scaleTo(ctx, replicas) }
		ginkgo.DeferCleanup(start)
		scaleTo(ctx, 0)

		ginkgo.By("Converting and applying")
		namespace := &corev1.Namespace{}
		framework.ExpectNoError(c.Get(ctx, client.ObjectKey{Name: ns}, namespace))
		objects := []client.Object{namespace}
		record := f.SubnetClient().Get(externalSubnet)
		vlan := &fabricv1.Vlan{}
		framework.ExpectNoError(c.Get(ctx, client.ObjectKey{Name: record.Spec.Vlan}, vlan))
		objects = append(objects, record, vlan)
		for _, name := range names {
			vpc := f.VpcClient().Get(name)
			objects = append(objects, vpc, f.SubnetClient().Get(name+"-s"))
			// An export of a region of 1.2 holds an OvnEip for each port of a router on an
			// external network.
			for _, port := range vpc.Status.ExternalPorts {
				ip, _, _ := strings.Cut(port.IP, ",")
				eip := framework.MakeOvnEip(name+"-"+port.Subnet, port.Subnet, ip, "", port.MAC, util.OvnEipTypeLRP)
				objects = append(objects, eip)
			}
		}
		for _, name := range []string{hub, a, b} {
			objects = append(objects, f.OvnEipClient().Get(name+"-out"), f.OvnSnatRuleClient().Get(name+"-out"))
		}
		objects = append(objects, f.OvnSnatRuleClient().Get(hub+"-"+spoke))
		var list corev1.PodList
		framework.ExpectNoError(c.List(ctx, &list, client.InNamespace(ns)))
		for i := range list.Items {
			objects = append(objects, &list.Items[i])
		}
		dump, err := netconvert.ReadDump(netconvertDump(scheme, objects...))
		framework.ExpectNoError(err)
		plan, err := netconvert.Convert(dump, netconvert.Options{})
		framework.ExpectNoError(err)
		framework.ExpectEmpty(plan.Report.Blocked)
		dir := filepath.Join(ginkgo.GinkgoT().TempDir(), "plan")
		framework.ExpectNoError(plan.Write(dir))
		files, err := netconvert.ReadPlan(dir)
		framework.ExpectNoError(err)
		// The suite has its ExternalNetwork and ProviderNetwork already.
		kinds := []string{"NetworkPeering", "InternetGateway", "ElasticIP", "Subnet", "Network"}
		files.Objects = slices.DeleteFunc(files.Objects, func(o *unstructured.Unstructured) bool { return !slices.Contains(kinds, o.GetKind()) })
		// The public objects go before the records, which they own by then.
		ginkgo.DeferCleanup(func(ctx context.Context) {
			start(ctx)
			for _, kind := range kinds {
				for _, o := range files.Objects {
					if o.GetKind() == kind {
						framework.DeleteNetSync(c, o.DeepCopy())
					}
				}
			}
		})
		done, err := netconvert.Apply(ctx, c, files, netconvert.ApplyOptions{})
		framework.ExpectNoError(err)
		framework.ExpectEqual(done.Created, len(files.Objects))
		// A Subnet is not deleted while it has pods.
		ginkgo.DeferCleanup(func() {
			for _, pod := range pods {
				f.PodClient().DeleteSync(pod.Name)
			}
		})

		ginkgo.By("Starting fabric-controller again")
		var before []int
		for i := range flows {
			before = append(before, count(i, "passed"))
		}
		start(ctx)
		for _, o := range files.Objects {
			obj := o.DeepCopy()
			gomega.Eventually(func() string {
				if err := c.Get(ctx, client.ObjectKeyFromObject(obj), obj); err != nil {
					return err.Error()
				}
				conditions, _, _ := unstructured.NestedSlice(obj.Object, "status", "conditions")
				for _, c := range conditions {
					condition := c.(map[string]any)
					if condition["type"] == netv1.ConditionReady && condition["status"] == "True" {
						return ""
					}
				}
				return fmt.Sprintf("%v", conditions)
			}).WithTimeout(3*time.Minute).Should(gomega.BeEmpty(), "%s %s is not ready", obj.GetKind(), obj.GetName())
		}

		ginkgo.By("Checking that no route or NAT rule was made again")
		gomega.Consistently(func(g gomega.Gomega) {
			g.Expect(nbRows("Logical_Router_Static_Route", "_uuid,ip_prefix,nexthop")).To(gomega.Equal(routes))
			g.Expect(nbRows("NAT", "_uuid,type,logical_ip,external_ip")).To(gomega.ContainElements(nats))
		}, 30*time.Second, 5*time.Second).Should(gomega.Succeed())
		for i, one := range flows {
			gomega.Eventually(func() int { return count(i, "passed") }).WithTimeout(time.Minute).Should(gomega.BeNumerically(">", before[i]))
			framework.ExpectEqual(count(i, "lost"), 0, "requests of %s to %s were lost during the move", one.from, one.to)
		}

		ginkgo.By("Keeping two spokes that do not ask for each other apart")
		noRoute(fromPod(pods[a]), pods[b].Status.PodIP, podPort)

		ginkgo.By("Reaching the outside from a new pod of the third spoke")
		later := framework.MakePod(ns, "later", nil, map[string]string{util.LogicalSwitchAnnotation: spoke + "-s"}, framework.AgnhostImage, nil, []string{"pause"})
		later = f.PodClient().CreateSync(later)
		ginkgo.DeferCleanup(func() { f.PodClient().DeleteSync(later.Name) })
		internetGatewayLeavesAs(later, env.OutsideIP, address[hub])
	})
})

// nbRows are the rows of a table of the northbound database, sorted.
func nbRows(table, columns string) []string {
	ginkgo.GinkgoHelper()

	stdout, stderr, err := framework.NBExec("ovn-nbctl", "--format=csv", "--data=bare", "--no-heading", "--columns="+columns, "list", table)
	framework.ExpectNoError(err, "listing %s: %s", table, stderr)
	rows := strings.Split(strings.TrimSpace(string(stdout)), "\n")
	slices.Sort(rows)
	return rows
}
