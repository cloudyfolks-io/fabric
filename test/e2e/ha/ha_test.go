package ha

import (
	"context"
	"flag"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"
	"k8s.io/kubernetes/test/e2e"
	k8sframework "k8s.io/kubernetes/test/e2e/framework"
	"k8s.io/kubernetes/test/e2e/framework/config"
	e2enode "k8s.io/kubernetes/test/e2e/framework/node"
	"k8s.io/utils/set"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega/format"

	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnsb"
	"github.com/cloudyfolks-io/fabric/test/e2e/framework"
	"github.com/cloudyfolks-io/fabric/test/e2e/framework/kind"
)

func init() {
	klog.SetOutput(ginkgo.GinkgoWriter)

	config.CopyFlags(config.Flags, flag.CommandLine)
	k8sframework.RegisterCommonFlags(flag.CommandLine)
	k8sframework.RegisterClusterFlags(flag.CommandLine)
}

// getFileInfo returns the birth time and the checksum of a file.
func getFileInfo(node *kind.Node, filePath string) (string, string) {
	ginkgo.GinkgoHelper()

	stdout, stderr, err := node.Exec("sh", "-c", fmt.Sprintf(`if [ -f "%[1]s" ]; then stat --format "%%W" "%[1]s"; md5sum < "%[1]s"; else echo 0 0 -; fi`, filePath))
	framework.ExpectNoError(err, fmt.Sprintf("failed to get file info of %q on node %s: stdout = %q, stderr = %q", filePath, node.Name(), stdout, stderr))
	fields := strings.Fields(string(stdout))
	framework.ExpectHaveLen(fields, 3, "unexpected file info of %q on node %s: stdout = %q, stderr = %q", filePath, node.Name(), stdout, stderr)
	return fields[0], fields[1]
}

func dbFilePath(db string) string {
	return fmt.Sprintf("/etc/ovn/ovn%s_db.db", db)
}

func dbFileHostPath(db string) string {
	return fmt.Sprintf("/etc/origin/ovn/ovn%s_db.db", db)
}

func raftHeaderFileHostPath(db string) string {
	return fmt.Sprintf("/etc/origin/ovn/ovn%s_db.hdr", db)
}

var dbNames = map[string]string{
	"nb": ovnnb.DatabaseName,
	"sb": ovnsb.DatabaseName,
}

func cmdClusterStatus(db string) string {
	return fmt.Sprintf("ovn-appctl -t /var/run/ovn/ovn%s_db.ctl cluster/status %s", db, dbNames[db])
}

type clusterStatus struct {
	ClusterID string
	ServerID  string
	Address   string
	Servers   map[string]string
}

func parseClusterStatus(s string) *clusterStatus {
	ginkgo.GinkgoHelper()

	status := &clusterStatus{
		Servers: make(map[string]string),
	}
	for line := range strings.SplitSeq(s, "\n") {
		fields := strings.Fields(line)
		switch {
		case strings.HasPrefix(line, "Cluster ID:"):
			status.ClusterID = fields[len(fields)-2]
		case strings.HasPrefix(line, "Server ID:"):
			status.ServerID = fields[len(fields)-2]
		case strings.HasPrefix(line, "Address:"):
			status.Address = fields[len(fields)-1]
		case slices.Contains(fields, "at"):
			status.Servers[fields[0]] = strings.TrimSuffix(fields[slices.Index(fields, "at")+1], ")")
		}
	}
	framework.ExpectNotEmpty(status.ClusterID, "parsing cluster ID from cluster status:\n%s", s)
	framework.ExpectNotEmpty(status.ServerID, "parsing server ID from cluster status:\n%s", s)
	framework.ExpectNotEmpty(status.Address, "parsing address from cluster status:\n%s", s)
	framework.ExpectHaveKeyWithValue(status.Servers, status.ServerID, status.Address, "parsing servers from cluster status:\n%s", s)

	return status
}

