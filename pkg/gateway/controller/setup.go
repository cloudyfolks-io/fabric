// Package controller runs the gateway: it reads the objects, translates them and serves Envoy.
//
// It belongs to a process of its own, apart from fabric-controller, which is not built yet:
// nothing calls Setup outside the tests. It does nothing until the Gateway API CRDs are
// served and the namespace of Envoy exists, which the chart makes when the gateway is
// enabled.
package controller

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	cachev3 "github.com/envoyproxy/go-control-plane/pkg/cache/v3"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	gwv1 "sigs.k8s.io/gateway-api/apis/v1"

	gatewayv1 "github.com/cloudyfolks-io/fabric/pkg/apis/gateway/v1"
	"github.com/cloudyfolks-io/fabric/pkg/gateway"
	"github.com/cloudyfolks-io/fabric/pkg/gateway/backend"
	"github.com/cloudyfolks-io/fabric/pkg/gateway/ir"
	"github.com/cloudyfolks-io/fabric/pkg/gateway/pki"
	"github.com/cloudyfolks-io/fabric/pkg/gateway/translate"
	"github.com/cloudyfolks-io/fabric/pkg/gateway/xds"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

const (
	// XDSService is the headless Service in the namespace of Envoy that names the address
	// of the controller. Envoy connects to it on the port xds-port of the configuration.
	XDSService = "fabric-gateway-xds"
	// xdsServerName is the name in the certificate of the server.
	xdsServerName = XDSService + "." + gateway.Namespace + ".svc"
)

// options are the parts that a test replaces.
type options struct {
	translate func(translate.Input) (ir.Config, translate.Statuses, error)
	snapshot  func(ir.Config, string, map[string]netip.Addr) (*cachev3.Snapshot, error)
	// listen are the addresses of the discovery service.
	listen func(port int32) []string
	// podIPs are the addresses that the Service names.
	podIPs []string
	// poll is how often it looks whether the gateway is wanted.
	poll time.Duration
}

func defaults() options {
	o := options{
		translate: translate.Translate,
		snapshot:  xds.Snapshot,
		listen: func(port int32) []string {
			var out []string
			for _, address := range util.GetDefaultListenAddr() {
				out = append(out, net.JoinHostPort(address, strconv.Itoa(int(port))))
			}
			return out
		},
		poll: 30 * time.Second,
	}
	if ips := os.Getenv(util.EnvPodIPs); ips != "" {
		o.podIPs = strings.Split(ips, ",")
	}
	return o
}

// Setup adds the controller to the manager.
func Setup(mgr manager.Manager, d *netapi.Deps) error {
	return setup(mgr, d, defaults())
}

func setup(mgr manager.Manager, d *netapi.Deps, o options) error {
	return mgr.Add(&activation{mgr: mgr, deps: d, options: o})
}

// activation starts the gateway when it is wanted. It has a manager of its own, because
// its caches watch kinds that may not exist, and only TLS secrets.
type activation struct {
	mgr     manager.Manager
	deps    *netapi.Deps
	options options
}

var kinds = []schema.GroupVersionKind{
	schema.GroupVersion(gwv1.GroupVersion).WithKind("GatewayClass"),
	schema.GroupVersion(gwv1.GroupVersion).WithKind("Gateway"),
	schema.GroupVersion(gwv1.GroupVersion).WithKind("ListenerSet"),
	schema.GroupVersion(gwv1.GroupVersion).WithKind("HTTPRoute"),
	schema.GroupVersion(gwv1.GroupVersion).WithKind("ReferenceGrant"),
	schema.GroupVersion(gwv1.GroupVersion).WithKind("BackendTLSPolicy"),
	gatewayv1.GroupVersion.WithKind("RoutePolicy"),
}

func (a *activation) wanted(ctx context.Context) error {
	for _, kind := range kinds {
		if _, err := a.mgr.GetRESTMapper().RESTMapping(kind.GroupKind(), kind.Version); err != nil {
			return err
		}
	}
	ns := &metav1.PartialObjectMetadata{}
	ns.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("Namespace"))
	return a.mgr.GetAPIReader().Get(ctx, client.ObjectKey{Name: gateway.Namespace}, ns)
}

