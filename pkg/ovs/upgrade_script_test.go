package ovs

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func distImage(t *testing.T, name string) string {
	t.Helper()
	_, filename, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("failed to get current filename")
	}
	return filepath.Join(filepath.Dir(filename), "..", "..", "dist", "images", name)
}

// fakeUpgradeEnv puts stubs of the tools of the upgrade scripts in PATH. Each
// stub logs its arguments to the returned file.
func fakeUpgradeEnv(t *testing.T, stubs map[string]string) (dir, log string) {
	t.Helper()
	dir = t.TempDir()
	log = filepath.Join(dir, "calls.log")
	for name, body := range stubs {
		script := "#!/usr/bin/env bash\nprintf '%s ' \"" + name + " $*\" | tr '\\n' ' ' >>\"$CALLS\"; echo >>\"$CALLS\"\n" + body + "\n"
		if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o755); err != nil { // #nosec G306
			t.Fatal(err)
		}
	}
	return dir, log
}

func runUpgradeScript(t *testing.T, dir, log string, env []string, args ...string) (string, []string, error) {
	t.Helper()
	cmd := exec.Command(requireBash(t), args...) // #nosec G204
	cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "CALLS="+log, "FAKE="+dir)
	cmd.Env = append(cmd.Env, env...)
	output, err := cmd.CombinedOutput()
	calls, readErr := os.ReadFile(log)
	if readErr != nil {
		t.Fatalf("no calls: %v\noutput: %s", readErr, output)
	}
	return string(output), strings.Split(strings.TrimSpace(string(calls)), "\n"), err
}

func indexOfCall(calls []string, parts ...string) int {
next:
	for i, call := range calls {
		for _, part := range parts {
			if !strings.Contains(call, part) {
				continue next
			}
		}
		return i
	}
	return -1
}

func TestStartOvsNorthdMatchHold(t *testing.T) {
	for _, name := range []string{"start-ovs.sh", "start-ovs-dpdk-v2.sh"} {
		content, err := os.ReadFile(distImage(t, name))
		if err != nil {
			t.Fatal(err)
		}
		start := strings.Index(string(content), "# An upgrade sets the hold")
		if start < 0 {
			t.Fatalf("%s: no hold of the northd version match", name)
		}
		end := strings.Index(string(content)[start:], "\nfi\n")
		block := string(content)[start : start+end+4]

		for hold, want := range map[string]string{"true": "false", "": "true"} {
			dir, log := fakeUpgradeEnv(t, map[string]string{
				"ovs-vsctl": `[ "$1" != --if-exists ] || echo "$HOLD"`,
			})
			output, calls, err := runUpgradeScript(t, dir, log, []string{"HOLD=" + hold}, "-euc", block)
			if err != nil {
				t.Fatalf("%s: %v\n%s", name, err, output)
			}
			if indexOfCall(calls, "set open", "ovn-match-northd-version="+want) < 0 {
				t.Errorf("%s with hold %q: want match %s, calls: %v", name, hold, want, calls)
			}
		}
	}
}

