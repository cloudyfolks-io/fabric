package frr

import (
	"context"
	"errors"
	"fmt"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"
	ctrlcache "sigs.k8s.io/controller-runtime/pkg/cache"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
)

func newExternalNetworkCache(config *rest.Config) (ctrlcache.Cache, error) {
	scheme := runtime.NewScheme()
	if err := netv1.AddToScheme(scheme); err != nil {
		return nil, fmt.Errorf("register the network API: %w", err)
	}
	source, err := ctrlcache.New(config, ctrlcache.Options{Scheme: scheme})
	if err != nil {
		return nil, fmt.Errorf("create the cache of the external networks: %w", err)
	}
	return source, nil
}

func (c *Controller) watchExternalNetworks(ctx context.Context) error {
	informer, err := c.externalNetworks.GetInformer(ctx, &netv1.ExternalNetwork{}, ctrlcache.BlockUntilSynced(false))
	if err != nil {
		return fmt.Errorf("watch external networks: %w", err)
	}
	if _, err = informer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    func(any) { c.requestReconcile() },
		UpdateFunc: func(any, any) { c.requestReconcile() },
		DeleteFunc: func(any) { c.requestReconcile() },
	}); err != nil {
		return fmt.Errorf("handle external networks: %w", err)
	}
	go func() {
		if err := c.externalNetworks.Start(ctx); err != nil {
			klog.Fatalf("watch external networks: %v", err)
		}
	}()
	if !c.externalNetworks.WaitForCacheSync(ctx) {
		return errors.New("failed to sync the external networks")
	}
	return nil
}

func bgpExternalNetworkCIDRs(networks []netv1.ExternalNetwork) []string {
	var cidrs []string
	for _, network := range networks {
		if network.Spec.Announce == netv1.AnnounceBGP {
			cidrs = append(cidrs, network.Spec.CIDRs...)
		}
	}
	return cidrs
}
