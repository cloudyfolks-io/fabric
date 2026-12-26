package vpc_dynamic_routing

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/onsi/ginkgo/v2/types"

	"github.com/cloudyfolks-io/fabric/test/e2e/framework"
	"github.com/cloudyfolks-io/fabric/test/e2e/framework/kind"
)

func TestRoutingCI(t *testing.T) {
	for _, tc := range []struct {
		ci, actions string
		strict      bool
	}{
		{"", "", false},
		{"false", "", false},
		{"true", "", true},
		{"1", "", true},
		{"false", "true", true},
	} {
		t.Setenv("CI", tc.ci)
		t.Setenv("GITHUB_ACTIONS", tc.actions)
		if routingCI() != tc.strict {
			t.Errorf("unexpected routing policy for CI=%q GITHUB_ACTIONS=%q", tc.ci, tc.actions)
		}
	}
}

func TestRoutingCoverage(t *testing.T) {
	labels := []string{natCase, failoverCase, lbCase, isolationCase, restartCase}
	var reports types.SpecReports
	for _, label := range labels {
		reports = append(reports, types.SpecReport{
			LeafNodeType: types.NodeTypeIt, LeafNodeLabels: []string{"Conformance", label}, State: types.SpecStatePassed,
		})
	}
	if missing := missingRoutingCases(reports); len(missing) != 0 {
		t.Fatalf("complete suite reported missing %v", missing)
	}
	for i, label := range labels {
		for _, state := range []types.SpecState{types.SpecStateSkipped, types.SpecStatePending, types.SpecStateFailed} {
			partial := slices.Clone(reports)
			partial[i].State = state
			partial = append(partial, reports[(i+1)%len(reports)])
			if missing := missingRoutingCases(partial); !slices.Equal(missing, []string{label}) {
				t.Errorf("case %s state %v, missing %v", label, state, missing)
			}
		}
	}
	filtered := slices.Clone(reports[:4])
	filtered = append(filtered, types.SpecReport{
		LeafNodeType: types.NodeTypeBeforeSuite, LeafNodeLabels: []string{restartCase}, State: types.SpecStatePassed,
	})
	if missing := missingRoutingCases(filtered); !slices.Equal(missing, []string{restartCase}) {
		t.Errorf("a suite hook masked a filtered case: %v", missing)
	}
	if missing := missingRoutingCases(nil); !slices.Equal(missing, labels) {
		t.Errorf("empty suite reported missing %v", missing)
	}
}

func TestRoutingLoadBalancerFlags(t *testing.T) {
	for _, tc := range []struct {
		args string
		want bool
	}{
		{"--enable-lb=true", false},
		{"--enable-ovn-lb-svc=true", true},
		{"--enable-ovn-lb-svc --enable-lb=false", false},
		{"--enable-lb --enable-ovn-lb-svc", true},
		{"--enable-ovn-lb-svc=true --enable-ovn-lb-svc=false", false},
		{"--enable-ovn-lb-svc=false --enable-ovn-lb-svc=true", true},
	} {
		if controllerLBSvcEnabled(strings.Fields(tc.args)) != tc.want {
			t.Errorf("unexpected service mode for %q", tc.args)
		}
	}
}

func TestRoutingRouterPortReadiness(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		t.Run(map[bool]string{true: "legacy", false: "externalPorts"}[legacy], func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			status, ports := 0, 0
			kubectl := func(_ context.Context, namespace string, args ...string) (string, error) {
				if args[1] == "crd" {
					if legacy {
						return "", nil
					}
					return "array\n", nil
				}
				if args[0] == "get" {
					want := []string{"get", "vpcs.fabric.cloudyfolks.io", "vpc-test", "-o", `jsonpath={.status.externalPorts[?(@.subnet=="external")].ip}`}
					if legacy {
						want = []string{"get", "ovn-eips.fabric.cloudyfolks.io", "vpc-test-external", "--ignore-not-found", "-o", "jsonpath={.status.v4Ip}"}
					}
					if !slices.Equal(args, want) {
						t.Fatalf("unexpected status lookup %q", args)
					}
					status++
					switch status {
					case 1:
						return "", nil
					case 2, 3:
						return "192.0.2.1", nil
					default:
						if legacy {
							return "192.0.2.11", nil
						}
						return "2001:db8::11,192.0.2.11\n", nil
					}
				}
				want := []string{"exec", "svc/ovn-nb", "--", "ovn-nbctl", "--timeout=5", "--if-exists", "get", "Logical_Router_Port", "vpc-test-external", "networks"}
				if namespace != framework.FabricNamespace || !slices.Equal(args, want) {
					t.Fatalf("unexpected OVN lookup in %s: %q", namespace, args)
				}
				ports++
				switch ports {
				case 1:
					return "", nil // address reserved, port not created
				case 2:
					return "", errors.New("temporary OVN error")
				case 3:
					return `["192.0.2.1/24"]`, nil // address changed
				case 4:
					return `["192.0.2.110/24"]`, nil // prefix match only
				default:
					return `["2001:db8::11/64", "192.0.2.11/24"]`, nil
				}
			}
			got, err := waitForRouterPortIP(ctx, time.Millisecond, "vpc-test", "external", kubectl)
			if err != nil || got != "192.0.2.11" || status != 6 || ports != 5 {
				t.Fatalf("address %q after %d status and %d OVN reads, error %v", got, status, ports, err)
			}
		})
	}
}

