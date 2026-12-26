package dnszone_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/dnszone"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/netapitest"
)

func TestMain(m *testing.M) { netapitest.Main(m) }

type env struct {
	*netapitest.API
	f  *netapitest.Fixture
	ns string
}

func start(t *testing.T) env {
	t.Helper()
	api := netapitest.Start(t)
	e := env{API: api, f: netapitest.NewDeps(t), ns: api.Namespace(t)}
	api.Run(t, e.f.Deps, dnszone.Setup)
	return e
}

// network creates a Network and, unless vpc is empty, the status that its controller writes.
func (e env) network(t *testing.T, ns, name, vpc, from string) *netv1.Network {
	t.Helper()
	n := netapitest.Network(ns, name, "10.0.0.0/16")
	n.Spec.AllowedNamespaces.From = from
	e.Create(t, n)
	if vpc != "" {
		n.Status.OVNName = vpc
		require.NoError(t, e.Client.Status().Update(context.Background(), n))
	}
	return n
}

func (e env) subnet(t *testing.T, name, networkNS, network string, zones ...string) *netv1.Subnet {
	t.Helper()
	s := netapitest.Subnet(e.ns, name, network, "10.0.1.0/24")
	s.Spec.NetworkRef.Namespace = networkNS
	for _, z := range zones {
		s.Spec.DNSZoneRefs = append(s.Spec.DNSZoneRefs, netv1.LocalRef{Name: z})
	}
	e.Create(t, s)
	return s
}

func (e env) zone(t *testing.T, name, domain string, records ...netv1.DNSRecord) *netv1.DNSZone {
	t.Helper()
	z := netapitest.DNSZone(e.ns, name, domain)
	z.Spec.Records = records
	e.Create(t, z)
	return z
}

func record(name string, ips ...string) netv1.DNSRecord { return netv1.DNSRecord{Name: name, IPs: ips} }

// records are the engine records that belong to the zone, by Vpc.
func (e env) records(t *testing.T, zone string) map[string]fabricv1.DNSZone {
	t.Helper()
	var list fabricv1.DNSZoneList
	require.NoError(t, e.Client.List(context.Background(), &list, client.MatchingLabels{
		netv1.LabelOwnerKind: "DNSZone", netv1.LabelOwnerNamespace: e.ns, netv1.LabelOwnerName: zone,
	}))
	out := map[string]fabricv1.DNSZone{}
	for _, r := range list.Items {
		out[r.Spec.Vpc] = r
	}
	require.Len(t, out, len(list.Items), "one record per Vpc: %+v", list.Items)
	return out
}

func (e env) waitRecords(t *testing.T, zone string, vpcs ...string) map[string]fabricv1.DNSZone {
	t.Helper()
	var got map[string]fabricv1.DNSZone
	require.Eventually(t, func() bool {
		got = e.records(t, zone)
		if len(got) != len(vpcs) {
			return false
		}
		for _, vpc := range vpcs {
			if _, ok := got[vpc]; !ok {
				return false
			}
		}
		return true
	}, 10*time.Second, 50*time.Millisecond, "records of %s: want Vpcs %v, got %+v", zone, vpcs, got)
	return got
}

// program does what the engine does when it has written the records to OVN.
func (e env) program(t *testing.T, records map[string]fabricv1.DNSZone) {
	t.Helper()
	for _, r := range records {
		r.Status.Conditions = []fabricv1.Condition{{Type: "Ready", Status: "True", Reason: "Reconciled", LastUpdateTime: metav1.Now(), LastTransitionTime: metav1.Now()}}
		require.NoError(t, e.Client.Status().Update(context.Background(), &r))
	}
}

func (e env) waitCondition(t *testing.T, z *netv1.DNSZone, conditionType string, status metav1.ConditionStatus, reason string) {
	t.Helper()
	e.Eventually(t, z, func() bool {
		c := meta.FindStatusCondition(z.Status.Conditions, conditionType)
		return c != nil && c.Status == status && c.Reason == reason && c.ObservedGeneration == z.Generation
	})
}

func (e env) update(t *testing.T, obj client.Object, change func()) {
	t.Helper()
	require.Eventually(t, func() bool {
		if e.Client.Get(context.Background(), client.ObjectKeyFromObject(obj), obj) != nil {
			return false
		}
		change()
		return e.Client.Update(context.Background(), obj) == nil
	}, 10*time.Second, 50*time.Millisecond)
}

