package networkpeering_test

import (
	"context"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/netapitest"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/networkpeering"
)

func TestMain(m *testing.M) { netapitest.Main(m) }

func reason(p *netv1.NetworkPeering, conditionType string) string {
	if c := meta.FindStatusCondition(p.Status.Conditions, conditionType); c != nil && c.ObservedGeneration == p.Generation {
		return c.Reason
	}
	return ""
}

// The control plane is shared, so the connect ranges of the other subtests are taken too.
// The subtests run in one manager and assert only what that leaves open.
func TestController(t *testing.T) {
	api := netapitest.Start(t)
	f := netapitest.NewDeps(t)
	api.Run(t, f.Deps, networkpeering.Setup)
	ctx := context.Background()

	active := func(t *testing.T, p *netv1.NetworkPeering) {
		t.Helper()
		api.Eventually(t, p, func() bool { return p.Status.Phase == netv1.PeeringActive })
	}
	refused := func(t *testing.T, p *netv1.NetworkPeering, want string) {
		t.Helper()
		api.Eventually(t, p, func() bool { return reason(p, netv1.ConditionAccepted) == want })
		require.Empty(t, p.Status.ConnectCIDR)
		require.Empty(t, p.Status.Phase)
	}

	t.Run("pending gives no route until the other side accepts", func(t *testing.T) {
		left, right := api.Namespace(t), api.Namespace(t)
		n, other := netapitest.Network(left, "n", "10.1.0.0/16"), netapitest.Network(right, "n", "10.2.0.0/16")
		ask := netapitest.NetworkPeering(left, "p", "n", right, "n")
		api.Create(t, n, other, ask)

		api.Eventually(t, ask, func() bool { return ask.Status.Phase == netv1.PeeringPendingAcceptance })
		require.Equal(t, netv1.ReasonAccepted, reason(ask, netv1.ConditionAccepted))
		require.Equal(t, netv1.ReasonPending, reason(ask, netv1.ConditionReady))
		parts, err := networkpeering.Parts(ctx, api.Client, n)
		require.NoError(t, err)
		require.Empty(t, parts.Peerings)
		require.Empty(t, parts.StaticRoutes)

		accept := netapitest.NetworkPeering(right, "p", "n", left, "n")
		api.Create(t, accept)
		active(t, ask)
		active(t, accept)
		require.NotEmpty(t, ask.Status.ConnectCIDR)
		require.Equal(t, ask.Status.ConnectCIDR, accept.Status.ConnectCIDR)
		require.Equal(t, []string{"10.2.0.0/16"}, ask.Status.Routes)
		require.Equal(t, []string{"10.1.0.0/16"}, accept.Status.Routes)

		require.NoError(t, api.Client.Delete(ctx, accept))
		api.Eventually(t, ask, func() bool { return ask.Status.Phase == netv1.PeeringPendingAcceptance && ask.Status.ConnectCIDR == "" })
		require.Empty(t, ask.Status.Routes)
		parts, err = networkpeering.Parts(ctx, api.Client, n)
		require.NoError(t, err)
		require.Empty(t, parts.Peerings)
	})

	t.Run("a range that is not exported is reported", func(t *testing.T) {
		left, right := api.Namespace(t), api.Namespace(t)
		n, other := netapitest.Network(left, "n", "10.91.0.0/16"), netapitest.Network(right, "n", "10.92.0.0/16")
		ask := netapitest.NetworkPeering(left, "p", "n", right, "n")
		ask.Spec.Routes = []string{"10.92.0.0/16", "10.93.0.0/16"}
		accept := netapitest.NetworkPeering(right, "p", "n", left, "n")
		api.Create(t, n, other, ask, accept)

		api.Eventually(t, ask, func() bool { return reason(ask, netv1.ConditionReady) == netv1.ReasonNotPermitted })
		require.Equal(t, []string{"10.92.0.0/16"}, ask.Status.Routes)

		require.NoError(t, api.Client.Get(ctx, client.ObjectKeyFromObject(accept), accept))
		accept.Spec.Exports = []string{"10.93.0.0/16"}
		require.NoError(t, api.Client.Update(ctx, accept))
		api.Eventually(t, ask, func() bool { return slices.Equal(ask.Status.Routes, []string{"10.92.0.0/16", "10.93.0.0/16"}) })
	})

	t.Run("broad subnet limits do not let a tenant export a public route", func(t *testing.T) {
		cfg := netapi.DefaultConfig()
		cfg.SubnetAllowedRanges = []string{anyV4}
		f.SetConfig(cfg)
		defer f.SetConfig(netapi.DefaultConfig())

		left, right := api.Namespace(t), api.Namespace(t)
		ask := netapitest.NetworkPeering(left, "p", "n", right, "n")
		ask.Spec.Routes = []string{"10.2.0.0/16", "10.3.0.0/16", "203.0.113.0/24"}
		give := netapitest.NetworkPeering(right, "p", "n", left, "n")
		give.Spec.Exports = []string{anyV4}
		api.Create(t, netapitest.Network(left, "n", "10.1.0.0/16"), netapitest.Network(right, "n", "10.2.0.0/16"), ask, give)

		api.Eventually(t, ask, func() bool { return reason(ask, netv1.ConditionReady) == netv1.ReasonNotPermitted })
		require.Equal(t, []string{"10.2.0.0/16", "10.3.0.0/16"}, ask.Status.Routes)
		require.Contains(t, meta.FindStatusCondition(ask.Status.Conditions, netv1.ConditionReady).Message, "203.0.113.0/24")
	})

	t.Run("ready when both routers have the peering", func(t *testing.T) {
		ns := api.Namespace(t)
		a, b := netapitest.Network(ns, "a", "10.1.0.0/16"), netapitest.Network(ns, "b", "10.2.0.0/16")
		p := netapitest.NetworkPeering(ns, "p", "a", "", "b")
		api.Create(t, a, b, p)
		active(t, p)
		require.Equal(t, netv1.ReasonPending, reason(p, netv1.ConditionReady))

		names := [2]string{netv1.NetworkRecordName(ns, "a"), netv1.NetworkRecordName(ns, "b")}
		for i, name := range names {
			record := &fabricv1.Vpc{ObjectMeta: metav1.ObjectMeta{Name: name}}
			require.NoError(t, api.Client.Create(ctx, record))
			record.Status.VpcPeerings = []string{names[1-i]}
			require.NoError(t, api.Client.Status().Update(ctx, record))
		}
		api.Eventually(t, p, func() bool { return reason(p, netv1.ConditionReady) == netv1.ReasonReady })
	})

	t.Run("two pairs get two connect ranges", func(t *testing.T) {
		ns := api.Namespace(t)
		api.Create(t, netapitest.Network(ns, "a", "10.1.0.0/16"), netapitest.Network(ns, "b", "10.2.0.0/16"), netapitest.Network(ns, "c", "10.3.0.0/16"))
		ab, ac := netapitest.NetworkPeering(ns, "ab", "a", "", "b"), netapitest.NetworkPeering(ns, "ac", "a", "", "c")
		api.Create(t, ab, ac)
		active(t, ab)
		active(t, ac)
		require.NotEqual(t, ab.Status.ConnectCIDR, ac.Status.ConnectCIDR)
	})

	t.Run("a range the peer adds later does not take another route", func(t *testing.T) {
		ns := api.Namespace(t)
		a, b, c := netapitest.Network(ns, "a", "10.1.0.0/16"), netapitest.Network(ns, "b", "10.2.0.0/16"), netapitest.Network(ns, "c", "10.3.0.0/16")
		ab, ac := netapitest.NetworkPeering(ns, "ab", "a", "", "b"), netapitest.NetworkPeering(ns, "ac", "a", "", "c")
		api.Create(t, a, b, c, ab, ac)
		active(t, ab)
		active(t, ac)

		require.NoError(t, api.Client.Get(ctx, client.ObjectKeyFromObject(b), b))
		b.Spec.CIDRs = append(b.Spec.CIDRs, "10.3.5.0/24", "10.1.0.128/25", "10.4.0.0/16")
		require.NoError(t, api.Client.Update(ctx, b))
		api.Eventually(t, ab, func() bool { return reason(ab, netv1.ConditionReady) == netv1.ReasonCIDROverlap })
		require.Equal(t, netv1.PeeringActive, ab.Status.Phase)
		require.Equal(t, []string{"10.2.0.0/16", "10.4.0.0/16"}, ab.Status.Routes)
		message := meta.FindStatusCondition(ab.Status.Conditions, netv1.ConditionReady).Message
		require.Contains(t, message, "10.3.5.0/24")
		require.Contains(t, message, "10.1.0.128/25")
	})

	t.Run("a refusal does not name the other peers of the peer", func(t *testing.T) {
		mine, theirs, third := api.Namespace(t), api.Namespace(t), api.Namespace(t)
		n, b := netapitest.Network(mine, "n", "10.5.0.0/16"), netapitest.Network(theirs, "b", "10.6.0.0/16")
		payroll := netapitest.Network(third, "payroll", "10.5.0.0/16")
		in, out := netapitest.NetworkPeering(theirs, "payroll", "b", third, "payroll"), netapitest.NetworkPeering(third, "p", "payroll", theirs, "b")
		api.Create(t, n, b, payroll, in, out)
		active(t, in)

		ask, accept := netapitest.NetworkPeering(mine, "p", "n", theirs, "b"), netapitest.NetworkPeering(theirs, "n", "b", mine, "n")
		api.Create(t, ask, accept)
		refused(t, ask, netv1.ReasonCIDROverlap)
		message := meta.FindStatusCondition(ask.Status.Conditions, netv1.ConditionAccepted).Message
		require.Contains(t, message, "10.5.0.0/16")
		require.NotContains(t, message, third)
		require.NotContains(t, message, "payroll")
	})

	t.Run("a deleted peer Network leaves no route in the status", func(t *testing.T) {
		left, right := api.Namespace(t), api.Namespace(t)
		n, other := netapitest.Network(left, "n", "10.1.0.0/16"), netapitest.Network(right, "n", "10.8.0.0/16")
		ask := netapitest.NetworkPeering(left, "p", "n", right, "n")
		api.Create(t, n, other, ask, netapitest.NetworkPeering(right, "p", "n", left, "n"))
		active(t, ask)
		connect := ask.Status.ConnectCIDR

		require.NoError(t, api.Client.Delete(ctx, other))
		api.Eventually(t, ask, func() bool { return reason(ask, netv1.ConditionReady) == netv1.ReasonRefNotFound })
		require.Empty(t, ask.Status.Phase)
		require.Empty(t, ask.Status.Routes)
		require.Equal(t, connect, ask.Status.ConnectCIDR)
	})

	t.Run("refusals", func(t *testing.T) {
		ns := api.Namespace(t)
		api.Create(t,
			netapitest.Network(ns, "a", "10.1.0.0/16"), netapitest.Network(ns, "b", "10.2.0.0/16"),
			netapitest.Network(ns, "inside-a", "10.1.128.0/24"), netapitest.Network(ns, "like-b", "10.2.0.0/16"))
		first := netapitest.NetworkPeering(ns, "first", "a", "", "b")
		api.Create(t, first)
		active(t, first)

		for name, tc := range map[string]struct{ network, peer, want string }{
			"itself":            {"a", "a", netv1.ReasonInvalid},
			"no own network":    {"ghost", "b", netv1.ReasonRefNotFound},
			"no peer network":   {"a", "ghost", netv1.ReasonRefNotFound},
			"overlapping sides": {"a", "inside-a", netv1.ReasonCIDROverlap},
			"a route twice":     {"a", "like-b", netv1.ReasonCIDROverlap},
		} {
			p := netapitest.NetworkPeering(ns, "x-"+tc.network+"-"+tc.peer, tc.network, "", tc.peer)
			api.Create(t, p)
			t.Log(name)
			refused(t, p, tc.want)
		}

		// Creation times have whole seconds, so the UID decides between two of the same one.
		again := netapitest.NetworkPeering(ns, "again", "a", "", "b")
		api.Create(t, again)
		var loser *netv1.NetworkPeering
		if netapi.Older(first, again) {
			loser = again
		} else {
			loser = first
		}
		refused(t, loser, netv1.ReasonConflict)
	})

	t.Run("a full range", func(t *testing.T) {
		cfg := netapi.DefaultConfig()
		cfg.PeeringRange = "100.99.0.0/30"
		f.SetConfig(cfg)
		defer f.SetConfig(netapi.DefaultConfig())
		ns := api.Namespace(t)
		api.Create(t, netapitest.Network(ns, "a", "10.1.0.0/16"), netapitest.Network(ns, "b", "10.2.0.0/16"), netapitest.Network(ns, "c", "10.3.0.0/16"))
		ab := netapitest.NetworkPeering(ns, "ab", "a", "", "b")
		api.Create(t, ab)
		active(t, ab)
		require.Equal(t, "100.99.0.0/30", ab.Status.ConnectCIDR)
		ac := netapitest.NetworkPeering(ns, "ac", "a", "", "c")
		api.Create(t, ac)
		refused(t, ac, netv1.ReasonAddressExhausted)
		require.NoError(t, api.Client.Delete(ctx, ab))
		active(t, ac)
		// The range is the only one, so it must be free again for the next run.
		require.NoError(t, api.Client.Delete(ctx, ac))
	})
}
