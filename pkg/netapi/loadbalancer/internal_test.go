package loadbalancer

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/netapitest"
)

const (
	waitFor = 10 * time.Second
	tick    = 20 * time.Millisecond
)

func internalBalancer(e targetsEnv, name string, subnet netv1.ObjectRef, address string) *netv1.LoadBalancer {
	lb := netapitest.LoadBalancer(e.ns, name, "")
	lb.Spec.Frontend = netv1.Frontend{Internal: &netv1.InternalFrontend{SubnetRef: subnet, Address: address}}
	return lb
}

func requireRefusal(t *testing.T, err error, reason string) {
	t.Helper()
	var refusal *netapi.Refusal
	require.ErrorAs(t, err, &refusal)
	require.Equal(t, reason, refusal.Reason)
}

func TestInternalFrontend(t *testing.T) {
	e := newTargetsEnv(t)
	ctx := context.Background()
	lb := internalBalancer(e, "lb", netv1.ObjectRef{Name: "sub"}, "")
	e.api.Create(t, lb)

	addresses, router, err := internalFrontend(ctx, e.api.Client, e.f.Deps, lb)
	require.NoError(t, err)
	require.Equal(t, []string{"10.0.1.200"}, addresses)
	require.Equal(t, e.router, router)
	stored := &netv1.LoadBalancer{}
	require.NoError(t, e.api.Client.Get(ctx, client.ObjectKeyFromObject(lb), stored))
	require.Equal(t, "10.0.1.200", stored.Status.Address)
	_, held := e.f.Addresses.Held(e.record, "LoadBalancer/"+e.ns+"/lb")
	require.True(t, held)

	addresses, _, err = internalFrontend(ctx, e.api.Client, e.f.Deps, stored)
	require.NoError(t, err)
	require.Equal(t, []string{"10.0.1.200"}, addresses)

	claims, err := restoreFrontends(ctx, e.api.Client)
	require.NoError(t, err)
	require.Contains(t, claims, netapi.Claim{Pool: e.record, Key: "LoadBalancer/" + e.ns + "/lb", Addresses: []string{"10.0.1.200"}})

	require.NoError(t, releaseInternal(ctx, e.api.Client, e.f.Deps, stored))
	_, held = e.f.Addresses.Held(e.record, "LoadBalancer/"+e.ns+"/lb")
	require.False(t, held)
}

func TestInternalFrontendFixedAddress(t *testing.T) {
	e := newTargetsEnv(t)
	ctx := context.Background()
	first := internalBalancer(e, "first", netv1.ObjectRef{Name: "sub"}, "10.0.1.100")
	second := internalBalancer(e, "second", netv1.ObjectRef{Name: "sub"}, "10.0.1.100")
	e.api.Create(t, first, second)

	addresses, _, err := internalFrontend(ctx, e.api.Client, e.f.Deps, first)
	require.NoError(t, err)
	require.Equal(t, []string{"10.0.1.100"}, addresses)
	_, _, err = internalFrontend(ctx, e.api.Client, e.f.Deps, second)
	requireRefusal(t, err, netv1.ReasonAddressInUse)
}

// An object that the converter wrote has its address in the status only.
func TestInternalFrontendKeepsTheStatus(t *testing.T) {
	e := newTargetsEnv(t)
	ctx := context.Background()
	lb := internalBalancer(e, "lb", netv1.ObjectRef{Name: "sub"}, "")
	e.api.Create(t, lb)
	lb.Status.Address = "10.0.1.50"
	require.NoError(t, e.api.Client.Status().Update(ctx, lb))

	addresses, _, err := internalFrontend(ctx, e.api.Client, e.f.Deps, lb)
	require.NoError(t, err)
	require.Equal(t, []string{"10.0.1.50"}, addresses)
}

func TestInternalFrontendReferences(t *testing.T) {
	e := newTargetsEnv(t)
	ctx := context.Background()
	tenant := e.api.Namespace(t)
	e.network(t, tenant, "net", tenant+".net")
	e.subnet(t, tenant, "db", "net", tenant+".db", "10.0.9.0/24")
	e.f.Addresses.Add(tenant+".db", "10.0.9.200")

	_, _, err := internalFrontend(ctx, e.api.Client, e.f.Deps, internalBalancer(e, "a", netv1.ObjectRef{Name: "none"}, ""))
	requireRefusal(t, err, netv1.ReasonRefNotFound)

	other := internalBalancer(e, "b", netv1.ObjectRef{Namespace: tenant, Name: "db"}, "")
	_, _, err = internalFrontend(ctx, e.api.Client, e.f.Deps, other)
	requireRefusal(t, err, netv1.ReasonNotPermitted)
	// Whether the Subnet exists stays hidden.
	_, _, err = internalFrontend(ctx, e.api.Client, e.f.Deps, internalBalancer(e, "c", netv1.ObjectRef{Namespace: tenant, Name: "none"}, ""))
	requireRefusal(t, err, netv1.ReasonNotPermitted)

	cfg := netapi.DefaultConfig()
	cfg.PlatformNamespaces = []string{e.ns}
	e.f.SetConfig(cfg)
	e.api.Create(t, other)
	addresses, router, err := internalFrontend(ctx, e.api.Client, e.f.Deps, other)
	require.NoError(t, err)
	require.Equal(t, []string{"10.0.9.200"}, addresses)
	require.Equal(t, tenant+".net", router)

	// A Subnet that is not programmed yet is waited for.
	pending := netapitest.Subnet(e.ns, "new", "net", "10.0.4.0/24")
	e.api.Create(t, pending)
	addresses, router, err = internalFrontend(ctx, e.api.Client, e.f.Deps, internalBalancer(e, "d", netv1.ObjectRef{Name: "new"}, ""))
	require.NoError(t, err)
	require.Empty(t, addresses)
	require.Empty(t, router)
}

func TestRestoreHealthSources(t *testing.T) {
	e := newTargetsEnv(t)
	ctx := context.Background()
	e.pod(t, "a", map[string]string{"app": "web"}, nil, e.nic("10.0.1.12"))
	e.resolve(t, targetsSelector("web"))
	require.Equal(t, "10.0.1.200", e.recordAnnotation(t, e.record))

	claims, err := restoreHealthSources(ctx, e.api.Client)
	require.NoError(t, err)
	require.Contains(t, claims, netapi.Claim{Pool: e.record, Key: "HealthSource//" + e.record, Addresses: []string{"10.0.1.200"}})
}