func TestPreUpgradeHoldsNorthdMatch(t *testing.T) {
	stubs := map[string]string{
		// $PODS lists "name,node,running since"; an exec into a pod which does not run fails
		"kubectl": `case "$*" in
*"get deploy ovn-central"*) echo "$PAUSED" ;;
*"get pod -l app=ovs --sort-by=.metadata.creationTimestamp -o"*) tr ' ' '\n' <<<"$PODS" ;;
*"get pod -l app=ovs-dpdk "*) ;;
*" exec "*)
    pod=$4
    [ -f "$FAKE/$pod.sh" ] || exit 1
    case "$*" in
    *"list-dbs"*)
        if [ -f "$FAKE/$pod.dead" ]; then echo down; else echo up; fi
        exit ;;
    esac
    [ ! -f "$FAKE/$pod.dead" ] && [ ! -f "$FAKE/$pod.refuses" ] || exit 1
    while [ "$1" != -- ]; do shift; done
    shift
    args=("$@")
    args[${#args[@]}-1]=$FAKE/$pod.sh
    echo "in $pod" >>"$CALLS"
    "${args[@]}" ;;
esac`,
		"ovs-vsctl":  "",
		"ovn-appctl": "",
	}
	run := func(t *testing.T, paused, pods string) (string, []string, error) {
		dir, log := fakeUpgradeEnv(t, stubs)
		for name, script := range map[string]string{
			"old.sh": "match=true", "new.sh": "external-ids:fabric-hold-northd-match",
			"dead.sh": "", "dead.dead": "", "refuses.sh": "", "refuses.refuses": "",
		} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(script+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		return runUpgradeScript(t, dir, log, []string{"PAUSED=" + paused, "PODS=" + pods}, distImage(t, "pre-upgrade-ovs.sh"))
	}

	t.Run("by image", func(t *testing.T) {
		output, calls, err := run(t, "", "old,n1,t new,n2,t pending,,")
		if err != nil {
			t.Fatalf("%v\n%s", err, output)
		}
		// the kubectl lines carry the whole remote script, so the calls of a pod start after them
		newStart := indexOfCall(calls, " exec new ")
		oldStart := indexOfCall(calls, " exec old ")
		if oldStart < 0 || newStart < oldStart {
			t.Fatalf("unexpected calls: %v", calls)
		}
		oldCalls, newCalls := calls[oldStart+1:newStart], calls[newStart+1:]
		for _, pod := range [][]string{oldCalls, newCalls} {
			if indexOfCall(pod, "fabric-hold-northd-match=true") < 0 {
				t.Errorf("hold not set: %v", pod)
			}
		}
		// an old ovn-controller must never read the flows of a new northd
		if indexOfCall(oldCalls, "ovn-match-northd-version=false") >= 0 {
			t.Errorf("match turned off in a pod of an old image: %v", oldCalls)
		}
		if indexOfCall(newCalls, "ovn-match-northd-version=false") < 0 || indexOfCall(newCalls, "recompute") < 0 {
			t.Errorf("match not turned off in a pod of a new image: %v", newCalls)
		}
	})

	t.Run("a pod which does not run beside a running one", func(t *testing.T) {
		output, calls, err := run(t, "", "old,n1,t broken,n1,")
		if err != nil {
			t.Fatalf("%v\n%s", err, output)
		}
		if indexOfCall(calls, " exec broken ") >= 0 || indexOfCall(calls, " exec old ") < 0 {
			t.Fatalf("unexpected calls: %v", calls)
		}
	})

	t.Run("a node without a running pod stops a first upgrade", func(t *testing.T) {
		output, _, err := run(t, "", "old,n1,t broken,n2,")
		if err == nil || !strings.Contains(output, "node n2 has no running openvswitch container") {
			t.Fatalf("want a failure which names n2: %v\n%s", err, output)
		}
	})

	t.Run("a node without a running pod does not stop a retry", func(t *testing.T) {
		output, calls, err := run(t, "true", "broken,n2, new,n1,t")
		if err != nil {
			t.Fatalf("%v\n%s", err, output)
		}
		if indexOfCall(calls, " exec new ") < 0 {
			t.Fatalf("unexpected calls: %v", calls)
		}
	})

	// the old pod behind a crash looping new one
	t.Run("a running pod whose database does not answer does not stop an upgrade", func(t *testing.T) {
		for _, paused := range []string{"", "true"} {
			output, calls, err := run(t, paused, "dead,n1,t broken,n1, new,n2,t")
			if err != nil {
				t.Fatalf("%v\n%s", err, output)
			}
			if indexOfCall(calls, " exec new ") < 0 {
				t.Fatalf("unexpected calls: %v", calls)
			}
		}
	})

	t.Run("a running database which refuses the hold stops the upgrade", func(t *testing.T) {
		output, _, err := run(t, "true", "refuses,n1,t")
		if err == nil {
			t.Fatalf("want a failure\n%s", output)
		}
	})

	t.Run("a running pod which cannot be reached stops the upgrade", func(t *testing.T) {
		output, _, err := run(t, "true", "unreachable,n1,t")
		if err == nil {
			t.Fatalf("want a failure\n%s", output)
		}
	})
}

func TestUpgradeOvsOrder(t *testing.T) {
	stubs := map[string]string{
		"kubectl": `case "$*" in
*"get ds ovs-ovn -o jsonpath={.spec.updateStrategy.type}"*) echo "$STRATEGY" ;;
*"get ds ovs-ovn-dpdk"*) ;;
*"get controllerrevision"*)
    echo "ovs-ovn-aaa daemonset.apps/ovs-ovn 1 1d"
    echo "ovs-ovn-bbb daemonset.apps/ovs-ovn 2 1d" ;;
*"get pod -l app=ovs -o jsonpath={.items[*].spec.nodeName}"*) echo node1 node2 ;;
*"controller-revision-hash!=bbb --field-selector spec.nodeName=node1"*) echo pod/outdated ;;
*"controller-revision-hash!=bbb"*) ;;
*"controller-revision-hash=bbb"*) echo pod/current ;;
*"get pod -l app in (ovs,ovs-dpdk)"*) echo pod/ovs-ovn-a ;;
*"get deploy/ovn-central"*) echo "$CENTRAL_IMAGE" ;;
*"get ds/ovs-ovn "*) echo fabric:new ;;
*"ovn-controller --version"*)
    echo "ovn-controller 26.03.4+gb588d7da8c30"
    echo "Open vSwitch Library 3.7.3"
    echo "SB DB Schema 21.8.0" ;;
esac`,
		"ovn-nbctl": `case "$*" in
*"options:version_compatibility=_"*) ;;
*"get NB_Global . options:northd_internal_version"*) echo "\"$NORTHD\"" ;;
*"get NB_Global . options:version_compatibility"*) echo '"26.03"' ;;
*"get NB_Global . options"*) echo '{version_compatibility="26.03"}' ;;
esac`,
		"sleep": "",
	}
	const newNorthd, oldNorthd = "26.03.4+gb588d7da8c30-21.8.0-28.1", "25.03.4+g6fae2c515904-20.41.0-28.3"
	run := func(t *testing.T, strategy, northd, centralImage string) ([]string, string, error) {
		dir, log := fakeUpgradeEnv(t, stubs)
		output, calls, err := runUpgradeScript(t, dir, log, []string{
			"STRATEGY=" + strategy, "NORTHD=" + northd, "CENTRAL_IMAGE=" + centralImage,
			"OVN_DB_IPS=10.0.0.1", "OVN_VERSION_COMPATIBILITY=26.03",
		}, distImage(t, "upgrade-ovs.sh"))
		return calls, output, err
	}
	released := []string{"exec pod/ovs-ovn-a", "ovn-match-northd-version=true", "remove open . external-ids fabric-hold-northd-match"}

	t.Run("nodes first", func(t *testing.T) {
		calls, output, err := run(t, "RollingUpdate", newNorthd, "fabric:new")
		if err != nil {
			t.Fatalf("%v\n%s", err, output)
		}
		previous := -1
		for _, step := range [][]string{
			{"rollout status ds/ovs-ovn"},
			{"patch deploy ovn-central", `"paused":null`},
			{"rollout status deploy ovn-central"},
			{"patch deploy fabric-controller", `"paused":null`},
			{"get NB_Global . options:version_compatibility"},
			released,
		} {
			i := indexOfCall(calls, step...)
			if i <= previous {
				t.Fatalf("%v is missing or too early in %s", step, strings.Join(calls, "\n"))
			}
			previous = i
		}
	})

	t.Run("OnDelete replaces outdated pods only", func(t *testing.T) {
		calls, output, err := run(t, "OnDelete", newNorthd, "fabric:new")
		if err != nil {
			t.Fatalf("%v\n%s", err, output)
		}
		deleted := indexOfCall(calls, "delete pod/outdated")
		if deleted < 0 || deleted > indexOfCall(calls, "patch deploy ovn-central") {
			t.Fatalf("outdated pod not replaced before ovn-central: %s", strings.Join(calls, "\n"))
		}
		if indexOfCall(calls, "delete pod/current") >= 0 {
			t.Fatalf("deleted a current pod: %s", strings.Join(calls, "\n"))
		}
	})

	t.Run("northd stays apart", func(t *testing.T) {
		calls, output, err := run(t, "RollingUpdate", oldNorthd, "fabric:new")
		if err == nil {
			t.Fatalf("want a failure\n%s", output)
		}
		if indexOfCall(calls, released...) >= 0 {
			t.Fatalf("released the hold: %s", strings.Join(calls, "\n"))
		}
	})

	t.Run("ovn-central held back", func(t *testing.T) {
		calls, output, err := run(t, "RollingUpdate", oldNorthd, "fabric:old")
		if err != nil {
			t.Fatalf("%v\n%s", err, output)
		}
		if indexOfCall(calls, released...) >= 0 {
			t.Fatalf("released the hold: %s", strings.Join(calls, "\n"))
		}
	})
}
