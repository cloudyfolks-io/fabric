package netconvert

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/all"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/elasticip"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/internetgateway"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/netapitest"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/program"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
)

func TestMain(m *testing.M) { netapitest.Main(m) }

// oldObjects creates the objects of testdata that are records or of a gone kind, and the
// namespaces. They go away with the test.
func oldObjects(t *testing.T, api *netapitest.API) []*unstructured.Unstructured {
	t.Helper()
	ctx := context.Background()
	objects, err := readObjects("testdata/dump")
	require.NoError(t, err)
	var out []*unstructured.Unstructured
	for _, o := range objects {
		switch {
		case o.GetKind() == "Namespace":
			err := api.Client.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: o.GetName(), Labels: o.GetLabels()}})
			require.NoError(t, client.IgnoreAlreadyExists(err))
		case o.GroupVersionKind().Group == "fabric.cloudyfolks.io" && o.GetDeletionTimestamp() == nil:
			create := o.DeepCopy()
			create.SetOwnerReferences(nil)
			require.NoError(t, api.Client.Create(ctx, create), "%s %s", o.GetKind(), o.GetName())
			t.Cleanup(func() {
				patch := client.RawPatch("application/merge-patch+json", []byte(`{"metadata":{"finalizers":null}}`))
				_ = api.Client.Patch(ctx, create.DeepCopy(), patch)
				_ = api.Client.Delete(ctx, create.DeepCopy())
			})
			out = append(out, create)
		}
	}
	return out
}

// accepted is the plan of testdata with every blocked finding accepted.
func accepted(t *testing.T, api *netapitest.API) *PlanFiles {
	t.Helper()
	first, _ := plan(t, Overrides{})
	var accept []string
	for _, f := range first.Report.Blocked {
		accept = append(accept, f.Object)
	}
	_, dir := plan(t, Overrides{Accept: accept})
	read, err := ReadPlan(dir)
	require.NoError(t, err)
	// The API server is that of the package: -count runs this again.
	t.Cleanup(func() {
		for _, o := range read.Objects {
			// This fixture runs without a controller to release converted translations.
			patch := client.RawPatch("application/merge-patch+json", []byte(`{"metadata":{"finalizers":null}}`))
			require.NoError(t, client.IgnoreNotFound(api.Client.Patch(context.Background(), o.DeepCopy(), patch)))
			require.NoError(t, client.IgnoreNotFound(api.Client.Delete(context.Background(), o.DeepCopy())))
		}
	})
	return read
}

func get(t *testing.T, api *netapitest.API, o *unstructured.Unstructured) (*unstructured.Unstructured, error) {
	t.Helper()
	have := &unstructured.Unstructured{}
	have.SetGroupVersionKind(o.GroupVersionKind())
	return have, api.Client.Get(context.Background(), client.ObjectKeyFromObject(o), have)
}

func TestApply(t *testing.T) {
	api := netapitest.Start(t)
	ctx := context.Background()
	oldObjects(t, api)
	p := accepted(t, api)

	_, err := Apply(ctx, api.Client, p, ApplyOptions{DryRun: true})
	require.NoError(t, err)
	_, err = get(t, api, p.Objects[0])
	require.True(t, apierrors.IsNotFound(err), "a dry run keeps nothing: %v", err)

	done, err := Apply(ctx, api.Client, p, ApplyOptions{})
	require.NoError(t, err)
	require.Equal(t, Applied{Created: len(p.Objects)}, done)
	for _, want := range p.Objects {
		have, err := get(t, api, want)
		require.NoError(t, err)
		require.Subset(t, have.GetFinalizers(), want.GetFinalizers())
		if want.GetKind() == "ElasticIP" {
			require.Contains(t, have.GetFinalizers(), netv1.Finalizer)
		}
		if status, ok := want.Object["status"]; ok {
			require.Equal(t, status, have.Object["status"], describeKind(want))
		}
	}

	done, err = Apply(ctx, api.Client, p, ApplyOptions{})
	require.NoError(t, err)
	require.Equal(t, Applied{Unchanged: len(p.Objects)}, done, "it runs again")
}