func getDbSidsFromClusterStatus(f *framework.Framework, deploy *appsv1.Deployment) map[string]set.Set[string] {
	ginkgo.GinkgoHelper()

	ginkgo.By("Getting pods of deployment " + deploy.Name)
	deployClient := f.DeploymentClientNS(deploy.Namespace)
	pods, err := deployClient.GetAllPods(deploy)
	framework.ExpectNoError(err)
	framework.ExpectHaveLen(pods.Items, int(*deploy.Spec.Replicas))

	expectedCount := len(pods.Items)
	dbServers := make(map[string]map[string]string)
	for _, db := range [...]string{"nb", "sb"} {
		ginkgo.By("Waiting for ovn" + db + " db cluster to show all servers on every ovn-central pod")
		for pod := range slices.Values(pods.Items) {
			var lastStdout, lastStderr string
			framework.WaitUntil(time.Second, 30*time.Second, func(_ context.Context) (bool, error) {
				stdout, stderr, err := framework.ExecShellInPod(context.Background(), f, pod.Namespace, pod.Name, cmdClusterStatus(db))
				if err != nil {
					return false, nil
				}
				lastStdout, lastStderr = stdout, stderr
				var count int
				for line := range strings.SplitSeq(stdout, "\n") {
					if slices.Contains(strings.Fields(line), "at") {
						count++
					}
				}
				return count == expectedCount, nil
			}, fmt.Sprintf("ovn%s db on pod %s to show %d servers", db, pod.Name, expectedCount))

			status := parseClusterStatus(lastStdout)
			framework.ExpectHaveLen(status.Servers, expectedCount, "unexpected number of servers in ovn%s db status in pod %s: stdout = %q, stderr = %q", db, pod.Name, lastStdout, lastStderr)
			if len(dbServers[db]) == 0 {
				dbServers[db] = maps.Clone(status.Servers)
			} else {
				framework.ExpectEqual(status.Servers, dbServers[db], "inconsistent servers in ovn%s db status in pod %s: stdout = %q, stderr = %q", db, pod.Name, lastStdout, lastStderr)
			}
		}
	}
	framework.Logf("ovn db servers from cluster status:\n%s", format.Object(dbServers, 2))

	dbSids := make(map[string]set.Set[string], len(dbServers))
	for db, servers := range dbServers {
		dbSids[db] = set.New(slices.Collect(maps.Keys(servers))...)
	}
	framework.Logf("ovn db server ids from cluster status:\n%s", format.Object(dbSids, 2))
	return dbSids
}

func TestE2E(t *testing.T) {
	k8sframework.AfterReadingAllFlags(&k8sframework.TestContext)
	e2e.RunE2ETests(t)
}

func getDbSids(f *framework.Framework, deploy *appsv1.Deployment) map[string]set.Set[string] {
	ginkgo.GinkgoHelper()

	ginkgo.By("Getting pods of deployment " + deploy.Name)
	deployClient := f.DeploymentClientNS(deploy.Namespace)
	pods, err := deployClient.GetAllPods(deploy)
	framework.ExpectNoError(err)
	framework.ExpectHaveLen(pods.Items, int(*deploy.Spec.Replicas))

	dbSids := make(map[string]set.Set[string])
	for _, db := range [...]string{"nb", "sb"} {
		dbSids[db] = set.New[string]()
		cmd := fmt.Sprintf(`ovsdb-tool db-sid %q`, dbFilePath(db))
		for pod := range slices.Values(pods.Items) {
			ginkgo.By("Getting ovn" + db + " db server id from pod " + pod.Name)
			stdout, stderr, err := framework.ExecShellInPod(context.Background(), f, pod.Namespace, pod.Name, cmd)
			framework.ExpectNoError(err, fmt.Sprintf("failed to get ovn%s db server id from pod %s: stdout = %q, stderr = %q", db, pod.Name, stdout, stderr))
			dbSids[db].Insert(strings.TrimSpace(stdout)[:4])
		}
		framework.ExpectHaveLen(dbSids[db], int(*deploy.Spec.Replicas), "unexpected number of ovn%s db server ids from pods of deployment %s", db, deploy.Name)
	}
	framework.Logf("ovn db server ids from db files:\n%s", format.Object(dbSids, 2))

	return dbSids
}

