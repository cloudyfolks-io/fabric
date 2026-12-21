package ovnmonitor

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"

	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnsb"
)

func refreshFixture(t *testing.T) (*Exporter, *prometheus.Registry) {
	t.Helper()
	reset := func() {
		dbMetrics.Reset()
		clusterMetrics.Reset()
	}
	reset()
	t.Cleanup(reset)
	e := NewExporter(&Configuration{PollInterval: 30, PollTimeout: 5, DatabaseNorthboundFileDataPath: "nb.db"})
	e.Client.System.Hostname = "monitor"
	r := prometheus.NewPedanticRegistry()
	r.MustRegister(dbMetrics, clusterMetrics)
	return e, r
}

type gaugeReading struct {
	labels prometheus.Labels
	value  float64
}

type gaugeSnapshot map[string]map[string]gaugeReading

// Inspect the exported series without creating absent labels via WithLabelValues.
func gatherGauges(r *prometheus.Registry) (gaugeSnapshot, error) {
	families, err := r.Gather()
	if err != nil {
		return nil, err
	}
	got := gaugeSnapshot{}
	for _, family := range families {
		name := family.GetName()
		got[name] = map[string]gaugeReading{}
		for _, m := range family.Metric {
			labels := prometheus.Labels{}
			for _, label := range m.Label {
				labels[label.GetName()] = label.GetValue()
			}
			db := labels["db_name"]
			if _, found := got[name][db]; found {
				return nil, fmt.Errorf("multiple %s series for %s", name, db)
			}
			got[name][db] = gaugeReading{labels, m.GetGauge().GetValue()}
		}
	}
	return got, nil
}

func scrapeGauges(t *testing.T, r *prometheus.Registry) gaugeSnapshot {
	t.Helper()
	got, err := gatherGauges(r)
	require.NoError(t, err)
	return got
}

// The fake reader stays blocked until a full scrape returns. The timeout only
// guards against a regression that holds the collector lock across a read.
func checkBlockedPoll(t *testing.T, r *prometheus.Registry, poll func(block func())) {
	t.Helper()
	before := scrapeGauges(t, r)
	require.NotEmpty(t, before)
	entered, release, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(finished)
		poll(func() {
			close(entered)
			<-release
		})
	}()
	defer func() {
		close(release)
		<-finished
	}()
	select {
	case <-entered:
	case <-finished:
		t.Fatal("poll skipped the blocked reader")
	}

	var during gaugeSnapshot
	var err error
	scraped := make(chan struct{})
	go func() {
		during, err = gatherGauges(r)
		close(scraped)
	}()
	select {
	case <-scraped:
		require.NoError(t, err)
		require.Equal(t, before, during)
	case <-time.After(5 * time.Second):
		t.Fatal("scrape blocked on the in-flight poll")
	}
}

func healthyRead(string) (bool, error) { return true, nil }

func TestScrapedGaugesSurviveRefresh(t *testing.T) {
	e, r := refreshFixture(t)
	e.exportOvnDBStatusGauge(healthyRead)
	scraped := make(chan prometheus.Metric, 2)
	dbMetrics.Collect(scraped)
	require.Len(t, scraped, 2)
	close(scraped)
	e.exportOvnDBStatusGauge(func(db string) (bool, error) {
		return db != ovnsb.DatabaseName, nil
	})
	require.Equal(t, float64(0), scrapeGauges(t, r)["kube_ovn_db_status"][ovnsb.DatabaseName].value)
	// Prometheus can still be encoding the first scrape after a new poll.
	for sample := range scraped {
		require.Equal(t, float64(1), testutil.ToFloat64(sample.(prometheus.Gauge)))
	}
}

func TestDBStatusRefresh(t *testing.T) {
	e, r := refreshFixture(t)
	const nb, sb = ovnnb.DatabaseName, ovnsb.DatabaseName
	check := func(want map[string]float64) {
		t.Helper()
		got := scrapeGauges(t, r)["kube_ovn_db_status"]
		require.Len(t, got, len(want))
		for db, value := range want {
			require.Equal(t, gaugeReading{prometheus.Labels{"hostname": "monitor", "db_name": db}, value}, got[db])
		}
	}
	e.exportOvnDBStatusGauge(healthyRead)
	check(map[string]float64{nb: 1, sb: 1})
	checkBlockedPoll(t, r, func(block func()) {
		e.exportOvnDBStatusGauge(func(db string) (bool, error) {
			if db == sb {
				block()
				return false, nil
			}
			return true, nil
		})
	})
	check(map[string]float64{nb: 1, sb: 0})

	type result struct {
		healthy bool
		err     error
	}
	up, down := result{healthy: true}, result{}
	missing := result{err: errors.New("status unavailable")}
	poll := func(north, south result, want map[string]float64) {
		t.Helper()
		results := map[string]result{nb: north, sb: south}
		var reads []string
		e.exportOvnDBStatusGauge(func(db string) (bool, error) {
			reads = append(reads, db)
			return results[db].healthy, results[db].err
		})
		require.ElementsMatch(t, []string{nb, sb}, reads)
		check(want)
	}

	// Each successful read must survive an error on the other database,
	// including a genuine zero. Failed reads must not retain old samples.
	healthy := map[string]float64{nb: 1, sb: 1}
	unhealthy := map[string]float64{nb: 0, sb: 0}
	poll(down, up, map[string]float64{nb: 0, sb: 1})
	poll(up, down, map[string]float64{nb: 1, sb: 0})
	poll(missing, up, map[string]float64{sb: 1})
	poll(up, missing, map[string]float64{nb: 1})
	poll(missing, down, map[string]float64{sb: 0})
	poll(down, missing, map[string]float64{nb: 0})
	poll(up, up, healthy)
	poll(missing, missing, nil)
	poll(up, up, healthy)

	// Neither intermittent nor consecutive failures change the behavior
	// of polling after the former six-failure threshold.
	for range 7 {
		poll(down, down, unhealthy)
		poll(up, up, healthy)
	}
	for range 7 {
		poll(down, down, unhealthy)
	}
	poll(up, up, healthy)
}