func TestConvertedGatewayKeepsItsAddressBeforeFirstLiveSync(t *testing.T) {
	api := netapitest.Start(t)
	ctx := context.Background()
	oldObjects(t, api)
	p := accepted(t, api)
	_, err := Apply(ctx, api.Client, p, ApplyOptions{})
	require.NoError(t, err)
	e := &netv1.ElasticIP{ObjectMeta: metav1.ObjectMeta{Name: "out-ip", Namespace: tenantA}}
	require.NoError(t, api.Client.Delete(ctx, e))
	f := netapitest.NewDeps(t)
	cfg := netapi.DefaultConfig()
	cfg.DryRun = true
	f.SetConfig(cfg)
	api.Run(t, f.Deps, elasticip.Setup)
	api.Eventually(t, e, func() bool {
		ready := meta.FindStatusCondition(e.Status.Conditions, netv1.ConditionReady)
		return ready != nil && ready.Reason == netv1.ReasonInUse
	})
	require.NotNil(t, e.DeletionTimestamp)
	require.Contains(t, e.Finalizers, netv1.Finalizer)
	require.Equal(t, []string{"203.0.113.21"}, e.Status.Addresses)
	require.Contains(t, e.Status.UsedBy, netv1.KindName{Kind: "InternetGateway", Name: "out-ip"})
}

func TestApplyRefusesMissingConversionFinalizers(t *testing.T) {
	for _, kind := range []string{"ElasticIP", "InternetGateway"} {
		t.Run(kind, func(t *testing.T) {
			api := netapitest.Start(t)
			ctx := context.Background()
			oldObjects(t, api)
			p := accepted(t, api)
			var existing *unstructured.Unstructured
			for _, o := range p.Objects {
				if o.GetKind() == kind && len(o.GetFinalizers()) != 0 {
					existing = o.DeepCopy()
					break
				}
			}
			require.NotNil(t, existing)
			existing.SetFinalizers(nil)
			delete(existing.Object, "status")
			require.NoError(t, api.Client.Create(ctx, existing))
			done, err := Apply(ctx, api.Client, p, ApplyOptions{})
			require.ErrorContains(t, err, "lacks its conversion finalizer")
			require.Equal(t, Applied{}, done)
		})
	}
}

func TestConvertedGatewayPreviewsSNATBeforeFirstLiveWrite(t *testing.T) {
	api := netapitest.Start(t)
	ctx := context.Background()
	oldObjects(t, api)
	p := accepted(t, api)
	_, err := Apply(ctx, api.Client, p, ApplyOptions{})
	require.NoError(t, err)
	f := netapitest.NewDeps(t)
	cfg := netapi.DefaultConfig()
	cfg.DryRun = true
	f.SetConfig(cfg)
	f.Deps.Program = program.New(f.OVN, f.Deps.Config)
	require.NoError(t, f.OVN.CreateLogicalRouter(mainVpc))
	require.NoError(t, f.OVN.CreateLogicalRouterPort(mainVpc, mainVpc+"-transit", "02:00:00:00:01:0a", []string{"192.168.77.10/24"}))
	require.NoError(t, f.OVN.AddNat(mainVpc, ovnnb.NATTypeSNAT, "203.0.113.21", "10.0.0.0/8", "", "", "", nil))
	api.Run(t, f.Deps, internetgateway.Setup)
	g := &netv1.InternetGateway{ObjectMeta: metav1.ObjectMeta{Name: "out-ip", Namespace: tenantA}}
	api.Eventually(t, g, func() bool {
		ready := meta.FindStatusCondition(g.Status.Conditions, netv1.ConditionReady)
		return ready != nil && ready.Reason == netv1.ReasonNotProgrammed
	})
	require.NotNil(t, g.Status.LegacySNAT)
	require.Contains(t, g.Status.LegacySNAT.Sources, "10.0.0.0/8")
	rows, err := f.OVN.ListNats(mainVpc, "", "", nil)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, "10.0.0.0/8", rows[0].LogicalIP)
	require.Empty(t, rows[0].ExternalIDs[netapi.OwnerKey])
}

