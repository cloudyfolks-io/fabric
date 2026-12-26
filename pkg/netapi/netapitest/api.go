// Package netapitest is the test harness of pkg/netapi: a test API server with the
// CRDs, an OVN northbound database in memory, fakes and valid objects.
//
// A package that needs the API server has this in one test file:
//
//	func TestMain(m *testing.M) { netapitest.Main(m) }
//
// The tests of a package share one control plane, so each takes a namespace of its own
// and cluster objects need names of their own.
package netapitest

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/cloudyfolks-io/fabric/pkg/netapi"
)

const timeout = 10 * time.Second

// API is the test API server of the package.
type API struct {
	Client client.Client
	Config *rest.Config
	Scheme *k8sruntime.Scheme
}

var shared struct {
	once sync.Once
	main bool
	env  *envtest.Environment
	api  *API
	err  error
}

// Main runs the tests of a package and stops the control plane that they started.
func Main(m *testing.M) {
	ctrl.SetLogger(klog.NewKlogr())
	shared.main = true
	code := m.Run()
	if shared.env != nil {
		if err := shared.env.Stop(); err != nil {
			fmt.Fprintln(os.Stderr, "stop the test API server:", err)
			code = 1
		}
	}
	os.Exit(code)
}

// Start returns the test API server with the CRDs of Fabric, of the Gateway API and of
// Multus. It skips the test without KUBEBUILDER_ASSETS, which make ut sets.
func Start(t testing.TB) *API {
	t.Helper()
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS is not set, make ut sets it")
	}
	require.True(t, shared.main, "add func TestMain(m *testing.M) { netapitest.Main(m) } to the package")
	shared.once.Do(func() { shared.api, shared.env, shared.err = start() })
	require.NoError(t, shared.err, "start the test API server")
	return shared.api
}

func start() (*API, *envtest.Environment, error) {
	_, file, _, _ := runtime.Caller(0)
	root := filepath.Join(filepath.Dir(file), "..", "..", "..")
	// The Gateway API CRDs come with the module, so they have the version of the types.
	list := exec.Command("go", "list", "-m", "-f", "{{.Dir}}", "sigs.k8s.io/gateway-api")
	list.Dir = root
	gatewayAPI, err := list.Output()
	if err != nil {
		return nil, nil, fmt.Errorf("find the module sigs.k8s.io/gateway-api: %w", err)
	}
	scheme, err := netapi.NewScheme()
	if err != nil {
		return nil, nil, err
	}
	env := &envtest.Environment{
		CRDDirectoryPaths: []string{
			filepath.Join(root, "charts/fabric/charts/fabric-crds/templates/crds.yaml"),
			filepath.Join(root, "test/crds"),
			filepath.Join(strings.TrimSpace(string(gatewayAPI)), "config/crd/standard"),
		},
		ErrorIfCRDPathMissing: true,
	}
	cfg, err := env.Start()
	if err != nil {
		return nil, nil, err
	}
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		return nil, env, err
	}
	return &API{Client: c, Config: cfg, Scheme: scheme}, env, nil
}

// Namespace creates a namespace for one test and returns its name.
func (a *API) Namespace(t testing.TB) string {
	t.Helper()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "t-"}}
	require.NoError(t, a.Client.Create(context.Background(), ns))
	return ns.Name
}

// Create creates the objects.
func (a *API) Create(t testing.TB, objs ...client.Object) {
	t.Helper()
	for _, obj := range objs {
		require.NoError(t, a.Client.Create(context.Background(), obj))
	}
}

// Eventually reads obj again until done says yes.
func (a *API) Eventually(t testing.TB, obj client.Object, done func() bool) {
	t.Helper()
	require.Eventually(t, func() bool {
		return a.Client.Get(context.Background(), client.ObjectKeyFromObject(obj), obj) == nil && done()
	}, timeout, 50*time.Millisecond, "%T %s did not get there: %+v", obj, obj.GetName(), obj)
}

// Run starts a manager with the controllers that setup adds, until the test ends. The
// controllers see the objects of every test of the package. Controller names are not
// checked here, but fabric-controller refuses two of one name, and a controller is
// named after its kind unless Named says otherwise.
func (a *API) Run(t testing.TB, d *netapi.Deps, setup ...func(manager.Manager, *netapi.Deps) error) {
	t.Helper()
	skip := true
	mgr, err := ctrl.NewManager(a.Config, ctrl.Options{
		Scheme:     a.Scheme,
		Metrics:    metricsserver.Options{BindAddress: "0"},
		Controller: config.Controller{SkipNameValidation: &skip},
	})
	require.NoError(t, err)
	for _, add := range setup {
		require.NoError(t, add(mgr, d))
	}
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan error, 1)
	go func() { stopped <- mgr.Start(ctx) }()
	t.Cleanup(func() {
		cancel()
		require.NoError(t, <-stopped)
	})
}
