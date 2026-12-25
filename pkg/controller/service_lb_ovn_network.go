package controller

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/tools/cache"
	ctrlcache "sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

// startExternalNetworkSource watches the ExternalNetworks that Services of type
// LoadBalancer take addresses from.
func (c *Controller) startExternalNetworkSource(ctx context.Context) error {
	scheme, err := netapi.NewScheme()
	if err != nil {
		return err
	}
	source, err := ctrlcache.New(c.networkClientConfig(), ctrlcache.Options{Scheme: scheme})
	if err != nil {
		return fmt.Errorf("create the cache of the external networks: %w", err)
	}
	informer, err := source.GetInformer(ctx, &netv1.ExternalNetwork{}, ctrlcache.BlockUntilSynced(false))
	if err != nil {
		return fmt.Errorf("watch external networks: %w", err)
	}
	requeue := func(any) { c.requeueOvnLbServices() }
	if _, err = informer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: requeue,
		// the address counts of a status change with every claim
		UpdateFunc: func(oldObj, newObj any) {
			before, after := oldObj.(*netv1.ExternalNetwork), newObj.(*netv1.ExternalNetwork)
			if before.Status.OVNName != after.Status.OVNName || !equality.Semantic.DeepEqual(before.Spec, after.Spec) {
				requeue(after)
			}
		},
		DeleteFunc: requeue,
	}); err != nil {
		return fmt.Errorf("handle external networks: %w", err)
	}
	// A namespace can gain or lose the permission of a network. The same cache answers
	// netapi.Permitted, so it has the new labels when the Service is synced again.
	namespaces, err := source.GetInformer(ctx, &corev1.Namespace{}, ctrlcache.BlockUntilSynced(false))
	if err != nil {
		return fmt.Errorf("watch namespaces: %w", err)
	}
	if _, err = namespaces.AddEventHandler(cache.ResourceEventHandlerFuncs{
		UpdateFunc: func(oldObj, newObj any) {
			before, after := oldObj.(*corev1.Namespace), newObj.(*corev1.Namespace)
			if !maps.Equal(before.Labels, after.Labels) {
				c.requeueOvnLbServicesIn(after.Name)
			}
		},
	}); err != nil {
		return fmt.Errorf("handle namespaces: %w", err)
	}
	go func() {
		if err := source.Start(ctx); err != nil {
			util.LogFatalAndExit(err, "failed to watch external networks")
		}
	}()
	if !source.WaitForCacheSync(ctx) {
		return errors.New("sync the cache of the external networks")
	}
	c.externalNetworks = source
	return nil
}

func announceMode(network *netv1.ExternalNetwork) string {
	return cmp.Or(network.Spec.Announce, netv1.AnnounceL2)
}

// addressNetworks returns the ExternalNetworks that Services can have addresses in, the
// default ones first and then the older ones.
func addressNetworks(ctx context.Context, reader client.Reader) ([]*netv1.ExternalNetwork, error) {
	list := &netv1.ExternalNetworkList{}
	if err := reader.List(ctx, list); err != nil {
		return nil, fmt.Errorf("list external networks: %w", err)
	}
	var networks []*netv1.ExternalNetwork
	for i := range list.Items {
		if list.Items[i].Spec.Purpose != netv1.PurposeTransit {
			networks = append(networks, &list.Items[i])
		}
	}
	slices.SortFunc(networks, func(a, b *netv1.ExternalNetwork) int {
		switch {
		case a.Spec.Default != b.Spec.Default:
			if a.Spec.Default {
				return -1
			}
			return 1
		case netapi.Older(a, b):
			return -1
		default:
			return 1
		}
	})
	return networks, nil
}

func networkContains(network *netv1.ExternalNetwork, ips []string) bool {
	cidrs := strings.Join(network.Spec.CIDRs, ",")
	return !slices.ContainsFunc(ips, func(ip string) bool { return !util.CIDRContainIP(cidrs, ip) })
}

// A shared services network is only for a Service that names it or has an address in it.
func sharedServicesNetwork(network *netv1.ExternalNetwork) bool {
	return network.Spec.Purpose == netv1.PurposeSharedServices
}

func noServiceNetwork(reason, format string, args ...any) error {
	return &netapi.Refusal{Reason: reason, Message: fmt.Sprintf(format, args...)}
}

