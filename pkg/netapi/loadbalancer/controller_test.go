package loadbalancer

import (
	"context"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/netapitest"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/program"
)

const (
	publicWait = 10 * time.Second
	publicTick = 50 * time.Millisecond
)

// env is a namespace with a Network on an ExternalNetwork, one Subnet and one ElasticIP.
type env struct {
	api     *netapitest.API
	f       *netapitest.Fixture
	ns      string
	router  string
	ls      string
	extName string
	eip     *netv1.ElasticIP

	mu      sync.Mutex
	targets map[int32]resolved // by listener port
	// internal is the internal frontend of the test.
	internal func(context.Context, client.Client, *netapi.Deps, *netv1.LoadBalancer) ([]string, string, error)
}

type resolved struct {
	Router   string
	Backends []netapi.Backend
	SourceIP map[string]string
	Err      error
}

func (e *env) setTargets(port int32, t resolved) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.targets[port] = t
}

func (e *env) backends(addresses ...string) resolved {
	t := resolved{Router: e.router, SourceIP: map[string]string{}}
	for _, a := range addresses {
		t.Backends = append(t.Backends, netapi.Backend{Address: a, Port: 8080, LogicalPort: "pod." + e.ns})
		t.SourceIP[a] = "10.0.1.254"
	}
	return t
}

func (e *env) updateStatus(t *testing.T, obj client.Object, change func()) {
	t.Helper()
	require.Eventually(t, func() bool {
		if e.api.Client.Get(context.Background(), client.ObjectKeyFromObject(obj), obj) != nil {
			return false
		}
		change()
		return e.api.Client.Status().Update(context.Background(), obj) == nil
	}, publicWait, publicTick)
}

// unbuiltInternal stands for an internal frontend in the tests that have none.
func unbuiltInternal(context.Context, client.Client, *netapi.Deps, *netv1.LoadBalancer) ([]string, string, error) {
	return nil, "", netapi.NotBuilt("internal frontend of this test")
}

func newEnv(t *testing.T) *env {
	t.Helper()
	api := netapitest.Start(t)
	ns := api.Namespace(t)
	e := &env{api: api, f: netapitest.NewDeps(t), ns: ns, router: "r-" + ns, ls: "ls-" + ns, extName: "ext-" + ns, targets: map[int32]resolved{}, internal: unbuiltInternal}
	require.NoError(t, e.f.OVN.CreateBareLogicalSwitch(e.ls))

	external := netapitest.ExternalNetwork(e.extName, "pn", "192.0.2.0/24", "192.0.2.1")
	network := netapitest.Network(ns, "n", "10.0.0.0/16")
	subnet := netapitest.Subnet(ns, "s", "n", "10.0.1.0/24")
	e.eip = netapitest.ElasticIP(ns, "e")
	api.Create(t, external, network, subnet, e.eip)
	e.updateStatus(t, external, func() {
		netapi.Accept(&external.Status.Status, external.Generation)
		external.Status.OVNName = "rec-" + e.extName
	})
	e.updateStatus(t, subnet, func() { subnet.Status.OVNName = e.ls })
	e.updateStatus(t, network, func() {
		network.Status.OVNName = e.router
		network.Status.Subnets = []netv1.NetworkSubnet{{Namespace: ns, Name: "s"}}
		network.Status.ExternalAddresses = []netv1.ExternalAddress{{ExternalNetwork: e.extName, Address: "192.0.2.2"}}
	})
	e.updateStatus(t, e.eip, func() {
		e.eip.Status.Addresses = []string{"192.0.2.10"}
		e.eip.Status.ExternalNetwork = e.extName
	})
	return e
}

func (e *env) run(t *testing.T) {
	t.Helper()
	e.api.Run(t, e.f.Deps, func(mgr manager.Manager, d *netapi.Deps) error {
		return add(mgr, d, parts{
			internal: func(ctx context.Context, c client.Client, d *netapi.Deps, lb *netv1.LoadBalancer) ([]string, string, error) {
				if lb.Namespace != e.ns {
					return nil, "", netapi.NotBuilt("another test")
				}
				return e.internal(ctx, c, d, lb)
			},
			targets: func(_ context.Context, _ client.Client, _ *netapi.Deps, lb *netv1.LoadBalancer, l netv1.Listener) (string, []netapi.Backend, map[string]string, error) {
				// The controller of this test sees the balancers of the other tests too.
				if lb.Namespace != e.ns {
					return "", nil, nil, netapi.NotBuilt("another test")
				}
				e.mu.Lock()
				defer e.mu.Unlock()
				found := e.targets[l.Port]
				return found.Router, found.Backends, found.SourceIP, found.Err
			},
		})
	})
}