func TestClusterRefresh(t *testing.T) {
	e, r := refreshFixture(t)
	const nb, sb = ovnnb.DatabaseName, ovnsb.DatabaseName
	member := func(db string) (*OVNDBClusterStatus, error) {
		return &OVNDBClusterStatus{sid: db, cid: "cluster", role: "leader", status: "cluster member", leader: "self", term: 7}, nil
	}
	e.exportOvnClusterMetrics(healthyRead, member)
	got := scrapeGauges(t, r)
	require.Equal(t, float64(1), got["kube_ovn_cluster_enabled"]["nb.db"].value)
	for _, db := range []string{nb, sb} {
		require.Equal(t, "leader", got["kube_ovn_cluster_role"][db].labels["server_role"])
		require.Equal(t, float64(1), got["kube_ovn_cluster_leader_self"][db].value)
	}
	checkBlockedPoll(t, r, func(block func()) {
		e.exportOvnClusterMetrics(healthyRead, func(db string) (*OVNDBClusterStatus, error) {
			if db == sb {
				block()
			}
			return &OVNDBClusterStatus{sid: "new-" + db, cid: "new", role: "follower", status: "joining", term: 8}, nil
		})
	})
	got = scrapeGauges(t, r)
	for name, readings := range got {
		if name == "kube_ovn_cluster_enabled" {
			continue
		}
		require.Len(t, readings, 2, name)
		for _, db := range []string{nb, sb} {
			require.Equal(t, "new-"+db, readings[db].labels["server_id"], name)
			require.Equal(t, "new", readings[db].labels["cluster_id"], name)
		}
	}
	for _, db := range []string{nb, sb} {
		require.Equal(t, "follower", got["kube_ovn_cluster_role"][db].labels["server_role"])
		require.Equal(t, "joining", got["kube_ovn_cluster_status"][db].labels["server_status"])
		require.Equal(t, float64(8), got["kube_ovn_cluster_term"][db].value)
		require.Equal(t, float64(0), got["kube_ovn_cluster_leader_self"][db].value)
	}

	e.exportOvnClusterMetrics(healthyRead, func(db string) (*OVNDBClusterStatus, error) {
		if db == nb {
			return nil, errors.New("cluster info unavailable")
		}
		return member(db)
	})
	got = scrapeGauges(t, r)
	require.Equal(t, float64(7), got["kube_ovn_cluster_term"][sb].value)
	for name, readings := range got {
		require.NotContains(t, readings, nb, name)
	}
	e.exportOvnClusterMetrics(func(string) (bool, error) { return false, nil }, member)
	require.Equal(t, gaugeSnapshot{"kube_ovn_cluster_enabled": {
		"nb.db": {prometheus.Labels{"hostname": "monitor", "db_name": "nb.db"}, 0},
	}}, scrapeGauges(t, r))
	e.exportOvnClusterMetrics(healthyRead, member)
	e.exportOvnClusterMetrics(func(string) (bool, error) { return false, errors.New("state unavailable") }, member)
	require.Empty(t, scrapeGauges(t, r))
}

func TestObservationExpiry(t *testing.T) {
	e, r := refreshFixture(t)
	require.Equal(t, 70*time.Second, e.metricTTL())
	e.exportOvnDBStatusGauge(healthyRead)
	e.exportOvnClusterMetrics(healthyRead, func(string) (*OVNDBClusterStatus, error) {
		return &OVNDBClusterStatus{role: "leader", term: 7}, nil
	})
	require.NotEmpty(t, scrapeGauges(t, r))
	for _, group := range []*metricGroup{dbMetrics, clusterMetrics} {
		ch := make(chan prometheus.Metric, 64)
		group.collectAt(ch, group.validUntil.Add(-time.Nanosecond))
		require.NotEmpty(t, ch)
		ch = make(chan prometheus.Metric, 64)
		group.collectAt(ch, group.validUntil)
		require.Empty(t, ch)
	}
}