func TestRoutingRouterPortDiagnostics(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	kubectl := func(_ context.Context, _ string, args ...string) (string, error) {
		switch args[1] {
		case "crd":
			return "array", nil
		case "vpcs.fabric.cloudyfolks.io":
			return "192.0.2.1", nil
		default:
			cancel()
			return `["192.0.2.10/24"]`, nil
		}
	}
	ip, err := waitForRouterPortIP(ctx, time.Millisecond, "vpc-test", "external", kubectl)
	if !errors.Is(err, context.Canceled) || ip != "" {
		t.Fatalf("returned %q, %v with a stale router port", ip, err)
	}
	for _, want := range []string{"vpc-test-external", "vpcs.fabric.cloudyfolks.io", `status "192.0.2.1"`, "192.0.2.10/24"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("missing %q in %v", want, err)
		}
	}
}

func TestRoutingRestartGatewayNodes(t *testing.T) {
	nodes := make([]kind.Node, 3)
	for i, name := range []string{"worker", "worker2", "control-plane"} {
		nodes[i].Names = []string{"/" + name}
	}
	for _, tc := range []struct {
		workload string
		want     []string
	}{
		{"", []string{"worker", "worker2"}},
		{"worker", []string{"worker2", "control-plane"}},
		{"control-plane", []string{"worker", "worker2"}},
	} {
		got, err := gatewayNodes(nodes, 2, tc.workload)
		if err != nil || !slices.Equal(got, tc.want) {
			t.Errorf("workload %q, got %v, %v, want %v", tc.workload, got, err, tc.want)
		}
	}
	if _, err := gatewayNodes(nodes[:2], 2, "worker"); err == nil {
		t.Fatal("accepted a gateway as the independent workload chassis")
	}
	if _, err := gatewayNodes(nodes, 2, "missing"); err == nil {
		t.Fatal("accepted a workload node outside the kind cluster")
	}
}

func TestRoutingRestartAvailability(t *testing.T) {
	ds := &appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{Generation: 3},
		Status: appsv1.DaemonSetStatus{
			ObservedGeneration:     3,
			DesiredNumberScheduled: 3,
			UpdatedNumberScheduled: 3,
			NumberReady:            3,
			NumberAvailable:        2,
		},
	}
	if ovsRolloutAvailable(ds) {
		t.Fatal("sampling stopped before minReadySeconds elapsed")
	}
	ds.Status.NumberAvailable = 3
	if !ovsRolloutAvailable(ds) {
		t.Fatal("all updated pods are available")
	}
	ds.Status.NumberReady--
	if ovsRolloutAvailable(ds) {
		t.Fatal("accepted inconsistent readiness and availability")
	}
	ds.Status.NumberReady++
	ds.Generation++
	if ovsRolloutAvailable(ds) {
		t.Fatal("accepted a stale DaemonSet status")
	}
}

func TestRoutingRestartReplacement(t *testing.T) {
	old := corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{UID: "old"},
		Spec:       corev1.PodSpec{NodeName: "gateway"},
		Status:     corev1.PodStatus{Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}},
	}
	next := old
	next.UID = "new"
	now := metav1.Now()
	if !replacementAvailable(&old, []corev1.Pod{next}, 0, now) {
		t.Fatal("ready replacement did not finish observation")
	}
	next.Status.Conditions[0].LastTransitionTime = metav1.NewTime(now.Add(-time.Second))
	if replacementAvailable(&old, []corev1.Pod{next}, 30, now) {
		t.Fatal("stale 3/3 DaemonSet availability hid a newly ready replacement")
	}
	next.Status.Conditions[0].LastTransitionTime = metav1.NewTime(now.Add(-31 * time.Second))
	if !replacementAvailable(&old, []corev1.Pod{next}, 30, now) {
		t.Fatal("did not recognize an available replacement")
	}
	other := next
	other.Spec.NodeName = "peer"
	pending := next
	pending.Status.Conditions = nil
	deleting := next
	deleting.DeletionTimestamp = &now
	for _, pods := range [][]corev1.Pod{nil, {old}, {next, old}, {other}, {pending}, {deleting}, {next, next}} {
		if replacementAvailable(&old, pods, 30, now) {
			t.Fatalf("prematurely stopped observing during restart with pods %+v", pods)
		}
	}
}