func (e *env) create(t *testing.T, name string, listeners ...netv1.Listener) *netv1.LoadBalancer {
	t.Helper()
	lb := netapitest.LoadBalancer(e.ns, name, "e")
	if len(listeners) != 0 {
		lb.Spec.Listeners = listeners
	}
	e.api.Create(t, lb)
	return lb
}

func (e *env) rows(lb *netv1.LoadBalancer) ([]netapi.LB, bool) {
	rows, ok := e.f.Program.Of(ownerOf(lb))
	return rows.LBs, ok
}

func condition(lb *netv1.LoadBalancer, conditionType string, status metav1.ConditionStatus, reason string) bool {
	c := meta.FindStatusCondition(lb.Status.Conditions, conditionType)
	return c != nil && c.Status == status && c.Reason == reason && c.ObservedGeneration == lb.Generation
}

func (e *env) ready(t *testing.T, lb *netv1.LoadBalancer) {
	t.Helper()
	e.api.Eventually(t, lb, func() bool {
		return condition(lb, netv1.ConditionReady, metav1.ConditionTrue, netv1.ReasonReady)
	})
}

func (e *env) refused(t *testing.T, lb *netv1.LoadBalancer, reason string) {
	t.Helper()
	e.api.Eventually(t, lb, func() bool {
		return condition(lb, netv1.ConditionAccepted, metav1.ConditionFalse, reason)
	})
}

func TestPublicListeners(t *testing.T) {
	e := newEnv(t)
	e.setTargets(80, e.backends("10.0.1.11", "10.0.1.10"))
	e.setTargets(53, e.backends("10.0.1.12"))
	e.setTargets(9, e.backends("10.0.1.12"))
	disabled := false
	e.run(t)
	lb := e.create(t, "l",
		netv1.Listener{
			Port: 80, TargetPort: 8080, SessionAffinity: netv1.SessionAffinityClientIP,
			HealthCheck: netv1.HealthCheck{IntervalSeconds: 2, TimeoutSeconds: 7, SuccessThreshold: 1, FailureThreshold: 4},
		},
		netv1.Listener{Port: 53, TargetPort: 53, Protocol: netv1.ProtocolUDP, HealthCheck: netv1.HealthCheck{Enabled: &disabled}},
		netv1.Listener{Port: 9, TargetPort: 9, Protocol: netv1.ProtocolSCTP},
	)
	e.ready(t, lb)
	require.Equal(t, "192.0.2.10", lb.Status.Address)
	require.Contains(t, lb.Finalizers, netv1.Finalizer)

	rows, ok := e.rows(lb)
	require.True(t, ok)
	require.Len(t, rows, 3)
	web := rows[0]
	require.Equal(t, "192.0.2.10:80", web.VIP)
	require.Equal(t, "TCP", web.Protocol)
	require.Equal(t, e.router, web.Router)
	require.Equal(t, []string{e.ls}, web.Switches)
	require.True(t, web.ClientIPAffinity)
	require.Len(t, web.Backends, 2)
	require.Equal(t, &netapi.Check{Interval: 2, Timeout: 7, Success: 1, Failure: 4, SourceIP: e.backends("10.0.1.11", "10.0.1.10").SourceIP}, web.Check)
	require.Equal(t, "UDP", rows[1].Protocol)
	require.False(t, rows[1].ClientIPAffinity)
	require.Nil(t, rows[1].Check, "disabled")
	require.Nil(t, rows[2].Check, "OVN does not check SCTP")

	require.Equal(t, e.router, e.f.Router.AnnouncedBy(netip.MustParseAddr("192.0.2.10")))
	require.Equal(t, netv1.ListenerStatus{Port: 80, Protocol: netv1.ProtocolTCP, Total: 2}, lb.Status.Listeners[0])
}