// corruptAndRecover damages the database file of one ovn-central pod. The file
// has to be replaced when rebuilt is true, and has to stay otherwise.
func corruptAndRecover(f *framework.Framework, deploy *appsv1.Deployment, dbFile, dbFileHost, corruptCmd string, rebuilt bool, kindNodes map[string]*kind.Node) {
	ginkgo.GinkgoHelper()

	replicas := *deploy.Spec.Replicas

	ginkgo.By("Getting ovn-central pods")
	deployClient := f.DeploymentClientNS(deploy.Namespace)
	pods, err := deployClient.GetAllPods(deploy)
	framework.ExpectNoError(err)
	framework.ExpectHaveLen(pods.Items, int(replicas))

	checkCmd := "ovsdb-tool check-cluster " + dbFile
	for _, pod := range pods.Items {
		ginkgo.By("Waiting for db file " + dbFile + " on node " + pod.Spec.NodeName + " to be healthy before corruption")
		framework.WaitUntil(time.Second, 30*time.Second, func(_ context.Context) (bool, error) {
			_, _, err := framework.ExecShellInPod(context.Background(), f, pod.Namespace, pod.Name, checkCmd)
			return err == nil, nil
		}, fmt.Sprintf("db file %s on node %s to be healthy before corruption", dbFile, pod.Spec.NodeName))
	}

	nodes := set.New[string]()
	for _, pod := range pods.Items {
		nodes.Insert(pod.Spec.NodeName)
	}

	ginkgo.By("Scaling down deployment ovn-central to " + strconv.Itoa(int(replicas-1)))
	deployClient.SetScale(deploy.Name, replicas-1)

	ginkgo.By("Waiting for an ovn-central pod to be deleted")
	framework.WaitUntil(time.Second, 30*time.Second, func(_ context.Context) (bool, error) {
		pods, err := deployClient.GetAllPods(deploy)
		if err != nil {
			return false, err
		}
		return len(pods.Items) == int(replicas-1), nil
	}, "")

	ginkgo.By("Waiting for deployment ovn-central to be ready")
	deployClient.RolloutStatus(deploy.Name)

	ginkgo.By("Getting ovn-central pods after scale down")
	pods, err = deployClient.GetAllPods(deploy)
	framework.ExpectNoError(err)
	framework.ExpectHaveLen(pods.Items, int(replicas-1))

	newNodes := set.New[string]()
	for _, pod := range pods.Items {
		newNodes.Insert(pod.Spec.NodeName)
	}

	ginkgo.By("Getting the node where ovn-central pod is removed")
	diffNodes := nodes.Difference(newNodes)
	framework.ExpectHaveLen(diffNodes, 1)
	nodeName := diffNodes.UnsortedList()[0]
	framework.Logf("node with ovn-central pod removed: %s", nodeName)

	ginkgo.By("Getting file info of db file " + dbFileHost + " on node " + nodeName + " before corruption")
	birth, sum := getFileInfo(kindNodes[nodeName], dbFileHost)
	framework.Logf("file info of db file %s on node %s before corruption: birth time = %s, checksum = %s",
		dbFileHost, nodeName, birth, sum)

	ginkgo.By("Corrupting db file " + dbFileHost + " on node " + nodeName)
	framework.ExpectHaveKey(kindNodes, nodeName, "getting kind node by name")
	node := kindNodes[nodeName]
	stdout, stderr, err := node.Exec("bash", "-exc", corruptCmd)
	framework.ExpectNoError(err, fmt.Sprintf("failed to corrupt db file %q: stdout = %q, stderr = %q", dbFileHost, stdout, stderr))

	ginkgo.By("Getting checksum of db file " + dbFileHost + " on node " + nodeName + " after corruption")
	_, newSum := getFileInfo(node, dbFileHost)
	framework.Logf("checksum of db file %s on node %s after corruption: %s", dbFileHost, nodeName, newSum)
	framework.ExpectNotEqual(newSum, sum, "db file %q on node %s should change by the corruption", dbFileHost, nodeName)

	ginkgo.By("Scaling up deployment ovn-central to " + strconv.Itoa(int(replicas)))
	deployClient.SetScale(deploy.Name, replicas)

	ginkgo.By("Waiting for deployment ovn-central to be ready")
	deployClient.RolloutStatus(deploy.Name)

	ginkgo.By("Getting ovn-central pods after scale up")
	pods, err = deployClient.GetAllPods(deploy)
	framework.ExpectNoError(err)
	framework.ExpectHaveLen(pods.Items, int(replicas))

	ginkgo.By("Checking db files on all ovn-central pods are healthy after corruption recovery")
	newNodes.Clear()
	for pod := range slices.Values(pods.Items) {
		newNodes.Insert(pod.Spec.NodeName)
		ginkgo.By("Waiting for db file " + dbFile + " on node " + pod.Spec.NodeName + " to be healthy")
		framework.WaitUntil(time.Second, 30*time.Second, func(_ context.Context) (bool, error) {
			_, _, err := framework.ExecShellInPod(context.Background(), f, pod.Namespace, pod.Name, checkCmd)
			return err == nil, nil
		}, fmt.Sprintf("db file %s on node %s to be healthy", dbFile, pod.Spec.NodeName))
	}
	framework.ExpectEqual(newNodes, nodes, "the set of nodes hosting ovn-central pods should be the same as before")

	ginkgo.By("Getting birth time of db file " + dbFileHost + " on node " + nodeName + " after corruption recovery")
	newBirth, _ := getFileInfo(node, dbFileHost)
	framework.Logf("birth time of db file %s on node %s after corruption recovery: %s", dbFileHost, nodeName, newBirth)
	if rebuilt {
		framework.ExpectNotEqual(newBirth, birth, "db file %q on node %s should be rebuilt after %q", dbFileHost, nodeName, corruptCmd)
	} else {
		framework.ExpectEqual(newBirth, birth, "db file %q on node %s should be kept after %q", dbFileHost, nodeName, corruptCmd)
	}
}

