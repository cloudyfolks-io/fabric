package internetgateway

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/netapitest"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/program"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
)

func TestConvertedGatewayRetiresOnlyItsOriginalSNATs(t *testing.T) {
	const (
		address = "192.0.2.10"
		broad   = "10.0.0.0/8"
		narrow  = "10.1.0.0/24"
		manual  = "10.2.0.0/24"
	)
	for _, step := range []string{"apply", "delete before first sync", "refused", "original pending", "edited before sync"} {
		t.Run(step, func(t *testing.T) {
			ctx := context.Background()
			api, f := netapitest.Start(t), netapitest.NewDeps(t)
			ns := api.Namespace(t)
			// A reload immediately after reading the mode cannot make OVN
			// and the status/finalizer take different decisions.
			reads := 0
			f.Deps.Config = func() netapi.Config {
				reads++
				cfg := netapi.DefaultConfig()
				cfg.DryRun = reads == 1
				return cfg
			}
			f.Deps.Program = program.New(f.OVN, f.Deps.Config)
			r := reconciler{client: api.Client, deps: f.Deps}
			require.NoError(t, f.OVN.CreateLogicalRouter(ns))
			require.NoError(t, f.OVN.CreateLogicalRouterPort(ns, ns+"-"+ns, "00:00:5e:00:53:01", []string{"192.0.2.2/24"}))
			var options map[string]string
			if step == "delete before first sync" {
				// Both rows have the lr-nat-add default. The finalizer may
				// withdraw only the source recorded by the converter.
				options = map[string]string{"stateless": "false"}
			}
			for _, source := range []string{broad, manual} {
				require.NoError(t, f.OVN.AddNat(ns, ovnnb.NATTypeSNAT, address, source, "", "", "", options))
			}
			rows := func() map[string]string {
				all, err := f.OVN.ListNats(ns, "", "", nil)
				require.NoError(t, err)
				got := map[string]string{}
				for _, row := range all {
					require.Equal(t, address, row.ExternalIP)
					got[row.LogicalIP] = row.ExternalIDs[netapi.OwnerKey]
				}
				return got
			}
			g := netapitest.InternetGateway(ns, "out", "net", "nat")
			g.Finalizers = []string{netv1.Finalizer}
			api.Create(t, g)
			g.Status.Address = address
			g.Status.LegacySNAT = &netv1.LegacySNAT{Router: ns, Sources: []string{broad}}
			require.NoError(t, api.Client.Status().Update(ctx, g))
			key := client.ObjectKeyFromObject(g)
			reconcile := func() ctrl.Result {
				result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
				require.NoError(t, err)
				return result
			}
			switch step {
			case "apply":
				n := netapitest.Network(ns, "net", narrow)
				e := netapitest.ElasticIP(ns, "nat")
				x := netapitest.ExternalNetwork(ns, "p", "192.0.2.0/24", "192.0.2.1")
				api.Create(t, n, e, x)
				n.Status.OVNName, n.Status.AcceptedCIDRs = ns, []string{narrow}
				e.Status.ExternalNetwork, e.Status.Addresses = ns, []string{address}
				x.Status.OVNName = ns
				for _, obj := range []client.Object{n, e, x} {
					require.NoError(t, api.Client.Status().Update(ctx, obj))
				}
			case "delete before first sync":
				require.NoError(t, api.Client.Delete(ctx, g))
			case "refused":
				// The referenced Network is missing.
			case "original pending", "edited before sync":
				n := netapitest.Network(ns, "net", narrow)
				s := netapitest.Subnet(ns, "pending", "net", narrow)
				e := netapitest.ElasticIP(ns, "nat")
				api.Create(t, n, s, e)
				if step == "edited before sync" {
					g.Spec.SubnetRefs = []netv1.LocalRef{{Name: s.Name}}
					require.NoError(t, api.Client.Update(ctx, g))
					require.Greater(t, g.Generation, int64(1))
				}
				require.Zero(t, g.Status.ObservedGeneration)
			}
			requeue := dryRunRequeue
			if step == "edited before sync" || step == "original pending" {
				requeue = pendingRequeue
			}
			require.Equal(t, requeue, reconcile().RequeueAfter)
			require.Equal(t, 1, reads)
			require.NoError(t, api.Client.Get(ctx, key, g))
			require.Contains(t, g.Finalizers, netv1.Finalizer)
			require.NotNil(t, g.Status.LegacySNAT)
			require.Equal(t, address, g.Status.Address)
			require.Equal(t, map[string]string{broad: "", manual: ""}, rows())
			reconcile()
			require.Equal(t, 2, reads)
			if step != "delete before first sync" {
				require.NoError(t, api.Client.Get(ctx, key, g))
				switch step {
				case "original pending":
					require.NotNil(t, g.Status.LegacySNAT)
					require.Equal(t, address, g.Status.Address)
					require.Equal(t, map[string]string{broad: "", manual: ""}, rows())
				case "apply":
					require.Nil(t, g.Status.LegacySNAT)
					o := netapi.Owner{Kind: kind, Name: g.Name, Namespace: ns, UID: g.UID}
					require.Equal(t, map[string]string{narrow: o.Value(netapi.WriterProgram), manual: ""}, rows())
				default:
					require.Nil(t, g.Status.LegacySNAT)
					require.Empty(t, g.Status.Address)
					require.Equal(t, map[string]string{manual: ""}, rows())
				}
				require.NoError(t, api.Client.Delete(ctx, g))
				reconcile()
			}
			require.True(t, apierrors.IsNotFound(api.Client.Get(ctx, key, g)))
			require.Equal(t, map[string]string{manual: ""}, rows())
		})
	}
}