func TestHealth(t *testing.T) {
	e := newEnv(t)
	e.setTargets(80, e.backends("10.0.1.10", "10.0.1.11"))
	e.run(t)
	lb := e.create(t, "l")
	e.ready(t, lb)
	e.f.Program.SetHealth(ownerOf(lb), map[string]netapi.HealthCount{"192.0.2.10:80/TCP": {Healthy: 1, Total: 2}})
	// Nothing changes in the API: the controller looks again by itself.
	require.Eventually(t, func() bool {
		return e.api.Client.Get(context.Background(), client.ObjectKeyFromObject(lb), lb) == nil &&
			len(lb.Status.Listeners) == 1 && lb.Status.Listeners[0].Healthy == 1
	}, 2*healthPeriod, publicTick)
}

func TestNoTargets(t *testing.T) {
	e := newEnv(t)
	e.setTargets(80, e.backends("10.0.1.10"))
	e.run(t)
	lb := e.create(t, "l")
	e.ready(t, lb)

	e.setTargets(80, resolved{})
	e.touch(t, lb)
	e.api.Eventually(t, lb, func() bool {
		rows, ok := e.rows(lb)
		return ok && len(rows) == 0 && len(lb.Status.Listeners) == 1 && lb.Status.Listeners[0].Total == 0
	})
}

// touch changes the spec so that the controller looks at the targets again.
func (e *env) touch(t *testing.T, lb *netv1.LoadBalancer) {
	t.Helper()
	require.Eventually(t, func() bool {
		if e.api.Client.Get(context.Background(), client.ObjectKeyFromObject(lb), lb) != nil {
			return false
		}
		lb.Spec.Listeners[0].TargetPort++
		return e.api.Client.Update(context.Background(), lb) == nil
	}, publicWait, publicTick)
}

func TestElasticIPRefusals(t *testing.T) {
	e := newEnv(t)
	e.setTargets(80, e.backends("10.0.1.10"))
	e.run(t)

	lb := netapitest.LoadBalancer(e.ns, "missing", "nothing")
	e.api.Create(t, lb)
	e.refused(t, lb, netv1.ReasonRefNotFound)

	lb = e.create(t, "l")
	e.ready(t, lb)
	eip := func(change func(*netv1.ElasticIPSpec)) {
		require.Eventually(t, func() bool {
			if e.api.Client.Get(context.Background(), client.ObjectKeyFromObject(e.eip), e.eip) != nil {
				return false
			}
			e.eip.Spec.Target, e.eip.Spec.PortForwards = nil, nil
			change(&e.eip.Spec)
			return e.api.Client.Update(context.Background(), e.eip) == nil
		}, publicWait, publicTick)
	}
	released := func() {
		e.refused(t, lb, netv1.ReasonConflict)
		_, ok := e.rows(lb)
		require.False(t, ok, "the address is not the balancer's")
		require.Empty(t, lb.Status.Address)
	}

	// The ElasticIP has to refuse a target that comes while the balancer serves.
	eip(func(s *netv1.ElasticIPSpec) { s.Target = &netv1.WorkloadRef{Kind: netv1.WorkloadPod, Name: "p"} })
	require.Never(t, func() bool {
		_, ok := e.rows(lb)
		return !ok
	}, time.Second, publicTick)
	e.updateStatus(t, e.eip, func() {
		netapi.Refuse(&e.eip.Status.Status, e.eip.Generation, netv1.ReasonConflict, "the balancer has the address")
	})
	e.touch(t, lb)
	e.ready(t, lb)

	// One that is programmed has the address.
	e.updateStatus(t, e.eip, func() {
		netapi.Accept(&e.eip.Status.Status, e.eip.Generation)
		netapi.Ready(&e.eip.Status.Status, e.eip.Generation)
	})
	released()
	late := e.create(t, "late")
	e.refused(t, late, netv1.ReasonConflict)
	require.NoError(t, e.api.Client.Delete(context.Background(), late))
	eip(func(*netv1.ElasticIPSpec) {})
	e.ready(t, lb)

	forward := netv1.PortForward{Port: 80, Target: netv1.WorkloadRef{Kind: netv1.WorkloadPod, Name: "p"}}
	eip(func(s *netv1.ElasticIPSpec) { s.PortForwards = []netv1.PortForward{forward} })
	released()
	forward.Port = 81
	eip(func(s *netv1.ElasticIPSpec) { s.PortForwards = []netv1.PortForward{forward} })
	e.ready(t, lb)
}