func TestRoutingRestartPeer(t *testing.T) {
	const source = "192.0.2.80"
	peer := &drWorkload{vpcName: "peer", eipV4: "203.0.113.1", lrpIP: "192.0.2.10"}
	table, err := parseTorTable(
		[]byte(`{"203.0.113.1/32":[{"protocol":"bgp","selected":true,"installed":true,"nexthops":[{"ip":"192.0.2.10","active":true,"fib":true}]}]}`),
		[]byte(`{"routes":{"203.0.113.1/32":[{"peerId":"192.0.2.80","valid":true,"bestpath":true,"nexthops":[{"ip":"192.0.2.10","used":true}]}]}}`),
	)
	if err != nil {
		t.Fatal(err)
	}
	reachable := func() error { return nil }
	if err := checkRestartPeer(table, peer, source, reachable); err != nil {
		t.Fatal(err)
	}
	// A connected route can still answer ping during a BGP withdrawal.
	for _, sample := range []torTable{{}, {routes: table.routes}, {paths: table.paths}} {
		if err := checkRestartPeer(sample, peer, source, reachable); err == nil {
			t.Fatal("a passing probe masked a missing peer route")
		}
	}
	for _, invalid := range []string{"", "192.0.2.81"} {
		if err := checkRestartPeer(table, peer, invalid, reachable); err == nil {
			t.Errorf("accepted a route from invalid peer %q", invalid)
		}
	}
	lost := errors.New("no reply")
	if err := checkRestartPeer(table, peer, source, func() error { return lost }); !errors.Is(err, lost) {
		t.Fatal("a selected peer route masked packet loss")
	}
}

func TestRoutingTorRoutes(t *testing.T) {
	const prefix = "203.0.113.1/32"
	const routes = `{
 "203.0.113.1/32": [
  {"protocol":"bgp","selected":true,"installed":true,"nexthops":[
   {"ip":"192.0.2.10","active":true,"fib":true},
   {"ip":"192.0.2.20","active":true,"fib":true}
  ]}
 ],
 "203.0.113.11/32": [
  {"protocol":"bgp","selected":true,"installed":true,"nexthops":[{"ip":"192.0.2.1","active":true,"fib":true}]}
 ]
}`
	const paths = `{"routes":{
 "203.0.113.1/32": [
  {"peerId":"192.0.2.80","valid":true,"bestpath":true,"nexthops":[{"ip":"192.0.2.10","used":true}]},
  {"peerId":"192.0.2.81","valid":true,"multipath":true,"nexthops":[{"ip":"192.0.2.20","used":true}]}
 ],
 "203.0.113.11/32": [
  {"peerId":"192.0.2.8","valid":true,"bestpath":true,"nexthops":[{"ip":"192.0.2.1","used":true}]}
 ],
 "192.0.2.0/24": [{"peerId":"(unspec)","valid":true,"bestpath":true}],
 "10.0.0.0/24": [{"peerId":"192.0.2.80","valid":true}]
}}`
	parse := func(routes, paths string) torTable {
		t.Helper()
		got, err := parseTorTable([]byte(routes), []byte(paths))
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	table := parse(routes, paths)
	for _, tc := range []struct {
		gateway, peer string
		want          bool
	}{
		{"192.0.2.10", "", true},
		{"192.0.2.10", "192.0.2.80", true},
		{"192.0.2.20", "192.0.2.81", true},
		{"192.0.2.10", "192.0.2.81", false},
		{"192.0.2.10", "192.0.2.8", false},
		{"192.0.2.1", "", false},
	} {
		if got := table.active(prefix, tc.gateway, tc.peer); got != tc.want {
			t.Errorf("active via %s from %q = %t", tc.gateway, tc.peer, got)
		}
	}
	if table.active("203.0.113.1/24", "192.0.2.10", "") {
		t.Fatal("prefix length ignored")
	}
	for _, change := range []struct{ from, to string }{
		{`"protocol":"bgp"`, `"protocol":"static"`},
		{`"selected":true`, `"selected":false`},
		{`"installed":true`, `"installed":false`},
		{`"active":true`, `"active":false`},
		{`"fib":true`, `"fib":false`},
		{`"used":true`, `"used":false`},
		{`"valid":true`, `"valid":false`},
		{`"bestpath":true`, `"bestpath":false`},
		{`"bestpath":true`, `"bestpath":true,"stale":true`},
	} {
		modified := parse(strings.Replace(routes, change.from, change.to, 1), strings.Replace(paths, change.from, change.to, 1))
		if modified.active(prefix, "192.0.2.10", "") {
			t.Errorf("accepted inactive route with %s", change.to)
		}
	}
	topo := &drTopology{gwNodeNames: []string{"a"}, nodeIPMap: map[string]string{"a": "192.0.2.80"}}
	if table.advertised(topo, "192.0.2.0/24") || !table.advertised(topo, "10.0.0.0/24") {
		t.Fatal("failed to distinguish a locally connected subnet from a gateway advertisement")
	}
	for _, invalid := range [][2]string{{"", paths}, {"null", paths}, {routes, "{}"}, {routes, "broken"}} {
		if _, err := parseTorTable([]byte(invalid[0]), []byte(invalid[1])); err == nil {
			t.Error("invalid FRR output could masquerade as a route withdrawal")
		}
	}
}