const fabricControllerName = "fabric-controller"

func leaseHolder(f *framework.Framework) string {
	ginkgo.GinkgoHelper()

	lease, err := f.ClientSet.CoordinationV1().Leases(framework.FabricNamespace).Get(context.Background(), fabricControllerName, metav1.GetOptions{})
	framework.ExpectNoError(err, "getting lease "+fabricControllerName)
	if lease.Spec.HolderIdentity == nil {
		return ""
	}
	return *lease.Spec.HolderIdentity
}

// leaderPod returns the fabric-controller pod whose process holds the Lease.
// A holder identity is the pod name, an underscore and a per-process suffix.
func leaderPod(pods []corev1.Pod, holder string) *corev1.Pod {
	for i := range pods {
		if strings.HasPrefix(holder, pods[i].Name+"_") {
			return &pods[i]
		}
	}
	return nil
}

func controllerContainerStatus(pod *corev1.Pod) *corev1.ContainerStatus {
	for i := range pod.Status.ContainerStatuses {
		if pod.Status.ContainerStatuses[i].Name == fabricControllerName {
			return &pod.Status.ContainerStatuses[i]
		}
	}
	return nil
}

// expectNoDuplicateAddresses fails when two IP objects hold the same address
// in one subnet.
func expectNoDuplicateAddresses(f *framework.Framework) {
	ginkgo.GinkgoHelper()

	ips, err := f.FabricClientSet.FabricV1().IPs().List(context.Background(), metav1.ListOptions{})
	framework.ExpectNoError(err, "listing IPs")
	holders := make(map[string]string, len(ips.Items))
	for _, ip := range ips.Items {
		if ip.DeletionTimestamp != nil {
			continue
		}
		for _, address := range []string{ip.Spec.V4IPAddress, ip.Spec.V6IPAddress} {
			if address == "" {
				continue
			}
			key := ip.Spec.Subnet + "/" + address
			if other, ok := holders[key]; ok {
				framework.Failf("address %s of subnet %s is held by IP %s and IP %s", address, ip.Spec.Subnet, other, ip.Name)
			}
			holders[key] = ip.Name
		}
	}
}