func TestOlderListenerWins(t *testing.T) {
	e := newEnv(t)
	e.setTargets(80, e.backends("10.0.1.10"))
	e.setTargets(81, e.backends("10.0.1.11"))
	e.run(t)

	// Creation times have whole seconds, and the UID decides within one.
	first := e.create(t, "first")
	e.ready(t, first)
	time.Sleep(1100 * time.Millisecond)
	second := e.create(t, "second")
	e.refused(t, second, netv1.ReasonConflict)
	_, ok := e.rows(second)
	require.False(t, ok)

	other := e.create(t, "other-port", netv1.Listener{Port: 81, TargetPort: 8080})
	e.ready(t, other)

	require.NoError(t, e.api.Client.Delete(context.Background(), first))
	e.ready(t, second)
	_, ok = e.rows(first)
	require.False(t, ok, "a deleted balancer has no rows")
}

func TestWaitsForTheElasticIPAndTheRouter(t *testing.T) {
	e := newEnv(t)
	e.setTargets(80, e.backends("10.0.1.10"))
	e.updateStatus(t, e.eip, func() { e.eip.Status.Addresses = nil })
	e.run(t)
	lb := e.create(t, "l")
	e.api.Eventually(t, lb, func() bool {
		return condition(lb, netv1.ConditionReady, metav1.ConditionFalse, netv1.ReasonPending)
	})

	network := &netv1.Network{ObjectMeta: metav1.ObjectMeta{Namespace: e.ns, Name: "n"}}
	e.updateStatus(t, network, func() { network.Status.ExternalAddresses = nil })
	e.updateStatus(t, e.eip, func() { e.eip.Status.Addresses = []string{"192.0.2.10"} })
	e.api.Eventually(t, lb, func() bool {
		rows, _ := e.rows(lb)
		return len(rows) == 1 && lb.Status.Address == "192.0.2.10" &&
			condition(lb, netv1.ConditionReady, metav1.ConditionFalse, netv1.ReasonPending)
	})

	e.updateStatus(t, network, func() {
		network.Status.ExternalAddresses = []netv1.ExternalAddress{{ExternalNetwork: e.extName, Address: "192.0.2.2"}}
	})
	e.ready(t, lb)
}

func TestTargetsOnTwoNetworks(t *testing.T) {
	e := newEnv(t)
	e.setTargets(80, e.backends("10.0.1.10"))
	other := e.backends("10.0.1.11")
	other.Router = "another"
	e.setTargets(81, other)
	e.run(t)
	lb := e.create(t, "l", netv1.Listener{Port: 80, TargetPort: 80}, netv1.Listener{Port: 81, TargetPort: 81})
	e.refused(t, lb, netv1.ReasonInvalid)
}

func TestProgrammerRefusal(t *testing.T) {
	e := newEnv(t)
	e.setTargets(80, e.backends("10.0.1.10"))
	e.f.Program.Fail(&netapi.Refusal{Reason: netv1.ReasonAddressInUse, Message: "taken"})
	e.run(t)
	lb := e.create(t, "l")
	e.api.Eventually(t, lb, func() bool {
		return condition(lb, netv1.ConditionReady, metav1.ConditionFalse, netv1.ReasonAddressInUse)
	})
	e.f.Program.Fail(nil)
	require.Eventually(t, func() bool {
		return e.api.Client.Get(context.Background(), client.ObjectKeyFromObject(lb), lb) == nil &&
			condition(lb, netv1.ConditionReady, metav1.ConditionTrue, netv1.ReasonReady)
	}, 2*healthPeriod, publicTick)
}