// A run that stopped between an object and its status goes on.
func TestApplyCompletesAStatus(t *testing.T) {
	api := netapitest.Start(t)
	ctx := context.Background()
	oldObjects(t, api)
	p := accepted(t, api)
	half := p.Objects[0].DeepCopy()
	for _, o := range p.Objects {
		if _, ok := o.Object["status"]; ok {
			half = o.DeepCopy()
			break
		}
	}
	delete(half.Object, "status")
	require.NoError(t, api.Client.Create(ctx, half))

	done, err := Apply(ctx, api.Client, p, ApplyOptions{})
	require.NoError(t, err)
	require.Equal(t, Applied{Created: len(p.Objects) - 1, Completed: 1}, done)
}

// A controller may have written a status of its own onto an object whose claims are missing.
func TestApplyCompletesAStatusThatAnotherWriterStarted(t *testing.T) {
	api := netapitest.Start(t)
	ctx := context.Background()
	oldObjects(t, api)
	p := accepted(t, api)
	network := planned(t, p, "Network", "blue")
	half := network.DeepCopy()
	delete(half.Object, "status")
	require.NoError(t, api.Client.Create(ctx, half))
	half.Object["status"] = map[string]any{"conditions": []any{map[string]any{
		"type": "Ready", "status": "False", "reason": "Pending", "message": "", "lastTransitionTime": "2026-01-01T00:00:00Z",
	}}}
	require.NoError(t, api.Client.Status().Update(ctx, half))

	done, err := Apply(ctx, api.Client, p, ApplyOptions{})
	require.NoError(t, err)
	require.Equal(t, Applied{Created: len(p.Objects) - 1, Completed: 1}, done)
	have, err := get(t, api, network)
	require.NoError(t, err)
	status := have.Object["status"].(map[string]any)
	require.NotEmpty(t, status["conditions"], "what was there stays")
	for field, value := range network.Object["status"].(map[string]any) {
		require.Equal(t, value, status[field], field)
	}
}

func TestApplyRefusesAnotherStatusAndCreatesNothing(t *testing.T) {
	api := netapitest.Start(t)
	ctx := context.Background()
	oldObjects(t, api)
	p := accepted(t, api)
	other := planned(t, p, "Network", "blue").DeepCopy()
	delete(other.Object, "status")
	require.NoError(t, api.Client.Create(ctx, other))
	other.Object["status"] = map[string]any{"vrfID": int64(4999)}
	require.NoError(t, api.Client.Status().Update(ctx, other))

	done, err := Apply(ctx, api.Client, p, ApplyOptions{})
	require.ErrorContains(t, err, "Network platform/blue exists with another status.vrfID")
	require.Equal(t, Applied{}, done)
	_, err = get(t, api, p.Objects[0])
	require.True(t, apierrors.IsNotFound(err), "nothing is created: %v", err)
}

func planned(t *testing.T, p *PlanFiles, kind, name string) *unstructured.Unstructured {
	t.Helper()
	for _, o := range p.Objects {
		if o.GetKind() == kind && o.GetName() == name {
			return o
		}
	}
	require.Failf(t, "not in the plan", "%s %s", kind, name)
	return nil
}

func TestApplyRefusesAnObjectWithAnotherSpecAndCreatesNothing(t *testing.T) {
	api := netapitest.Start(t)
	ctx := context.Background()
	oldObjects(t, api)
	p := accepted(t, api)
	var network *unstructured.Unstructured
	for _, o := range p.Objects {
		if o.GetKind() == "Network" && o.GetName() == "blue" {
			network = o.DeepCopy()
		}
	}
	require.NotNil(t, network)
	require.NoError(t, unstructured.SetNestedStringSlice(network.Object, []string{"10.99.0.0/24"}, "spec", "cidrs"))
	delete(network.Object, "status")
	require.NoError(t, api.Client.Create(ctx, network))

	done, err := Apply(ctx, api.Client, p, ApplyOptions{})
	require.ErrorContains(t, err, "Network platform/blue")
	require.Equal(t, Applied{}, done)
	_, err = get(t, api, p.Objects[0])
	require.True(t, apierrors.IsNotFound(err), "nothing is created: %v", err)
}

