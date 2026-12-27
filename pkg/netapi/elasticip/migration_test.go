package elasticip

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/netapitest"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/program"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
)

func TestConvertedFloatingIP(t *testing.T) {
	const (
		external = "192.0.2.10"
		logical  = "10.0.1.20"
		manual   = "192.0.2.99"
	)
	for _, step := range []string{"adopt", "retarget", "remove target", "delete before sync", "pending then delete", "Pod before switch adoption", "missing Pod"} {
		t.Run(step, func(t *testing.T) {
			ctx := context.Background()
			w := newWorld(t)
			w.f.Deps.Program = program.New(w.f.OVN, w.f.Deps.Config)
			eip := netapitest.ElasticIP(w.ns, "web")
			eip.Spec.ExternalNetworkRef = &netv1.LocalRef{Name: w.extnet}
			eip.Spec.Address = external
			eip.Spec.Target = &netv1.WorkloadRef{Kind: netv1.WorkloadAddress, Address: logical, SubnetRef: &netv1.LocalRef{Name: "s"}}
			if step == "Pod before switch adoption" || step == "missing Pod" {
				eip.Spec.Target = &netv1.WorkloadRef{Kind: netv1.WorkloadPod, Name: "web", SubnetRef: &netv1.LocalRef{Name: "s"}}
				if step == "Pod before switch adoption" {
					w.pod("web", logical)
				}
			}
			eip.Finalizers = []string{netv1.Finalizer}
			w.api.Create(t, eip)
			eip.Status.Addresses = []string{external}
			eip.Status.ExternalNetwork = w.extnet
			eip.Status.LegacyFIP = &netv1.LegacyFIP{Router: w.network, ExternalIP: external, LogicalIP: logical}
			require.NoError(t, w.api.Client.Status().Update(ctx, eip))
			key := client.ObjectKeyFromObject(eip)
			for address, internal := range map[string]string{external: logical, manual: "10.0.1.99"} {
				require.NoError(t, w.f.OVN.AddNat(w.network, ovnnb.NATTypeDNATAndSNAT, address, internal, "", "", "", nil))
			}
			rows := func() map[string]ovnnb.NAT {
				all, err := w.f.OVN.ListNats(w.network, "", "", nil)
				require.NoError(t, err)
				out := map[string]ovnnb.NAT{}
				for _, row := range all {
					out[row.ExternalIP] = *row
				}
				require.Len(t, out, len(all))
				return out
			}
			before := rows()
			var adopt func()
			switch step {
			case "retarget":
				eip.Spec.Target.Address = "10.0.1.21"
				require.NoError(t, w.api.Client.Update(ctx, eip))
			case "remove target":
				eip.Spec.Target = nil
				require.NoError(t, w.api.Client.Update(ctx, eip))
			case "delete before sync":
				require.NoError(t, w.api.Client.Delete(ctx, eip))
			case "pending then delete", "Pod before switch adoption":
				record := &fabricv1.Subnet{}
				require.NoError(t, w.api.Client.Get(ctx, client.ObjectKey{Name: w.record}, record))
				labels := record.Labels
				record.Labels = nil
				require.NoError(t, w.api.Client.Update(ctx, record))
				adopt = func() {
					record.Labels = labels
					require.NoError(t, w.api.Client.Update(ctx, record))
				}
			}
			cfg := netapi.DefaultConfig()
			cfg.DryRun = true
			w.f.SetConfig(cfg)
			w.reconcile(eip)
			require.Contains(t, eip.Finalizers, netv1.Finalizer)
			require.NotNil(t, eip.Status.LegacyFIP)
			require.Equal(t, before, rows())
			w.f.SetConfig(netapi.DefaultConfig())
			w.reconcile(eip)
			switch step {
			case "adopt", "retarget":
				requireReady(t, eip)
				require.Nil(t, eip.Status.LegacyFIP)
				row := rows()[external]
				require.Equal(t, before[external].UUID, row.UUID)
				require.Equal(t, eip.Spec.Target.Address, row.LogicalIP)
				require.Equal(t, w.owner(eip).Value(netapi.WriterProgram), row.ExternalIDs[netapi.OwnerKey])
			case "remove target", "missing Pod":
				require.Nil(t, eip.Status.LegacyFIP)
				require.NotContains(t, rows(), external)
			case "pending then delete", "Pod before switch adoption":
				requireCondition(t, eip, netv1.ConditionReady, netv1.ReasonPending)
				require.NotNil(t, eip.Status.LegacyFIP)
				require.Equal(t, before, rows())
				if step == "Pod before switch adoption" {
					adopt()
					w.reconcile(eip)
					requireReady(t, eip)
					require.Nil(t, eip.Status.LegacyFIP)
					require.Equal(t, before[external].UUID, rows()[external].UUID)
					require.Equal(t, w.owner(eip).Value(netapi.WriterProgram), rows()[external].ExternalIDs[netapi.OwnerKey])
				}
			}
			if step != "delete before sync" {
				require.NoError(t, w.api.Client.Delete(ctx, eip))
				w.reconcile(eip)
			}
			require.True(t, apierrors.IsNotFound(w.api.Client.Get(ctx, key, &netv1.ElasticIP{})))
			require.Equal(t, map[string]ovnnb.NAT{manual: before[manual]}, rows())
			_, held := w.f.Addresses.Held(w.pool, claimKey(eip))
			require.False(t, held)
		})
	}
}