// The internal frontend keeps its address in the status while the balancer is reconciled.
// That address is its claim, so a later refusal takes the rows and leaves it.
func TestInternalFrontendKeepsItsAddress(t *testing.T) {
	e := newEnv(t)
	t.Setenv("FABRIC_HANDOFF_TRANSIT_SWITCH", "public-transit")
	e.setTargets(80, e.backends("10.0.1.10"))
	refuse := atomic.Bool{}
	e.internal = func(ctx context.Context, c client.Client, _ *netapi.Deps, lb *netv1.LoadBalancer) ([]string, string, error) {
		if refuse.Load() {
			return nil, "", &netapi.Refusal{Reason: netv1.ReasonNotPermitted, Message: "no"}
		}
		if lb.Status.Address == "" {
			before := lb.DeepCopy()
			lb.Status.Address = "10.0.1.200"
			if err := c.Status().Patch(ctx, lb, client.MergeFrom(before)); err != nil {
				return nil, "", err
			}
		}
		return []string{lb.Status.Address}, e.router, nil
	}
	e.run(t)
	lb := netapitest.LoadBalancer(e.ns, "l", "e")
	lb.Spec.Frontend = netv1.Frontend{Internal: &netv1.InternalFrontend{SubnetRef: netv1.ObjectRef{Name: "s"}}}
	e.api.Create(t, lb)
	e.ready(t, lb)
	require.Equal(t, "10.0.1.200", lb.Status.Address)
	rows, _ := e.rows(lb)
	require.Len(t, rows, 1)
	require.Equal(t, "10.0.1.200:80", rows[0].VIP)
	require.Equal(t, []string{e.ls}, rows[0].Switches)
	require.Empty(t, e.f.Router.AnnouncedBy(netip.MustParseAddr("10.0.1.200")), "a private address is not announced")

	refuse.Store(true)
	e.touch(t, lb)
	e.refused(t, lb, netv1.ReasonNotPermitted)
	_, ok := e.rows(lb)
	require.False(t, ok)
	require.Equal(t, "10.0.1.200", lb.Status.Address)
}

// eventually is Eventually for what happens with the next periodic look.
func (e *env) eventually(t *testing.T, obj client.Object, done func() bool) {
	t.Helper()
	require.Eventually(t, func() bool {
		return e.api.Client.Get(context.Background(), client.ObjectKeyFromObject(obj), obj) == nil && done()
	}, 2*healthPeriod, publicTick)
}

func TestBGPPool(t *testing.T) {
	e := newEnv(t)
	e.setTargets(80, e.backends("10.0.1.10"))
	transit := netapitest.ExternalNetwork("transit-"+e.ns, "pn", "198.51.100.0/24", "198.51.100.1")
	e.api.Create(t, transit)
	e.updateStatus(t, transit, func() {
		netapi.Accept(&transit.Status.Status, transit.Generation)
		transit.Status.OVNName = "rec-" + transit.Name
	})
	pool := &netv1.ExternalNetwork{ObjectMeta: metav1.ObjectMeta{Name: e.extName}}
	require.Eventually(t, func() bool {
		if e.api.Client.Get(context.Background(), client.ObjectKeyFromObject(pool), pool) != nil {
			return false
		}
		pool.Spec.Announce = netv1.AnnounceBGP
		pool.Spec.BGPTransitRef = &netv1.LocalRef{Name: transit.Name}
		return e.api.Client.Update(context.Background(), pool) == nil
	}, publicWait, publicTick)
	network := &netv1.Network{ObjectMeta: metav1.ObjectMeta{Namespace: e.ns, Name: "n"}}
	e.updateStatus(t, network, func() {
		network.Status.ExternalAddresses = []netv1.ExternalAddress{{ExternalNetwork: transit.Name, Address: "198.51.100.2"}}
	})
	e.run(t)
	lb := e.create(t, "l")
	e.ready(t, lb)
	require.Equal(t, e.router, e.f.Router.AnnouncedBy(netip.MustParseAddr("192.0.2.10")))
}

