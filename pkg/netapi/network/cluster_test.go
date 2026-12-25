package network

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/netapitest"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

func TestClusterNetworkIsMadeAndStaysWithoutARecordWrite(t *testing.T) {
	h := start(t)
	router := &fabricv1.Vpc{ObjectMeta: metav1.ObjectMeta{Name: util.DefaultVpc}, Spec: fabricv1.VpcSpec{
		PolicyRoutes: []*fabricv1.PolicyRoute{{Priority: 31000, Match: "ip4", Action: fabricv1.PolicyRouteActionAllow}},
	}}
	require.NoError(t, client.IgnoreAlreadyExists(h.api.Client.Create(context.Background(), router)))

	network := netapitest.Network(netapi.ClusterNetwork.Namespace, netapi.ClusterNetwork.Name)
	h.api.Eventually(t, network, func() bool { return network.Status.OVNName == util.DefaultVpc })
	require.Equal(t, clusterRanges, network.Spec.CIDRs)
	require.Equal(t, netv1.InternetAccessPrivate, network.Spec.InternetAccess)
	require.Empty(t, network.Finalizers)

	require.NoError(t, h.api.Client.Get(context.Background(), client.ObjectKeyFromObject(router), router))
	router.Status.Standby = true
	require.NoError(t, h.api.Client.Status().Update(context.Background(), router))
	h.waitReason(t, network, netv1.ConditionReady, netv1.ReasonReady)

	// A Subnet of the platform, in another of its namespaces, is in it.
	platform := h.api.Namespace(t)
	cfg := h.f.Deps.Config()
	cfg.PlatformNamespaces = append(cfg.PlatformNamespaces, platform)
	h.f.SetConfig(cfg)
	for namespace, cidr := range map[string]string{platform: "100.72.1.0/24", h.ns: "100.72.2.0/24"} {
		subnet := netapitest.Subnet(namespace, "management", netapi.ClusterNetwork.Name, cidr)
		subnet.Spec.NetworkRef.Namespace = netapi.ClusterNetwork.Namespace
		h.api.Create(t, subnet)
	}
	h.api.Eventually(t, network, func() bool { return len(network.Status.Subnets) == 1 })
	require.Equal(t, platform, network.Status.Subnets[0].Namespace, "a tenant has no Subnet on the router of the cluster")

	// Nothing programs a route on the router of the cluster, so it is not accepted.
	require.NoError(t, h.api.Client.Get(context.Background(), client.ObjectKeyFromObject(network), network))
	network.Spec.StaticRoutes = []netv1.StaticRoute{{CIDR: "192.168.0.0/24", NextHop: "100.72.0.5"}}
	network.Spec.InternetAccess = netv1.InternetAccessShared
	require.NoError(t, h.api.Client.Update(context.Background(), network))
	h.waitReason(t, network, netv1.ConditionAccepted, netv1.ReasonInvalid)
	message := condition(network.Status.Status, netv1.ConditionAccepted).Message
	require.Contains(t, message, "staticRoutes")
	require.Contains(t, message, "internetAccess Shared")
	require.Equal(t, util.DefaultVpc, network.Status.OVNName, "its Subnets still find the router")

	// Deleted, it comes back.
	old := network.UID
	require.NoError(t, h.api.Client.Delete(context.Background(), network))
	h.api.Eventually(t, network, func() bool { return network.UID != old && network.Status.OVNName == util.DefaultVpc })

	require.NoError(t, h.api.Client.Get(context.Background(), client.ObjectKeyFromObject(router), router))
	require.Empty(t, router.Labels)
	require.Len(t, router.Spec.PolicyRoutes, 1)
	require.Empty(t, router.Spec.StaticRoutes)
}