var _ = framework.SerialDescribe("[group:ha]", func() {
	f := framework.NewDefaultFramework("ha")
	f.SkipNamespaceCreation = true
	kindNodes := make(map[string]*kind.Node)
	var clusterName string
	var skip bool

	ginkgo.BeforeEach(func() {
		if skip {
			ginkgo.Skip("OVN database HA spec only runs on kind clusters")
		}

		if clusterName == "" {
			ginkgo.By("Getting k8s nodes")
			k8sNodes, err := e2enode.GetReadySchedulableNodes(context.Background(), f.ClientSet)
			framework.ExpectNoError(err)

			cluster, ok := kind.IsKindProvided(k8sNodes.Items[0].Spec.ProviderID)
			if !ok {
				skip = true
				ginkgo.Skip("OVN database HA spec only runs on kind clusters")
			}
			clusterName = cluster

			ginkgo.By("Getting kind nodes")
			nodes, err := kind.ListNodes(clusterName, "")
			framework.ExpectNoError(err, "getting nodes in kind cluster")
			framework.ExpectNotEmpty(nodes)
			for node := range slices.Values(nodes) {
				kindNodes[node.Name()] = new(node)
			}
		}
	})

	framework.DisruptiveIt("ovn db should recover automatically from db file corruption", func() {
		f.SkipVersionPriorTo(1, 11, "This feature was introduced in v1.11")

		ginkgo.By("Getting deployment ovn-central")
		deployClient := f.DeploymentClientNS(framework.FabricNamespace)
		deploy := deployClient.Get("ovn-central")
		replicas := *deploy.Spec.Replicas
		framework.ExpectNotZero(replicas)
		ginkgo.DeferCleanup(func() {
			ginkgo.By("Restoring deployment ovn-central replicas to " + strconv.Itoa(int(replicas)))
			deployClient.SetScale(deploy.Name, replicas)
		})

		ginkgo.By("Waiting for deployment ovn-central to be ready")
		deployClient.RolloutStatus(deploy.Name)

		ginkgo.By("Getting ovn db server ids from db files")
		dbSids := getDbSids(f, deploy)

		ginkgo.By("Getting ovn db server ids from cluster status")
		clusterDbSids := getDbSidsFromClusterStatus(f, deploy)

		ginkgo.By("Comparing ovn db server ids from db files and from cluster status")
		if !maps.EqualFunc(dbSids, clusterDbSids, func(a, b set.Set[string]) bool {
			return a.Equal(b)
		}) {
			framework.Failf("ovn db server ids from cluster status do not match those from db files:\nfrom db files:\n%s\nfrom cluster status:\n%s",
				format.Object(dbSids, 2), format.Object(clusterDbSids, 2))
		}

		for _, db := range [...]string{"nb", "sb"} {
			dbFile := dbFilePath(db)
			dbFileHost := dbFileHostPath(db)
			// The value says whether the damage needs a rebuild. ovsdb-server
			// recovers a last write that was cut off by itself.
			testcases := map[string]bool{
				fmt.Sprintf(`truncate --no-create --size=+$((5+$RANDOM%%5)) "%s"`, dbFileHost): false,
				fmt.Sprintf(`truncate --no-create --size=-$((5+$RANDOM%%5)) "%s"`, dbFileHost): false,

				fmt.Sprintf(`echo damaged >> "%s"`, dbFileHost): true,
				fmt.Sprintf(`printf damaged | dd of="%[1]s" bs=1 seek=$(($(stat --format %%s "%[1]s") / 2)) conv=notrunc`, dbFileHost): true,
				fmt.Sprintf(`: > "%s"`, dbFileHost):   true,
				fmt.Sprintf(`rm -f "%s"`, dbFileHost): true,
			}
			for cmd, rebuilt := range testcases {
				corruptAndRecover(f, deploy, dbFile, dbFileHost, cmd, rebuilt, kindNodes)
			}
		}

		ginkgo.By("Checking whether server ids are preserved after corruption recovery")
		newDbSids := getDbSids(f, deploy)
		if !maps.EqualFunc(dbSids, newDbSids, func(a, b set.Set[string]) bool {
			return a.Equal(b)
		}) {
			framework.Failf("ovn db server ids changed after corruption recovery:\nbefore:\n%s\nafter:\n%s",
				format.Object(dbSids, 2), format.Object(newDbSids, 2))
		}

		ginkgo.By("Getting ovn db server ids from cluster status")
		clusterDbSids = getDbSidsFromClusterStatus(f, deploy)

		ginkgo.By("Checking whether server ids from cluster status match those from db files after corruption recovery")
		if !maps.EqualFunc(dbSids, clusterDbSids, func(a, b set.Set[string]) bool {
			return a.Equal(b)
		}) {
			framework.Failf("ovn db server ids from cluster status do not match those from db files:\nfrom db files:\n%s\nfrom cluster status:\n%s",
				format.Object(dbSids, 2), format.Object(clusterDbSids, 2))
		}
	})

	framework.DisruptiveIt("ovn db should recover automatically when the db is missing and the raft header is invalid", func() {
		f.SkipVersionPriorTo(1, 15, "This feature was introduced in v1.15")

		ginkgo.By("Getting deployment ovn-central")
		deployClient := f.DeploymentClientNS(framework.FabricNamespace)
		deploy := deployClient.Get("ovn-central")
		replicas := *deploy.Spec.Replicas
		framework.ExpectNotZero(replicas)
		ginkgo.DeferCleanup(func() {
			ginkgo.By("Restoring deployment ovn-central replicas to " + strconv.Itoa(int(replicas)))
			deployClient.SetScale(deploy.Name, replicas)
		})

		ginkgo.By("Waiting for deployment ovn-central to be ready")
		deployClient.RolloutStatus(deploy.Name)

		const zeroClusterID = "00000000-0000-0000-0000-000000000000"
		dbFile := dbFilePath("nb")
		dbFileHost := dbFileHostPath("nb")
		hdrFileHost := raftHeaderFileHostPath("nb")
		poisonCmd := fmt.Sprintf(`
for i in $(seq 1 30); do
    [ -s %[1]q ] && break
    sleep 1
done
test -s %[1]q
sed -i -E 's/"cluster_id": "[^"]+"/"cluster_id": "%[2]s"/' %[1]q
grep -q '"cluster_id": "%[2]s"' %[1]q
rm -f %[3]q
`, hdrFileHost, zeroClusterID, dbFileHost)

		corruptAndRecover(f, deploy, dbFile, dbFileHost, poisonCmd, true, kindNodes)

		ginkgo.By("Checking every ovn-central pod sees a converged three-member OVN DB cluster")
		clusterDbSids := getDbSidsFromClusterStatus(f, deploy)
		framework.ExpectHaveLen(clusterDbSids["nb"], int(replicas), "unexpected number of ovnnb db servers after invalid raft header recovery")
	})
	framework.DisruptiveIt("fabric-controller restarted in its pod should not take the lease as its own", func() {
		ginkgo.By("Getting deployment " + fabricControllerName)
		deployClient := f.DeploymentClientNS(framework.FabricNamespace)
		deploy := deployClient.RolloutStatus(fabricControllerName)

		ginkgo.By("Getting the holder of lease " + fabricControllerName)
		pods, err := deployClient.GetPods(deploy)
		framework.ExpectNoError(err)
		var holder string
		var leader *corev1.Pod
		framework.WaitUntil(2*time.Second, time.Minute, func(_ context.Context) (bool, error) {
			holder = leaseHolder(f)
			leader = leaderPod(pods.Items, holder)
			return leader != nil, nil
		}, "a fabric-controller process holds lease "+fabricControllerName)
		framework.Logf("lease %s is held by %s in pod %s", fabricControllerName, holder, leader.Name)
		framework.ExpectNotEqual(holder, leader.Name, "the lease identity must be unique per process, not the pod name")

		status := controllerContainerStatus(leader)
		framework.ExpectNotNil(status, "container status of %s", leader.Name)
		restarts := status.RestartCount
		_, containerID, _ := strings.Cut(status.ContainerID, "://")
		node := kindNodes[leader.Spec.NodeName]
		framework.ExpectNotNil(node, "kind node %s", leader.Spec.NodeName)

		ginkgo.By("Killing container " + fabricControllerName + " of pod " + leader.Name + " so that the kubelet restarts it in the same pod")
		stdout, stderr, err := node.Exec("crictl", "stop", "--timeout", "0", containerID)
		framework.ExpectNoError(err, "stopping container %s: stdout = %q, stderr = %q", containerID, stdout, stderr)

		ginkgo.By("Waiting for the container to restart")
		framework.WaitUntil(2*time.Second, 2*time.Minute, func(ctx context.Context) (bool, error) {
			pod, err := f.ClientSet.CoreV1().Pods(leader.Namespace).Get(ctx, leader.Name, metav1.GetOptions{})
			if err != nil {
				return false, err
			}
			status := controllerContainerStatus(pod)
			return status != nil && status.RestartCount > restarts && status.Ready, nil
		}, "container "+fabricControllerName+" of pod "+leader.Name+" restarted and ready")

		ginkgo.By("Waiting for a new process to hold the lease")
		framework.WaitUntil(2*time.Second, 2*time.Minute, func(_ context.Context) (bool, error) {
			newHolder := leaseHolder(f)
			return newHolder != "" && newHolder != holder && leaderPod(pods.Items, newHolder) != nil, nil
		}, "lease "+fabricControllerName+" held by a new fabric-controller process")
		framework.Logf("lease %s is now held by %s", fabricControllerName, leaseHolder(f))

		ginkgo.By("Checking that no two IP objects hold the same address")
		expectNoDuplicateAddresses(f)
	})
})