func TestDryRun(t *testing.T) {
	e := newEnv(t)
	e.setTargets(80, e.backends("10.0.1.10"))
	var internalCalls atomic.Int32
	e.internal = func(context.Context, client.Client, *netapi.Deps, *netv1.LoadBalancer) ([]string, string, error) {
		internalCalls.Add(1)
		return []string{"10.0.1.200"}, e.router, nil
	}
	dry := netapi.DefaultConfig()
	dry.DryRun = true
	e.f.SetConfig(dry)
	e.run(t)

	notProgrammed := func(lb *netv1.LoadBalancer) {
		e.api.Eventually(t, lb, func() bool {
			return condition(lb, netv1.ConditionReady, metav1.ConditionFalse, netv1.ReasonNotProgrammed)
		})
	}
	lb := e.create(t, "l")
	notProgrammed(lb)
	require.Empty(t, lb.Finalizers)
	require.Empty(t, e.f.Router.AnnouncedBy(netip.MustParseAddr("192.0.2.10")))

	internal := netapitest.LoadBalancer(e.ns, "internal", "e")
	internal.Spec.Frontend = netv1.Frontend{Internal: &netv1.InternalFrontend{SubnetRef: netv1.ObjectRef{Name: "s"}}}
	e.api.Create(t, internal)
	notProgrammed(internal)
	require.Zero(t, internalCalls.Load(), "a claim is a write")

	e.f.SetConfig(netapi.DefaultConfig())
	e.eventually(t, lb, func() bool {
		return condition(lb, netv1.ConditionReady, metav1.ConditionTrue, netv1.ReasonReady)
	})

	e.f.SetConfig(dry)
	require.NoError(t, e.api.Client.Delete(context.Background(), lb))
	e.api.Eventually(t, lb, func() bool {
		return condition(lb, netv1.ConditionReady, metav1.ConditionFalse, netv1.ReasonNotProgrammed)
	})
	_, ok := e.rows(lb)
	require.True(t, ok, "the rows stay")
	e.f.SetConfig(netapi.DefaultConfig())
	require.Eventually(t, func() bool {
		return apierrors.IsNotFound(e.api.Client.Get(context.Background(), client.ObjectKeyFromObject(lb), lb))
	}, 2*healthPeriod, publicTick)
	_, ok = e.rows(lb)
	require.False(t, ok)
}

func TestConflictLeavesTheOtherListeners(t *testing.T) {
	e := newEnv(t)
	for _, port := range []int32{80, 443, 8080} {
		e.setTargets(port, e.backends("10.0.1.10"))
	}
	e.run(t)
	listener := func(port int32) netv1.Listener { return netv1.Listener{Port: port, TargetPort: 8080} }

	first := e.create(t, "first", listener(8080))
	e.ready(t, first)
	time.Sleep(1100 * time.Millisecond)
	second := e.create(t, "second", listener(80), listener(443))
	e.ready(t, second)

	require.Eventually(t, func() bool {
		if e.api.Client.Get(context.Background(), client.ObjectKeyFromObject(second), second) != nil {
			return false
		}
		added := second.Spec.Listeners[0]
		added.Port = 8080
		second.Spec.Listeners = append(second.Spec.Listeners, added)
		return e.api.Client.Update(context.Background(), second) == nil
	}, publicWait, publicTick)
	e.refused(t, second, netv1.ReasonConflict)
	rows, ok := e.rows(second)
	require.True(t, ok)
	require.Len(t, rows, 2)
	require.Equal(t, "192.0.2.10:80", rows[0].VIP)
	require.Equal(t, "192.0.2.10:443", rows[1].VIP)
	require.Len(t, second.Status.Listeners, 2)
	require.Equal(t, "192.0.2.10", second.Status.Address)
}

func TestRefusedTargetsLeaveTheOtherListeners(t *testing.T) {
	e := newEnv(t)
	several := &netapi.Refusal{Reason: netv1.ReasonInvalid, Message: "several Networks"}
	e.setTargets(80, e.backends("10.0.1.10"))
	e.setTargets(81, resolved{Err: several})
	e.run(t)
	lb := e.create(t, "l", netv1.Listener{Port: 80, TargetPort: 80}, netv1.Listener{Port: 81, TargetPort: 81})
	e.refused(t, lb, netv1.ReasonInvalid)

	e.setTargets(80, e.backends("10.0.1.20"))
	e.touch(t, lb)
	e.api.Eventually(t, lb, func() bool {
		rows, _ := e.rows(lb)
		return len(rows) == 1 && rows[0].Backends[0].Address == "10.0.1.20"
	})

	// Targets that come with the refusal serve.
	partly := e.backends("10.0.1.30")
	partly.Err = several
	e.setTargets(81, partly)
	e.touch(t, lb)
	e.api.Eventually(t, lb, func() bool {
		rows, _ := e.rows(lb)
		return len(rows) == 2 && condition(lb, netv1.ConditionAccepted, metav1.ConditionFalse, netv1.ReasonInvalid)
	})
}

