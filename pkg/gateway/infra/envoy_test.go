package infra_test

// TestEnvoyRunsWithTheBootstrap runs the Envoy of the chart in Docker on the network of the
// host, with an ADS server of the test. It needs helm, curl and ENVOY_IMAGE:
//
//	ENVOY_IMAGE=docker.io/envoyproxy/envoy:distroless-v1.39.6 go test ./pkg/gateway/infra/

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	listenerv3 "github.com/envoyproxy/go-control-plane/envoy/config/listener/v3"
	routev3 "github.com/envoyproxy/go-control-plane/envoy/config/route/v3"
	routerv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/http/router/v3"
	hcmv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/network/http_connection_manager/v3"
	discoveryv3 "github.com/envoyproxy/go-control-plane/envoy/service/discovery/v3"
	"github.com/envoyproxy/go-control-plane/pkg/cache/types"
	cachev3 "github.com/envoyproxy/go-control-plane/pkg/cache/v3"
	resourcev3 "github.com/envoyproxy/go-control-plane/pkg/resource/v3"
	serverv3 "github.com/envoyproxy/go-control-plane/pkg/server/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/protobuf/types/known/anypb"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/yaml"
)

// render returns what helm makes of one template of the chart with the gateway on.
func render(t *testing.T, template string, out any, set ...string) {
	t.Helper()
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm is not installed")
	}
	args := []string{"template", "fabric", "../../../charts/fabric", "--namespace", "kube-system", "--set", "gateway.enabled=true", "-s", "templates/gateway/" + template}
	for _, s := range set {
		args = append(args, "--set", s)
	}
	manifest, err := exec.Command("helm", args...).Output()
	require.NoError(t, err, "helm %v", args)
	require.NoError(t, yaml.NewYAMLOrJSONDecoder(bytes.NewReader(manifest), 4096).Decode(out))
}

func TestMakefileNamesTheEnvoyOfTheChart(t *testing.T) {
	ds := &appsv1.DaemonSet{}
	render(t, "daemonset.yaml", ds)
	makefile, err := os.ReadFile("../../../Makefile")
	require.NoError(t, err)
	named := regexp.MustCompile(`(?m)^ENVOY_IMAGE = (\S+)$`).FindSubmatch(makefile)
	require.NotNil(t, named)
	assert.Equal(t, string(named[1]), ds.Spec.Template.Spec.Containers[0].Image)
}

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

type authority struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
}

// issue returns the PEM of a certificate of the authority, or of the authority itself.
func (a *authority) issue(t *testing.T, name string, usage x509.ExtKeyUsage, dns ...string) (certPEM, keyPEM []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: name},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		ExtKeyUsage:  []x509.ExtKeyUsage{usage},
		DNSNames:     dns,
	}
	parent, signer := a.cert, a.key
	if parent == nil {
		template.IsCA, template.BasicConstraintsValid, template.KeyUsage, template.ExtKeyUsage = true, true, x509.KeyUsageCertSign, nil
		parent, signer = template, key
	}
	der, err := x509.CreateCertificate(rand.Reader, template, parent, &key.PublicKey, signer)
	require.NoError(t, err)
	if a.cert == nil {
		a.cert, err = x509.ParseCertificate(der)
		require.NoError(t, err)
		a.key = key
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	require.NoError(t, err)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
}

