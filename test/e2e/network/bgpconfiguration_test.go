package network

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8sframework "k8s.io/kubernetes/test/e2e/framework"
	e2enode "k8s.io/kubernetes/test/e2e/framework/node"
	"sigs.k8s.io/controller-runtime/pkg/client"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/util"
	"github.com/cloudyfolks-io/fabric/test/e2e/framework"
	"github.com/cloudyfolks-io/fabric/test/e2e/framework/docker"
	"github.com/cloudyfolks-io/fabric/test/e2e/framework/kind"
)

const (
	bgpFRRImage = "quay.io/frrouting/frr:10.7.0"
	bgpNodeASN  = 65000
	bgpPeerASN  = 65001
)

// The peer is an FRR container on the network of the kind nodes.
var _ = framework.SerialDescribe("[group:network] BGPConfiguration", func() {
	f := framework.NewDefaultFramework("bgpconfiguration")

	ginkgo.It("should bring a session up once the Secret holds the password of the peer", func(ctx context.Context) {
		_, err := f.ClientSet.AppsV1().DaemonSets(framework.FabricNamespace).Get(ctx, "fabric-frr", metav1.GetOptions{})
		if k8serrors.IsNotFound(err) {
			ginkgo.Skip("Fabric is installed without frr.enabled")
		}
		framework.ExpectNoError(err)

		node, nodeIP := bgpGatewayNode(ctx, f)
		name := "bgp-" + framework.RandomSuffix()
		const password = "right-password"
		peer, peerIP := bgpStartPeer(name, nodeIP, password)

		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: framework.FabricNamespace},
			StringData: map[string]string{"password": "wrong-password"},
		}
		secrets := f.ClientSet.CoreV1().Secrets(framework.FabricNamespace)
		secret, err = secrets.Create(ctx, secret, metav1.CreateOptions{})
		framework.ExpectNoError(err)
		ginkgo.DeferCleanup(func(ctx context.Context) {
			framework.ExpectNoError(secrets.Delete(ctx, name, metav1.DeleteOptions{}))
		})

		c := bgpClient()
		conf := &netv1.BGPConfiguration{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: netv1.BGPConfigurationSpec{
				LocalASN:     bgpNodeASN,
				Peers:        []netv1.BGPPeer{{Address: peerIP, ASN: bgpPeerASN}},
				PasswordRef:  &netv1.SecretKeyRef{Namespace: framework.FabricNamespace, Name: name},
				NodeSelector: map[string]string{util.ExGatewayLabel: "true"},
				ConnectTime:  &metav1.Duration{Duration: 5 * time.Second},
			},
		}
		framework.ExpectNoError(c.Create(ctx, conf))
		ginkgo.DeferCleanup(func(ctx context.Context) {
			framework.ExpectNoError(c.Delete(ctx, conf))
			gomega.Eventually(ctx, func(ctx context.Context) bool {
				return k8serrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(conf), conf))
			}).WithTimeout(time.Minute).Should(gomega.BeTrue())
		})

		ginkgo.By("Waiting for the speaker of " + node + " to apply the configuration")
		gomega.Eventually(ctx, func(ctx context.Context) error {
			if err := c.Get(ctx, client.ObjectKeyFromObject(conf), conf); err != nil {
				return err
			}
			if !meta.IsStatusConditionTrue(conf.Status.Conditions, netv1.ConditionReady) {
				return fmt.Errorf("not ready: %+v", conf.Status)
			}
			return nil
		}).WithTimeout(3 * time.Minute).WithPolling(2 * time.Second).Should(gomega.Succeed())
		gomega.Consistently(func() (string, error) {
			return bgpSessionState(peer, nodeIP)
		}).WithTimeout(20*time.Second).WithPolling(2*time.Second).ShouldNot(gomega.Equal("Established"), "the passwords differ")

		ginkgo.By("Writing the password of the peer into the Secret")
		secret.StringData = map[string]string{"password": password}
		_, err = secrets.Update(ctx, secret, metav1.UpdateOptions{})
		framework.ExpectNoError(err)
		gomega.Eventually(func() (string, error) {
			return bgpSessionState(peer, nodeIP)
		}).WithTimeout(3 * time.Minute).WithPolling(2 * time.Second).Should(gomega.Equal("Established"))
	})
})

func bgpClient() client.Client {
	scheme := runtime.NewScheme()
	framework.ExpectNoError(netv1.AddToScheme(scheme))
	config, err := k8sframework.LoadConfig()
	framework.ExpectNoError(err)
	c, err := client.New(config, client.Options{Scheme: scheme})
	framework.ExpectNoError(err)
	return c
}

// bgpGatewayNode makes one node an external gateway, so that the FRR agent runs there.
func bgpGatewayNode(ctx context.Context, f *framework.Framework) (string, string) {
	ginkgo.GinkgoHelper()
	nodes, err := e2enode.GetReadySchedulableNodes(ctx, f.ClientSet)
	framework.ExpectNoError(err)
	node := nodes.Items[0]
	if node.Labels[util.ExGatewayLabel] != "true" {
		e2enode.AddOrUpdateLabelOnNode(f.ClientSet, node.Name, util.ExGatewayLabel, "true")
		ginkgo.DeferCleanup(func() {
			e2enode.RemoveLabelOffNode(f.ClientSet, node.Name, util.ExGatewayLabel)
		})
	}
	ip, _ := util.GetNodeInternalIP(node)
	framework.ExpectNotEmpty(ip)
	return node.Name, ip
}

// bgpStartPeer runs an FRR that expects a session with the password from nodeIP.
func bgpStartPeer(name, nodeIP, password string) (string, string) {
	ginkgo.GinkgoHelper()
	network := cmp.Or(os.Getenv("KIND_EXPERIMENTAL_DOCKER_NETWORK"), kind.NetworkName)
	peer, err := docker.ContainerCreate(name, bgpFRRImage, network, []string{"sleep", "infinity"})
	framework.ExpectNoError(err)
	ginkgo.DeferCleanup(func() {
		framework.ExpectNoError(docker.ContainerRemove(peer.ID))
	})
	conf := fmt.Sprintf(`frr defaults traditional
router bgp %d
 no bgp ebgp-requires-policy
 neighbor %s remote-as %d
 neighbor %s password %s
 neighbor %s timers connect 5
`, bgpPeerASN, nodeIP, bgpNodeASN, nodeIP, password, nodeIP)
	_, _, err = docker.Exec(peer.ID, nil, "sh", "-c", fmt.Sprintf(
		"sed -i -e 's/^bgpd=no/bgpd=yes/' /etc/frr/daemons && touch /etc/frr/vtysh.conf && echo %s | base64 -d > /etc/frr/frr.conf && (nohup /usr/lib/frr/docker-start >/dev/null 2>&1 &)",
		base64.StdEncoding.EncodeToString([]byte(conf)),
	))
	framework.ExpectNoError(err)
	return peer.ID, peer.NetworkSettings.Networks[network].IPAddress.String()
}

// bgpSessionState is the state of the session with neighbor as the peer sees it.
func bgpSessionState(peer, neighbor string) (string, error) {
	out, _, err := docker.Exec(peer, nil, "vtysh", "-c", "show bgp neighbors "+neighbor+" json")
	if err != nil {
		return "", err
	}
	neighbors := map[string]struct {
		State string `json:"bgpState"`
	}{}
	if err := json.Unmarshal(out, &neighbors); err != nil {
		return "", fmt.Errorf("parse %s: %w", out, err)
	}
	return neighbors[neighbor].State, nil
}