// Nothing watches ExternalNetworks or the addresses of a pool.
func TestLooksAgainWithoutAWatch(t *testing.T) {
	e := newEnv(t)
	e.setTargets(80, e.backends("10.0.1.10"))
	external := &netv1.ExternalNetwork{ObjectMeta: metav1.ObjectMeta{Name: e.extName}}
	e.updateStatus(t, external, func() { external.Status.Conditions = nil })
	var exhausted atomic.Bool
	exhausted.Store(true)
	e.internal = func(context.Context, client.Client, *netapi.Deps, *netv1.LoadBalancer) ([]string, string, error) {
		if exhausted.Load() {
			return nil, "", &netapi.Refusal{Reason: netv1.ReasonAddressExhausted, Message: "full"}
		}
		return []string{"10.0.1.200"}, e.router, nil
	}
	e.run(t)

	public := e.create(t, "public")
	e.api.Eventually(t, public, func() bool {
		return condition(public, netv1.ConditionReady, metav1.ConditionFalse, netv1.ReasonPending)
	})
	internal := netapitest.LoadBalancer(e.ns, "internal", "e")
	internal.Spec.Frontend = netv1.Frontend{Internal: &netv1.InternalFrontend{SubnetRef: netv1.ObjectRef{Name: "s"}}}
	// No health check, so that only the refusal asks for another look.
	disabled := false
	internal.Spec.Listeners[0].HealthCheck.Enabled = &disabled
	e.api.Create(t, internal)
	e.refused(t, internal, netv1.ReasonAddressExhausted)

	e.updateStatus(t, external, func() { netapi.Accept(&external.Status.Status, external.Generation) })
	exhausted.Store(false)
	for _, lb := range []*netv1.LoadBalancer{public, internal} {
		e.eventually(t, lb, func() bool {
			return condition(lb, netv1.ConditionReady, metav1.ConditionTrue, netv1.ReasonReady)
		})
	}
}

// countingProgram counts what is applied and can hold up the balancers of one name.
type countingProgram struct {
	netapi.Programmer
	namespace string
	applies   atomic.Int32
	hold      chan struct{}
}

func (p *countingProgram) Apply(ctx context.Context, o netapi.Owner, nats []netapi.NAT, lbs []netapi.LB) error {
	if o.Namespace == p.namespace {
		p.applies.Add(1)
		if o.Name == "slow" {
			select {
			case <-p.hold:
			case <-ctx.Done():
			}
		}
	}
	return p.Programmer.Apply(ctx, o, nats, lbs)
}

func TestPodChurnAndSlowBalancers(t *testing.T) {
	e := newEnv(t)
	program := &countingProgram{Programmer: e.f.Program, namespace: e.ns, hold: make(chan struct{})}
	e.f.Deps.Program = program
	e.setTargets(80, e.backends("10.0.1.10"))
	e.setTargets(81, e.backends("10.0.1.10"))
	e.run(t)
	disabled := false
	quiet := func(port int32) netv1.Listener {
		return netv1.Listener{Port: port, TargetPort: 80, HealthCheck: netv1.HealthCheck{Enabled: &disabled}}
	}

	e.create(t, "slow", quiet(81))
	require.Eventually(t, func() bool { return program.applies.Load() > 0 }, publicWait, publicTick)
	lb := e.create(t, "l", quiet(80))
	e.ready(t, lb)
	close(program.hold)

	settled := func() int32 {
		var n int32
		require.Eventually(t, func() bool {
			n = program.applies.Load()
			time.Sleep(500 * time.Millisecond)
			return n == program.applies.Load()
		}, publicWait, publicTick)
		return n
	}
	before := settled()
	subnet := &netv1.Subnet{ObjectMeta: metav1.ObjectMeta{Namespace: e.ns, Name: "s"}}
	e.updateStatus(t, subnet, func() { subnet.Status.Addresses = []netv1.AddressUsage{{Family: "IPv4", Used: 3}} })
	require.Never(t, func() bool { return program.applies.Load() != before }, time.Second, publicTick)
}