func TestApplyRefusesABlockedPlan(t *testing.T) {
	_, dir := plan(t, Overrides{})
	p, err := ReadPlan(dir)
	require.NoError(t, err)
	_, err = Apply(context.Background(), nil, p, ApplyOptions{})
	require.ErrorContains(t, err, "blocked")
}

// The controllers adopt what runs: in dry run they change no record and delete nothing.
// Controllers that are not built yet do nothing.
func TestControllersInDryRunLeaveTheRecords(t *testing.T) {
	api := netapitest.Start(t)
	ctx := context.Background()
	records := oldObjects(t, api)
	p := accepted(t, api)
	_, err := Apply(ctx, api.Client, p, ApplyOptions{})
	require.NoError(t, err)

	f := netapitest.NewDeps(t)
	cfg := netapi.DefaultConfig()
	cfg.DryRun = true
	f.SetConfig(cfg)
	api.Run(t, f.Deps, func(mgr manager.Manager, d *netapi.Deps) error {
		_, err := all.Setup(mgr, d)
		return err
	})
	require.Never(t, func() bool {
		for _, record := range records {
			have, err := get(t, api, record)
			if err != nil || !equality.Semantic.DeepEqual(have.Object["spec"], record.Object["spec"]) {
				t.Logf("%s changed: %v %v", describeKind(record), err, have.Object["spec"])
				return true
			}
		}
		for _, want := range p.Objects {
			have, err := get(t, api, want)
			if err != nil || !have.GetDeletionTimestamp().IsZero() {
				return true
			}
		}
		return false
	}, 5*time.Second, 500*time.Millisecond)
}

func TestCleanup(t *testing.T) {
	api := netapitest.Start(t)
	ctx := context.Background()
	require.NoError(t, apiextensionsv1.AddToScheme(api.Scheme))
	var saved []apiextensionsv1.CustomResourceDefinition
	for _, resource := range GoneResources {
		crd := apiextensionsv1.CustomResourceDefinition{}
		if err := api.Client.Get(ctx, client.ObjectKey{Name: resource + ".fabric.cloudyfolks.io"}, &crd); err == nil {
			saved = append(saved, crd)
		}
	}
	require.NotEmpty(t, saved)
	t.Cleanup(func() {
		for _, crd := range saved {
			crd.ObjectMeta = metav1.ObjectMeta{Name: crd.Name, Annotations: crd.Annotations, Labels: crd.Labels}
			require.Eventually(t, func() bool {
				return client.IgnoreAlreadyExists(api.Client.Create(ctx, crd.DeepCopy())) == nil
			}, 30*time.Second, 200*time.Millisecond)
		}
	})

	eip := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "fabric.cloudyfolks.io/v1", "kind": "OvnEip",
		"metadata": map[string]any{"name": "cleanup-eip", "finalizers": []any{"fabric.cloudyfolks.io/fabric-controller"}},
		"spec":     map[string]any{"externalSubnet": "public"},
	}}
	require.NoError(t, api.Client.Create(ctx, eip))

	removed, err := Cleanup(ctx, api.Client, false)
	require.NoError(t, err)
	require.Contains(t, removed, Removed{CRD: "ovn-eips.fabric.cloudyfolks.io", Objects: 1})
	have, err := get(t, api, eip)
	require.NoError(t, err)
	require.NotEmpty(t, have.GetFinalizers(), "a list removes nothing")

	removed, err = Cleanup(ctx, api.Client, true)
	require.NoError(t, err)
	require.Len(t, removed, len(saved))
	for _, crd := range saved {
		require.Eventually(t, func() bool {
			return apierrors.IsNotFound(api.Client.Get(ctx, client.ObjectKey{Name: crd.Name}, &apiextensionsv1.CustomResourceDefinition{}))
		}, 30*time.Second, 200*time.Millisecond, "%s stays", crd.Name)
	}
	// A CRD that stays, stays.
	require.NoError(t, api.Client.Get(ctx, client.ObjectKey{Name: "subnets.fabric.cloudyfolks.io"}, &apiextensionsv1.CustomResourceDefinition{}))

	removed, err = Cleanup(ctx, api.Client, true)
	require.NoError(t, err)
	require.Empty(t, removed, "it runs again")
}