// Start implements manager.Runnable. A failure of the gateway never stops the manager,
// which the network API shares.
func (a *activation) Start(ctx context.Context) error {
	for {
		err := wait.PollUntilContextCancel(ctx, a.options.poll, true, func(ctx context.Context) (bool, error) {
			if err := a.wanted(ctx); err != nil {
				klog.V(3).Infof("the gateway is not enabled: %v", err)
				return false, nil
			}
			return true, nil
		})
		if err != nil {
			return nil
		}
		klog.Info("starting the gateway")
		if err := a.run(ctx); err != nil && !errors.Is(err, context.Canceled) {
			klog.Errorf("run the gateway: %v", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(a.options.poll):
		}
	}
}

func (a *activation) run(parent context.Context) error {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()

	cfg := a.mgr.GetConfig()
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:  a.mgr.GetScheme(),
		Metrics: metricsserver.Options{BindAddress: "0"},
		// It is built anew after a failure.
		Controller: config.Controller{SkipNameValidation: new(true)},
		Cache: cache.Options{
			DefaultTransform: cache.TransformStripManagedFields(),
			ByObject: map[client.Object]cache.ByObject{
				&corev1.Secret{}: {Field: fields.OneTermEqualSelector("type", string(corev1.SecretTypeTLS))},
			},
		},
	})
	if err != nil {
		return fmt.Errorf("create the manager: %w", err)
	}
	// The cache does not hold the secrets of the authority.
	direct, err := client.New(cfg, client.Options{Scheme: a.mgr.GetScheme()})
	if err != nil {
		return fmt.Errorf("create the client: %w", err)
	}

	port := a.deps.Config().XDSPort
	var listeners []net.Listener
	defer func() {
		for _, l := range listeners {
			_ = l.Close()
		}
	}()
	for _, address := range a.options.listen(port) {
		l, err := (&net.ListenConfig{}).Listen(ctx, "tcp", address)
		if err != nil {
			return fmt.Errorf("listen for Envoy: %w", err)
		}
		listeners = append(listeners, l)
	}

	authority := &pki.Authority{Client: direct, Namespace: gateway.Namespace, ServerName: xdsServerName, Now: time.Now}
	var current atomic.Pointer[tls.Config]
	renew := func(ctx context.Context) error {
		tlsConfig, err := authority.Ensure(ctx)
		if err != nil {
			return err
		}
		current.Store(tlsConfig)
		return announce(ctx, direct, port, a.options.podIPs)
	}
	if err := renew(ctx); err != nil {
		return err
	}
	go wait.UntilWithContext(ctx, func(ctx context.Context) {
		if err := renew(ctx); err != nil {
			klog.Errorf("renew the certificates of the gateway: %v", err)
		}
	}, time.Hour)

	publisher := newPublisher(a.options.snapshot)
	r := &reconciler{
		client:    mgr.GetClient(),
		reader:    mgr.GetAPIReader(),
		translate: a.options.translate,
		publisher: publisher,
		resolver: &backend.Direct{
			Reader:             mgr.GetClient(),
			Router:             util.DefaultVpc,
			PlatformNamespaces: func() []string { return a.deps.Config().PlatformNamespaces },
		},
	}
	if err := r.setup(mgr); err != nil {
		return err
	}
	// Both stop when one does.
	served := make(chan error, 1)
	go func() {
		defer cancel()
		served <- serve(ctx, listeners, func(context.Context) (*tls.Config, error) { return current.Load(), nil }, publisher.cache)
	}()
	err = mgr.Start(ctx)
	cancel()
	return errors.Join(err, <-served)
}

// announce points the Service of the discovery service at this controller.
func announce(ctx context.Context, c client.Client, port int32, podIPs []string) error {
	service := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: gateway.Namespace, Name: XDSService}}
	if _, err := controllerutil.CreateOrUpdate(ctx, c, service, func() error {
		service.Spec.ClusterIP = corev1.ClusterIPNone
		service.Spec.Ports = []corev1.ServicePort{{Name: "xds", Port: port, Protocol: corev1.ProtocolTCP}}
		return nil
	}); err != nil {
		return fmt.Errorf("apply the Service %s: %w", XDSService, err)
	}

	families := map[discoveryv1.AddressType][]string{}
	for _, ip := range podIPs {
		address, err := netip.ParseAddr(ip)
		if err != nil {
			return fmt.Errorf("address of the pod: %w", err)
		}
		family := discoveryv1.AddressTypeIPv4
		if address.Is6() {
			family = discoveryv1.AddressTypeIPv6
		}
		families[family] = append(families[family], ip)
	}
	for family, addresses := range maps.All(families) {
		slice := &discoveryv1.EndpointSlice{ObjectMeta: metav1.ObjectMeta{
			Namespace: gateway.Namespace, Name: XDSService + "-" + strings.ToLower(string(family)),
		}}
		if _, err := controllerutil.CreateOrUpdate(ctx, c, slice, func() error {
			slice.Labels = map[string]string{discoveryv1.LabelServiceName: XDSService}
			slice.AddressType = family
			slice.Ports = []discoveryv1.EndpointPort{{Name: new("xds"), Port: new(port), Protocol: new(corev1.ProtocolTCP)}}
			slice.Endpoints = []discoveryv1.Endpoint{{Addresses: addresses}}
			return nil
		}); err != nil {
			return fmt.Errorf("apply the EndpointSlice of %s: %w", XDSService, err)
		}
	}
	return nil
}