func TestHandoffVIP(t *testing.T) {
	e := newEnv(t)
	leg := e.api.Handoff(t, e.extName)
	require.NoError(t, e.f.OVN.CreateLogicalRouter(e.router))
	netapitest.DynamicRouter(t, e.f.OVN, e.router)
	require.NoError(t, e.f.OVN.CreateLogicalRouterPort(e.router, e.router+"-"+leg, "00:00:5e:00:53:02", []string{"100.65.1.11/16"}))
	backends := e.backends("10.0.1.10")
	e.setTargets(80, backends)
	e.f.Deps.Program = program.New(e.f.OVN, e.f.Deps.Config)
	lb := e.create(t, "l")
	ctx := context.Background()
	// The previous VPC and its internal switch must lose both the old
	// backend and any retired listeners in the same OVN transaction.
	require.NoError(t, e.f.OVN.CreateLogicalRouter("previous"))
	initial := netapi.LB{Router: "previous", Switches: []string{e.ls}, Protocol: "TCP", VIP: "192.0.2.10:80", Backends: e.backends("10.2.1.11").Backends}
	retired := initial
	retired.VIP = "192.0.2.10:81"
	require.NoError(t, e.f.Deps.Program.Apply(ctx, ownerOf(lb), nil, []netapi.LB{initial, retired}))
	ls, err := e.f.OVN.GetLogicalSwitch(e.ls, false)
	require.NoError(t, err)
	require.Len(t, ls.LoadBalancer, 2)
	e.run(t)
	e.ready(t, lb)
	rows, err := e.f.OVN.ListLoadBalancers(nil)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, "10.0.1.10:8080", rows[0].Vips[initial.VIP])
	require.Len(t, rows[0].HealthCheck, 1)
	ls, err = e.f.OVN.GetLogicalSwitch(e.ls, false)
	require.NoError(t, err)
	require.Empty(t, ls.LoadBalancer)
	previous, err := e.f.OVN.GetLogicalRouter("previous", false)
	require.NoError(t, err)
	require.Empty(t, previous.LoadBalancer)
	router, err := e.f.OVN.GetLogicalRouter(e.router, false)
	require.NoError(t, err)
	require.Equal(t, []string{rows[0].UUID}, router.LoadBalancer)
	require.Empty(t, router.Nat)
	require.Empty(t, e.f.Router.AnnouncedBy(netip.MustParseAddr("192.0.2.10")), "only the outside edge may announce")
	require.NoError(t, e.api.Client.Delete(ctx, lb))
	require.Eventually(t, func() bool {
		rows, err := e.f.OVN.ListLoadBalancers(nil)
		return err == nil && len(rows) == 0
	}, publicWait, publicTick)
}

func TestHandoffVIPRefusesSNAT(t *testing.T) {
	e := newEnv(t)
	leg := e.api.Handoff(t, e.extName)
	nb := e.f.OVN
	require.NoError(t, nb.CreateLogicalRouter(e.router))
	netapitest.DynamicRouter(t, nb, e.router)
	require.NoError(t, nb.CreateLogicalRouterPort(e.router, e.router+"-"+leg, "00:00:5e:00:53:02", []string{"100.65.1.11/16"}))
	port, err := nb.GetLogicalRouterPort(e.router+"-"+leg, false)
	require.NoError(t, err)
	e.f.Deps.Program = program.New(nb, e.f.Deps.Config, program.WithGatewayPort(func(string, string) (string, error) { return port.UUID, nil }))
	gw := netapi.Owner{Kind: "InternetGateway", Namespace: e.ns, Name: "gw", UID: "gateway-uid"}
	snat := netapi.NAT{Router: e.router, Type: "snat", ExternalIP: "192.0.2.10", LogicalIP: "10.0.0.0/16", ExternalNetwork: leg}
	require.NoError(t, e.f.Deps.Program.Apply(t.Context(), gw, []netapi.NAT{snat}, nil))
	before, err := nb.ListNats(e.router, "", "", nil)
	require.NoError(t, err)
	require.Len(t, before, 1)
	e.setTargets(80, e.backends("10.0.1.10"))
	lb := e.create(t, "l")
	e.run(t)
	e.api.Eventually(t, lb, func() bool {
		c := meta.FindStatusCondition(lb.Status.Conditions, netv1.ConditionReady)
		return c != nil && c.Reason == netv1.ReasonPending && c.Message == netv1.ReasonConflict+": LoadBalancer cannot share NAT address 192.0.2.10"
	})
	rows, err := nb.ListLoadBalancers(nil)
	require.NoError(t, err)
	require.Empty(t, rows)
	after, err := nb.ListNats(e.router, "", "", nil)
	require.NoError(t, err)
	require.Equal(t, before, after)
}