func TestRecordPerNetwork(t *testing.T) {
	e := start(t)
	e.network(t, e.ns, "a", e.ns+"-a", "")
	e.network(t, e.ns, "b", e.ns+"-b", "")
	z := e.zone(t, "z", "z.test", record("db", "10.0.1.5"), record("@", "10.0.1.6"))
	e.subnet(t, "s1", "", "a", "z")
	e.subnet(t, "s2", "", "a", "z")
	s3 := e.subnet(t, "s3", "", "b", "z")

	got := e.waitRecords(t, "z", e.ns+"-a", e.ns+"-b")
	require.Equal(t, []fabricv1.DNSZoneRecord{
		{Name: "db.z.test", IPs: []string{"10.0.1.5"}},
		{Name: "z.test", IPs: []string{"10.0.1.6"}},
	}, got[e.ns+"-a"].Spec.Records)
	require.Equal(t, string(z.UID), got[e.ns+"-a"].Labels[netv1.LabelOwnerUID])
	e.waitCondition(t, z, netv1.ConditionAccepted, metav1.ConditionTrue, netv1.ReasonAccepted)
	e.waitCondition(t, z, netv1.ConditionReady, metav1.ConditionFalse, netv1.ReasonNotProgrammed)
	e.program(t, got)
	e.waitCondition(t, z, netv1.ConditionReady, metav1.ConditionTrue, netv1.ReasonReady)

	e.update(t, z, func() { z.Spec.Records = []netv1.DNSRecord{record("web", "10.0.1.7")} })
	require.Eventually(t, func() bool {
		r := e.records(t, "z")[e.ns+"-b"]
		return len(r.Spec.Records) == 1 && r.Spec.Records[0].Name == "web.z.test"
	}, 10*time.Second, 50*time.Millisecond)

	e.update(t, s3, func() { s3.Spec.DNSZoneRefs = nil })
	e.waitRecords(t, "z", e.ns+"-a")

	require.NoError(t, e.Client.Delete(context.Background(), z))
	require.Eventually(t, func() bool {
		return k8serrors.IsNotFound(e.Client.Get(context.Background(), client.ObjectKeyFromObject(z), z))
	}, 10*time.Second, 50*time.Millisecond)
	require.Empty(t, e.records(t, "z"))
}

func TestNotAttachedAndNetworkWithoutVpc(t *testing.T) {
	e := start(t)
	z := e.zone(t, "z", "z.test")
	e.waitCondition(t, z, netv1.ConditionReady, metav1.ConditionFalse, netv1.ReasonPending)

	n := e.network(t, e.ns, "a", "", "")
	e.subnet(t, "s", "", "a", "z")
	e.Eventually(t, z, func() bool {
		c := meta.FindStatusCondition(z.Status.Conditions, netv1.ConditionReady)
		return c != nil && c.Message == "waiting for Network "+e.ns+"/a"
	})
	require.Empty(t, e.records(t, "z"))

	e.update(t, n, func() {})
	n.Status.OVNName = e.ns + "-a"
	require.NoError(t, e.Client.Status().Update(context.Background(), n))
	e.waitRecords(t, "z", e.ns+"-a")
}

func TestNetworkOfAnotherNamespace(t *testing.T) {
	e := start(t)
	other := e.Namespace(t)
	// Pods of the namespace may attach, which gives its zones no say in the Network.
	e.network(t, other, "shared", e.ns+"-shared", netv1.NamespacesFromAll)
	z := e.zone(t, "z", "z.test")
	e.subnet(t, "s", other, "shared", "z")
	e.waitCondition(t, z, netv1.ConditionReady, metav1.ConditionFalse, netv1.ReasonNotPermitted)
	require.Empty(t, e.records(t, "z"))

	e.network(t, e.ns, "own", e.ns+"-own", "")
	e.subnet(t, "s2", "", "own", "z")
	e.program(t, e.waitRecords(t, "z", e.ns+"-own"))
	e.waitCondition(t, z, netv1.ConditionReady, metav1.ConditionFalse, netv1.ReasonNotPermitted)
}

func TestNetworkWithoutVpcKeepsOnlyItsRecord(t *testing.T) {
	e := start(t)
	vpcA, vpcB := netv1.NetworkRecordName(e.ns, "a"), netv1.NetworkRecordName(e.ns, "b")
	e.network(t, e.ns, "a", vpcA, "")
	b := e.network(t, e.ns, "b", vpcB, "")
	z := e.zone(t, "z", "z.test", record("db", "10.0.1.5"))
	s1 := e.subnet(t, "s1", "", "a", "z")
	e.subnet(t, "s2", "", "b", "z")
	before := e.waitRecords(t, "z", vpcA, vpcB)

	// As after a restore, and beside it a Network that never gets a Vpc.
	e.update(t, b, func() {})
	b.Status.OVNName = ""
	require.NoError(t, e.Client.Status().Update(context.Background(), b))
	e.network(t, e.ns, "never", "", "")
	e.subnet(t, "s3", "", "never", "z")
	e.Eventually(t, z, func() bool {
		c := meta.FindStatusCondition(z.Status.Conditions, netv1.ConditionReady)
		return c != nil && c.Reason == netv1.ReasonPending
	})

	e.update(t, s1, func() { s1.Spec.DNSZoneRefs = nil })
	got := e.waitRecords(t, "z", vpcB)
	require.Equal(t, before[vpcB].UID, got[vpcB].UID)
}

