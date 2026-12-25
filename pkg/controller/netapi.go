package controller

import (
	"context"
	"fmt"
	"sync"

	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/addresses"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/all"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/program"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/routerports"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

// publicAPI is what the pod handlers need of the public network API.
type publicAPI struct {
	reader client.Client
	config func() netapi.Config
}

// networkClientConfig is the rest config for custom resources, which have no protobuf.
func (c *Controller) networkClientConfig() *rest.Config {
	cfg := rest.CopyConfig(c.config.KubeRestConfig)
	cfg.ContentType, cfg.AcceptContentTypes = "", ""
	return cfg
}

// networkAddresses shares the addresses of the OvnEips and Vips that public objects take
// over. The OvnEips of router and switch ports are never taken over.
func (c *Controller) networkAddresses(reader client.Reader) netapi.Addresses {
	return addresses.New(c.ipam, addresses.Replaces(func(holder string) bool {
		if eip, err := c.ovnEipsLister.Get(holder); err == nil {
			return eip.Spec.Type != util.OvnEipTypeLRP && eip.Spec.Type != util.OvnEipTypeLSP
		}
		_, err := c.virtualIpsLister.Get(holder)
		return err == nil
	}, reader, netapi.Restorers()...))
}

// networkProgrammer writes the NAT and load balancer rows of public objects.
func (c *Controller) networkProgrammer(config func() netapi.Config) netapi.Programmer {
	options := []program.Option{program.WithGatewayPort(c.natGatewayPort)}
	if monitors, ok := c.OVNSbClient.(program.Monitors); ok {
		options = append(options, program.WithMonitors(monitors))
	}
	return program.New(c.OVNNbClient, config, options...)
}

// restoreNetworkClaims takes the addresses that public objects hold into IPAM.
func (c *Controller) restoreNetworkClaims(ctx context.Context) error {
	restorers := netapi.Restorers()
	// Tests of the engine run IPAM without an API server.
	if len(restorers) == 0 || c.config.KubeRestConfig == nil {
		return nil
	}
	scheme, err := netapi.NewScheme()
	if err != nil {
		return err
	}
	reader, err := client.New(c.networkClientConfig(), client.Options{Scheme: scheme})
	if err != nil {
		return fmt.Errorf("create the client of the network API: %w", err)
	}
	return addresses.Restore(ctx, reader, c.networkAddresses(reader), restorers)
}

// networkDeps are what the controllers of the public network API work with.
func (c *Controller) networkDeps(reader client.Reader, config func() netapi.Config) *netapi.Deps {
	return &netapi.Deps{
		NB:        c.OVNNbClient,
		Program:   c.networkProgrammer(config),
		Addresses: c.networkAddresses(reader),
		Router:    routerports.New(c.OVNNbClient, routerPortEngine{c}),
		Config:    config,
		Recorder:  c.recorder,
	}
}

// startNetworkAPI runs the controllers of the public network API. Without a
// controller that is built it starts nothing.
func (c *Controller) startNetworkAPI(ctx context.Context) error {
	scheme, err := netapi.NewScheme()
	if err != nil {
		return err
	}
	cfg := c.networkClientConfig()
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:  scheme,
		Metrics: metricsserver.Options{BindAddress: "0"},
	})
	if err != nil {
		return fmt.Errorf("create the manager of the network API: %w", err)
	}
	reader, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		return fmt.Errorf("create the client of the network API: %w", err)
	}
	// This cache serves the one ConfigMap: the manager's own stays free for every other.
	configCache, err := cache.New(cfg, cache.Options{
		Scheme:               scheme,
		DefaultNamespaces:    map[string]cache.Config{netapi.ConfigMapNamespace: {}},
		DefaultFieldSelector: fields.OneTermEqualSelector("metadata.name", netapi.ConfigMapName),
	})
	if err != nil {
		return fmt.Errorf("create the cache of the network configuration: %w", err)
	}
	config := networkConfig(ctx, configCache)
	c.publicAPI = publicAPI{reader: reader, config: config}

	added, err := all.Setup(mgr, c.networkDeps(reader, config))
	if err != nil || added == 0 {
		return err
	}
	if err := mgr.Add(configCache); err != nil {
		return err
	}
	if err := c.watchPodPolicies(ctx, mgr.GetCache()); err != nil {
		return err
	}
	go func() {
		if err := mgr.Start(ctx); err != nil {
			klog.Fatalf("run the controllers of the network API: %v", err)
		}
	}()
	return nil
}

// networkConfig returns the content of the ConfigMap. A content that cannot be read
// leaves the last good one, and without one the writers only report.
func networkConfig(ctx context.Context, reader client.Reader) func() netapi.Config {
	var mu sync.Mutex
	last := netapi.DefaultConfig()
	last.DryRun = true
	return func() netapi.Config {
		mu.Lock()
		defer mu.Unlock()
		cm := &corev1.ConfigMap{}
		err := reader.Get(ctx, types.NamespacedName{Namespace: netapi.ConfigMapNamespace, Name: netapi.ConfigMapName}, cm)
		if k8serrors.IsNotFound(err) {
			last = netapi.DefaultConfig()
			return last
		}
		if err == nil {
			var cfg netapi.Config
			if cfg, err = netapi.ParseConfig(cm.Data); err == nil {
				last = cfg
				return last
			}
		}
		klog.Errorf("read the network configuration: %v", err)
		return last
	}
}