// snapshot is one listener that answers 204.
func snapshot(t *testing.T, port int) *cachev3.Snapshot {
	t.Helper()
	router, err := anypb.New(&routerv3.Router{})
	require.NoError(t, err)
	manager, err := anypb.New(&hcmv3.HttpConnectionManager{
		StatPrefix: "test",
		RouteSpecifier: &hcmv3.HttpConnectionManager_RouteConfig{RouteConfig: &routev3.RouteConfiguration{
			VirtualHosts: []*routev3.VirtualHost{{Name: "any", Domains: []string{"*"}, Routes: []*routev3.Route{{
				Match:  &routev3.RouteMatch{PathSpecifier: &routev3.RouteMatch_Prefix{Prefix: "/"}},
				Action: &routev3.Route_DirectResponse{DirectResponse: &routev3.DirectResponseAction{Status: http.StatusNoContent}},
			}}}},
		}},
		HttpFilters: []*hcmv3.HttpFilter{{Name: "envoy.filters.http.router", ConfigType: &hcmv3.HttpFilter_TypedConfig{TypedConfig: router}}},
	})
	require.NoError(t, err)
	s, err := cachev3.NewSnapshot("1", map[resourcev3.Type][]types.Resource{resourcev3.ClusterType: {}, resourcev3.ListenerType: {&listenerv3.Listener{
		Name: "test",
		Address: &corev3.Address{Address: &corev3.Address_SocketAddress{SocketAddress: &corev3.SocketAddress{
			Address: "127.0.0.1", PortSpecifier: &corev3.SocketAddress_PortValue{PortValue: uint32(port)},
		}}},
		FilterChains: []*listenerv3.FilterChain{{Filters: []*listenerv3.Filter{{
			Name: "envoy.filters.network.http_connection_manager", ConfigType: &listenerv3.Filter_TypedConfig{TypedConfig: manager},
		}}}},
	}}})
	require.NoError(t, err)
	return s
}