func TestAdoptRecord(t *testing.T) {
	e := start(t)
	old := &fabricv1.DNSZone{
		ObjectMeta: metav1.ObjectMeta{Name: e.ns + "-old"},
		Spec:       fabricv1.DNSZoneSpec{Vpc: e.ns + "-a", Records: []fabricv1.DNSZoneRecord{{Name: "db.z.test", IPs: []string{"10.0.1.5"}}}},
	}
	e.Create(t, old)
	e.network(t, e.ns, "a", e.ns+"-a", "")
	e.network(t, e.ns, "b", e.ns+"-b", "")
	z := netapitest.DNSZone(e.ns, "z", "z.test")
	z.Annotations = map[string]string{netv1.AnnotationRecordName: old.Name}
	z.Spec.Records = []netv1.DNSRecord{record("db", "10.0.1.5")}
	e.Create(t, z)
	e.subnet(t, "s1", "", "a", "z")
	e.subnet(t, "s2", "", "b", "z")

	got := e.waitRecords(t, "z", e.ns+"-a", e.ns+"-b")
	require.Equal(t, old.Name, got[e.ns+"-a"].Name)
	require.Equal(t, old.UID, got[e.ns+"-a"].UID)
	require.NotEqual(t, old.Name, got[e.ns+"-b"].Name)

	// The record still has the names that its old writer owns.
	e.update(t, z, func() { z.Spec.Records = nil })
	require.Eventually(t, func() bool {
		return len(e.records(t, "z")[e.ns+"-a"].Spec.Records) == 0
	}, 10*time.Second, 50*time.Millisecond)
}

func TestRecordOfAnotherZone(t *testing.T) {
	e := start(t)
	e.network(t, e.ns, "a", e.ns+"-a", "")
	first := e.zone(t, "first", "z.test", record("db", "10.0.1.5"))
	e.subnet(t, "s", "", "a", "first", "second")
	taken := e.waitRecords(t, "first", e.ns+"-a")[e.ns+"-a"]

	second := netapitest.DNSZone(e.ns, "second", "other.test")
	second.Annotations = map[string]string{netv1.AnnotationRecordName: taken.Name}
	e.Create(t, second)
	e.waitCondition(t, second, netv1.ConditionAccepted, metav1.ConditionFalse, netv1.ReasonConflict)
	require.Equal(t, string(first.UID), e.records(t, "first")[e.ns+"-a"].Labels[netv1.LabelOwnerUID])
	require.Empty(t, e.records(t, "second"))

	require.NoError(t, e.Client.Delete(context.Background(), first))
	e.waitRecords(t, "second", e.ns+"-a")
}

func TestRefusedRecordDoesNotKeepADroppedOne(t *testing.T) {
	e := start(t)
	e.network(t, e.ns, "a", e.ns+"-a", "")
	e.network(t, e.ns, "b", e.ns+"-b", "")
	e.zone(t, "first", "z.test", record("db", "10.0.1.5"))
	e.subnet(t, "s1", "", "a", "first")
	taken := e.waitRecords(t, "first", e.ns+"-a")[e.ns+"-a"]
	second := e.zone(t, "second", "other.test")
	s2 := e.subnet(t, "s2", "", "b", "second")
	e.waitRecords(t, "second", e.ns+"-b")

	e.update(t, second, func() { second.Annotations = map[string]string{netv1.AnnotationRecordName: taken.Name} })
	e.subnet(t, "s3", "", "a", "second")
	e.waitCondition(t, second, netv1.ConditionAccepted, metav1.ConditionFalse, netv1.ReasonConflict)
	e.update(t, s2, func() { s2.Spec.DNSZoneRefs = nil })
	e.waitRecords(t, "second")
}

func TestNameOutsideTheZone(t *testing.T) {
	e := start(t)
	e.network(t, e.ns, "a", e.ns+"-a", "")
	z := e.zone(t, "z", "z.test", record("db", "10.0.1.5"))
	e.subnet(t, "s", "", "a", "z")
	e.waitRecords(t, "z", e.ns+"-a")

	e.update(t, z, func() { z.Spec.Records = append(z.Spec.Records, record("db.other.test", "10.0.1.6")) })
	e.waitCondition(t, z, netv1.ConditionAccepted, metav1.ConditionFalse, netv1.ReasonInvalid)
	require.Len(t, e.records(t, "z")[e.ns+"-a"].Spec.Records, 1, "the last good records stay")
}

func TestDryRun(t *testing.T) {
	api := netapitest.Start(t)
	e := env{API: api, f: netapitest.NewDeps(t), ns: api.Namespace(t)}
	cfg := e.f.Deps.Config()
	cfg.DryRun = true
	e.f.SetConfig(cfg)
	api.Run(t, e.f.Deps, dnszone.Setup)

	e.network(t, e.ns, "a", e.ns+"-a", "")
	z := e.zone(t, "z", "z.test", record("db", "10.0.1.5"))
	e.subnet(t, "s", "", "a", "z")
	e.Eventually(t, z, func() bool {
		c := meta.FindStatusCondition(z.Status.Conditions, netv1.ConditionReady)
		return c != nil && c.Reason == netv1.ReasonPending && c.Message == "dry run: 1 records to write, 0 to delete"
	})
	require.Empty(t, e.records(t, "z"))
	require.Empty(t, z.Finalizers)
}