// serviceExternalNetwork returns the network of the Service: the one it names, else the
// one that holds its address, else one that selects it, else the default. A refusal says
// that there is none.
func (c *Controller) serviceExternalNetwork(ctx context.Context, svc *corev1.Service) (*netv1.ExternalNetwork, error) {
	networks, err := addressNetworks(ctx, c.externalNetworks)
	if err != nil {
		return nil, err
	}
	permitted := func(network *netv1.ExternalNetwork) (bool, error) {
		return netapi.Permitted(ctx, c.externalNetworks, "", network.Spec.AllowedNamespaces, svc.Namespace)
	}
	current := ingressIPs(svc)
	if name := svc.Annotations[util.LoadBalancerPoolAnnotation]; name != "" {
		i := slices.IndexFunc(networks, func(n *netv1.ExternalNetwork) bool { return n.Name == name })
		if i < 0 {
			// the annotation may still name the old pool of a shared services network
			i = slices.IndexFunc(networks, func(n *netv1.ExternalNetwork) bool {
				return len(current) != 0 && sharedServicesNetwork(n) && networkContains(n, current)
			})
		}
		if i < 0 {
			return nil, noServiceNetwork(netv1.ReasonRefNotFound, "there is no external network %s for addresses", name)
		}
		ok, err := permitted(networks[i])
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, noServiceNetwork(netv1.ReasonNotPermitted, "external network %s does not permit namespace %s", networks[i].Name, svc.Namespace)
		}
		return networks[i], nil
	}

	var usable, selecting []*netv1.ExternalNetwork
	for _, network := range networks {
		ok, err := permitted(network)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		usable = append(usable, network)
		if network.Spec.ServiceSelector == nil || sharedServicesNetwork(network) {
			continue
		}
		selector, err := metav1.LabelSelectorAsSelector(network.Spec.ServiceSelector)
		if err != nil {
			return nil, noServiceNetwork(netv1.ReasonInvalid, "serviceSelector of external network %s: %v", network.Name, err)
		}
		if selector.Matches(labels.Set(svc.Labels)) {
			selecting = append(selecting, network)
		}
	}
	if len(current) != 0 {
		for _, network := range usable {
			if networkContains(network, current) {
				return network, nil
			}
		}
		if servedByOvnLb(svc) {
			return nil, noServiceNetwork(netv1.ReasonRefNotFound, "no external network that permits namespace %s holds %s", svc.Namespace, strings.Join(current, ","))
		}
	}
	if len(selecting) != 0 {
		return selecting[0], nil
	}
	for _, network := range usable {
		if network.Spec.Default && network.Spec.ServiceSelector == nil && !sharedServicesNetwork(network) {
			return network, nil
		}
	}
	return nil, noServiceNetwork(netv1.ReasonRefNotFound, "no external network selects service %s/%s and there is no default one", svc.Namespace, svc.Name)
}

// checkNetworkAnnouncePath says why addresses of the network would not be reachable
// through the VPC.
func (c *Controller) checkNetworkAnnouncePath(network *netv1.ExternalNetwork, vpcName string) (reason, msg string, err error) {
	if announceMode(network) == netv1.AnnounceBGP {
		return reasonOvnLbSvcDynamicRoutingNotReady, c.checkBgpAnnouncePath(network.Name, vpcName), nil
	}
	port := vpcName + "-" + network.Status.OVNName
	lrp, err := c.OVNNbClient.GetLogicalRouterPort(port, true)
	if err != nil {
		return "", "", fmt.Errorf("get logical router port %s: %w", port, err)
	}
	if lrp == nil {
		msg = fmt.Sprintf("vpc %s is not attached to external network %s", vpcName, network.Name)
	}
	return reasonOvnLbSvcExternalNetworkNotReady, msg, nil
}

func (c *Controller) bgpNetworkOnSubnet(ctx context.Context, subnet string) (*netv1.ExternalNetwork, error) {
	if !c.ovnLbSvcEnabled() {
		return nil, nil
	}
	networks, err := addressNetworks(ctx, c.externalNetworks)
	if err != nil {
		return nil, err
	}
	for _, network := range networks {
		if announceMode(network) == netv1.AnnounceBGP && network.Status.OVNName == subnet {
			return network, nil
		}
	}
	return nil, nil
}