func status(url string) int {
	client := http.Client{Timeout: time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	response, err := client.Get(url)
	if err != nil {
		return 0
	}
	defer response.Body.Close()
	_, _ = io.Copy(io.Discard, response.Body)
	return response.StatusCode
}

const connectionLimit = 4

func TestEnvoyRunsWithTheBootstrap(t *testing.T) {
	image := os.Getenv("ENVOY_IMAGE")
	if image == "" {
		t.Skip("ENVOY_IMAGE is not set")
	}
	xdsPort, readyPort, servePort := freePort(t), freePort(t), freePort(t)
	config := &corev1.ConfigMap{}
	render(t, "bootstrap.yaml", config, "gateway.xdsPort="+strconv.Itoa(xdsPort))
	ds := &appsv1.DaemonSet{}
	render(t, "daemonset.yaml", ds)

	ca := &authority{}
	caPEM, _ := ca.issue(t, "ca", x509.ExtKeyUsageAny)
	serverCert, serverKey := ca.issue(t, "controller", x509.ExtKeyUsageServerAuth, "fabric-gateway-xds.fabric-gateway.svc")
	clientCert, clientKey := ca.issue(t, "envoy", x509.ExtKeyUsageClientAuth)

	// The directories are the volumes of the DaemonSet.
	dirs := map[string]string{"bootstrap": t.TempDir(), "tls": t.TempDir(), "admin": t.TempDir()}
	for _, dir := range dirs {
		require.NoError(t, os.Chmod(dir, 0o777))
	}
	write := func(volume, name string, content []byte) {
		require.NoError(t, os.WriteFile(filepath.Join(dirs[volume], name), content, 0o644))
	}
	for name, content := range config.Data {
		// The test has no cluster DNS.
		content = strings.ReplaceAll(content, "address: fabric-gateway-xds.fabric-gateway.svc.cluster.local,", "address: 127.0.0.1,")
		// A limit that the test can reach.
		content = strings.ReplaceAll(content, "max_active_downstream_connections: 50000", "max_active_downstream_connections: "+strconv.Itoa(connectionLimit))
		write("bootstrap", name, []byte(content))
	}
	write("tls", "tls.crt", clientCert)
	write("tls", "tls.key", clientKey)
	write("tls", "ca.crt", caPEM)

	certificate, err := tls.X509KeyPair(serverCert, serverKey)
	require.NoError(t, err)
	pool := x509.NewCertPool()
	require.True(t, pool.AppendCertsFromPEM(caPEM))
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	cache := cachev3.NewSnapshotCache(true, cachev3.IDHash{}, nil)
	asked := make(chan string, 100)
	server := grpc.NewServer(grpc.Creds(credentials.NewTLS(&tls.Config{
		Certificates: []tls.Certificate{certificate}, ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: pool, MinVersion: tls.VersionTLS13,
	})))
	discoveryv3.RegisterAggregatedDiscoveryServiceServer(server, serverv3.NewServer(ctx, cache, serverv3.CallbackFuncs{
		StreamRequestFunc: func(_ int64, r *discoveryv3.DiscoveryRequest) error {
			if id := r.GetNode().GetId(); id != "" {
				select {
				case asked <- r.GetNode().GetCluster() + "/" + id:
				default:
				}
			}
			return nil
		},
	}))
	listener, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", xdsPort))
	require.NoError(t, err)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)

	envoy := ds.Spec.Template.Spec.Containers[0]
	name := "infra-envoy-" + strconv.Itoa(xdsPort)
	user := strconv.FormatInt(*ds.Spec.Template.Spec.SecurityContext.RunAsUser, 10)
	run := []string{"run", "--rm", "--name", name, "--network", "host", "--read-only", "--cap-drop", "ALL", "--user", user + ":" + user}
	for _, m := range envoy.VolumeMounts {
		require.Contains(t, dirs, m.Name)
		run = append(run, "-v", dirs[m.Name]+":"+m.MountPath)
	}
	run = append(run, image)
	replace := strings.NewReplacer("$(POD_IP)", "127.0.0.1", "$(POD_NAME)", "envoy-test", "port_value: 19001", "port_value: "+strconv.Itoa(readyPort))
	for _, arg := range envoy.Args {
		run = append(run, replace.Replace(arg))
	}
	log := &bytes.Buffer{}
	cmd := exec.Command("docker", run...)
	cmd.Stdout, cmd.Stderr = log, log
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		_ = exec.Command("docker", "rm", "-f", name).Run()
		_ = cmd.Wait()
		if t.Failed() {
			t.Log(log.String())
		}
	})

	ready := fmt.Sprintf("http://127.0.0.1:%d/ready", readyPort)
	select {
	case node := <-asked:
		assert.Equal(t, "fabric-envoy/envoy-test", node)
	case <-time.After(time.Minute):
		t.Fatal("Envoy did not reach the ADS server")
	}
	// Without a configuration Envoy is not ready, also after the usual fetch timeout of 15 s.
	require.Never(t, func() bool { return status(ready) == http.StatusOK }, 20*time.Second, time.Second)

	require.NoError(t, cache.SetSnapshot(ctx, "envoy-test", snapshot(t, servePort)))
	require.Eventually(t, func() bool { return status(ready) == http.StatusOK }, 30*time.Second, 200*time.Millisecond)
	assert.Equal(t, http.StatusNoContent, status(fmt.Sprintf("http://127.0.0.1:%d/", servePort)))
	assert.Equal(t, http.StatusNotFound, status(fmt.Sprintf("http://127.0.0.1:%d/quitquitquit", readyPort)))

	// Clients that use up the connections of Envoy leave the probe of the kubelet alone.
	var held []net.Conn
	release := func() {
		for _, c := range held {
			_ = c.Close()
		}
	}
	t.Cleanup(release)
	for range 2 * connectionLimit {
		c, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", servePort))
		require.NoError(t, err)
		held = append(held, c)
	}
	require.Eventually(t, func() bool { return status(fmt.Sprintf("http://127.0.0.1:%d/", servePort)) == 0 }, 10*time.Second, 200*time.Millisecond, "the limit is not reached")
	assert.Equal(t, http.StatusOK, status(ready))
	release()
	require.Eventually(t, func() bool { return status(fmt.Sprintf("http://127.0.0.1:%d/", servePort)) == http.StatusNoContent }, 10*time.Second, 200*time.Millisecond)

	// The preStop script of the drain container, on the socket of this Envoy.
	drain := ds.Spec.Template.Spec.Containers[1].Lifecycle.PreStop.Exec.Command
	script := strings.NewReplacer("/var/run/envoy/", "", "sleep 20", "").Replace(drain[2])
	preStop := exec.Command(drain[0], drain[1], script)
	preStop.Dir = dirs["admin"]
	output, err := preStop.CombinedOutput()
	require.NoError(t, err, string(output))
	require.Eventually(t, func() bool { return status(ready) == http.StatusServiceUnavailable }, 10*time.Second, 200*time.Millisecond, "%s", output)
	// Envoy goes on serving while the load balancer turns away, and asks each client to
	// connect again, more of them the longer the drain lasts.
	require.Eventually(t, func() bool {
		response, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/", servePort))
		if err != nil {
			return false
		}
		defer response.Body.Close()
		return response.StatusCode == http.StatusNoContent && response.Close
	}, 30*time.Second, 100*time.Millisecond, "the listener does not drain")
}
