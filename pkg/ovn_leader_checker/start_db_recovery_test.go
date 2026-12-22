package ovn_leader_checker

import (
	"crypto/sha1" // #nosec G505
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The fake ovsdb-tool judges a database by its content. fix-cluster "succeeds"
// by cutting the log, so a script that calls it loses the original.
const recoveryOvsdbTool = `#!/usr/bin/env bash
echo "$*" >> "$TEST_TRACE"
case "$1" in
    db-name) [[ -s "$2" ]] || { echo "ovsdb error: $2: cannot identify file type" >&2; exit 1; }; head -c 7 "$2" | grep -q garbage && exit 1; echo "${TEST_DB_NAME:-OVN_Northbound}" ;;
    db-is-clustered) [[ "${TEST_MODEL:-clustered}" == clustered ]] && exit 0; [[ "$TEST_MODEL" == unknown ]] && exit 1; exit 2 ;;
    db-is-standalone) [[ "$TEST_MODEL" == standalone ]] && exit 0; exit 2 ;;
    check-cluster)
        if grep -q pending "$2"; then
            echo "$2 has not joined the cluster, omitting"
            echo "ovsdb-tool: all logs are empty"
            exit 1
        fi
        if grep -q prev_index "$2"; then
            echo "ovsdb-tool: all logs are empty"
            exit 1
        fi
        if grep -q damaged "$2"; then
            echo "record 3 advances commit index to 7 but last log index is 6"
            exit 1
        fi
        head -c 6 "$2" | grep -q OVSDB || exit 0
        python3 -I - "$2" <<'PY' ;;
import hashlib, re, sys
data = open(sys.argv[1], "rb").read()
while data:
    match = re.match(rb"OVSDB CLUSTER ([0-9]+) ([0-9a-f]{40})\n", data)
    if not match:
        sys.exit("parse error in header line")
    body, data = data[match.end():][:int(match[1])], data[match.end() + int(match[1]):]
    if hashlib.sha1(body).hexdigest().encode() != match[2]:
        sys.exit("SHA-1 hash or End of file")
PY
    fix-cluster) echo shortened > "$2" ;;
    db-cid) [[ -n "${TEST_FILE_CID:-}" ]] && echo "$TEST_FILE_CID" ;;
    db-sid) [[ -n "${TEST_FILE_SID:-}" ]] && echo "$TEST_FILE_SID" ;;
    rejoin-cluster) echo rebuilt > "$2" ;;
    --cid) echo joined > "$6" ;;
    create) : > "$2" ;;
    transact) ;;
    *) exit 1 ;;
esac
`

const recoveryOvsdbClient = `#!/usr/bin/env bash
peer=$(sed -E 's/.*10\.0\.0\.([0-9]+).*/\1/' <<< "$2")
[[ "$2" == *:6642 ]] && peer="${peer}_SB"
cid_var="PEER${peer}_CID"
leader_var="PEER${peer}_LEADER"
[[ -n "${!cid_var:-}" ]] || exit 1
if [[ "$3" == *'"leader"'* ]]; then
    printf '[{"rows":[{"leader":%s}]}]' "${!leader_var:-false}"
else
    printf '[{"rows":[{"cid":["set",[["uuid","%s"]]]}]}]' "${!cid_var}"
fi
`

type recoveryCase struct {
	db      string
	emptyDB bool
	header  string
	address string
	nodes   string
	env     []string
}

var liveQuorum = []string{"PEER2_CID=" + validClusterID, "PEER2_LEADER=true", "PEER3_CID=" + validClusterID}

func runRecovery(t *testing.T, tc recoveryCase) (bool, string, string) {
	t.Helper()
	dir := t.TempDir()
	bin := t.TempDir()
	for name, content := range map[string]string{"ovsdb-tool": recoveryOvsdbTool, "ovsdb-client": recoveryOvsdbClient, "timeout": "#!/bin/sh\nshift\nexec \"$@\"\n"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(content), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for name, content := range map[string]string{"ovnnb_db.db": tc.db, "ovnnb_db.hdr": tc.header} {
		if content == "" {
			continue
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if tc.emptyDB {
		if err := os.WriteFile(filepath.Join(dir, "ovnnb_db.db"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if tc.address == "" {
		tc.address = "10.0.0.1"
	}
	if tc.nodes == "" {
		tc.nodes = "10.0.0.1,10.0.0.2,10.0.0.3"
	}

	script, err := os.ReadFile(filepath.Join("..", "..", "dist", "images", "start-db.sh"))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, match := range regexp.MustCompile(`(?m)^function ([\w-]+)`).FindAllStringSubmatch(string(script), -1) {
		names = append(names, match[1])
	}
	harness := fmt.Sprintf(`set -eo pipefail
DB_CLUSTER_ADDR=%s
NODE_IPS=%s
NB_PORT=6641
SB_PORT=6642
NB_CLUSTER_PORT=6643
DB_ADDRESSES=::
ENABLE_SSL=false
%s
function random_str { echo test; }
function sleep { :; }
function stat { echo "${TEST_BIRTH:-0}"; }
function /usr/share/ovn/scripts/ovn-ctl { :; }
trap quit EXIT
ovn_db_pre_start nb
if [[ "$(get_leader_addr)" == "$DB_CLUSTER_ADDR" ]] && ! is_clustered; then
    refuse_second_cluster
fi
echo started
`, tc.address, tc.nodes, loadStartDBShell(t, dir, names...))

	trace := filepath.Join(dir, "trace")
	cmd := exec.Command("bash", "-c", harness) // #nosec G204
	cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"), "TEST_TRACE="+trace)
	cmd.Env = append(cmd.Env, tc.env...)
	output, runErr := cmd.CombinedOutput()
	started := strings.Contains(string(output), "\nstarted")
	if !started && runErr == nil {
		t.Errorf("a refused start must exit with a failure:\n%s", output)
	}
	return started, dir, string(output)
}

func readRecoveryFile(t *testing.T, path string) string {
	t.Helper()
	content, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(content)
}

func ovsdbRecord(body string) string {
	return fmt.Sprintf("OVSDB CLUSTER %d %x\n%s", len(body), sha1.Sum([]byte(body)), body) // #nosec G401
}

func TestStartDBRecovery(t *testing.T) {
	header := raftHeaderJSON(validClusterID, validServerID)
	zeroTail := ovsdbRecord("{}\n") + strings.Repeat("\x00", 80)
	complete := ovsdbRecord("{}\n")
	last := ovsdbRecord(`{"value":"0123456789"}` + "\n")
	unstarted := ovsdbRecord(`{"prev_index":1,"prev_term":1}` + "\n")
	compacted := ovsdbRecord(`{"prev_index":9,"prev_term":2}` + "\n")
	tests := []struct {
		name    string
		tc      recoveryCase
		started bool
		// content of the database file afterwards, the original when empty
		installed string
	}{
		{name: "healthy", tc: recoveryCase{db: "healthy", header: header}, started: true},
		{name: "damaged with live quorum", tc: recoveryCase{db: "damaged", header: header, env: liveQuorum}, started: true, installed: "rebuilt\n"},
		{name: "damaged without quorum", tc: recoveryCase{db: "damaged", header: header, env: []string{"PEER2_CID=" + validClusterID, "PEER2_LEADER=true"}}},
		{name: "damaged with quorum but no leader", tc: recoveryCase{db: "damaged", header: header, env: []string{"PEER2_CID=" + validClusterID, "PEER3_CID=" + validClusterID}}},
		{name: "damaged with no reachable peer", tc: recoveryCase{db: "damaged", header: header}},
		{name: "damaged with conflicting peers", tc: recoveryCase{db: "damaged", header: header, env: append(liveQuorum, "PEER3_CID="+otherClusterID)}},
		{name: "damaged with a header of another cluster", tc: recoveryCase{db: "damaged", header: raftHeaderJSON(otherClusterID, validServerID), env: liveQuorum}},
		{name: "damaged with a header of another server", tc: recoveryCase{db: "damaged", header: header, env: append(liveQuorum, "TEST_FILE_SID="+otherClusterID)}},
		{name: "damaged without a header", tc: recoveryCase{db: "damaged", env: liveQuorum}},
		{name: "damaged single node", tc: recoveryCase{db: "damaged", header: header, nodes: "10.0.0.1"}},
		{name: "not joined, young", tc: recoveryCase{db: "pending", header: header, env: append(liveQuorum, "TEST_BIRTH=9999999999")}, started: true},
		{name: "not joined, no leader", tc: recoveryCase{db: "pending", header: header}, started: true},
		{name: "created and never started", tc: recoveryCase{db: unstarted}, started: true},
		{name: "created while a cluster is live", tc: recoveryCase{db: unstarted, env: []string{"PEER2_CID=" + validClusterID}}},
		{name: "created while two clusters are live", tc: recoveryCase{db: unstarted, env: []string{"PEER2_CID=" + validClusterID, "PEER3_CID=" + otherClusterID}}},
		{name: "snapshot without its log", tc: recoveryCase{db: compacted, header: header}},
		{name: "never started with a partial record", tc: recoveryCase{db: unstarted + "OVSDB CLUS", header: header}},
		{name: "zero-filled tail", tc: recoveryCase{db: zeroTail, header: header}, started: true},
		{name: "last body cut short", tc: recoveryCase{db: complete + last[:len(last)-5], header: header}, started: true},
		{name: "last body cut short, single node", tc: recoveryCase{db: complete + last[:len(last)-5], header: header, nodes: "10.0.0.1"}, started: true},
		{name: "last body ends in zeros", tc: recoveryCase{db: complete + last[:len(last)-5] + "\x00\x00\x00\x00\x00", header: header}, started: true},
		{name: "last header cut short", tc: recoveryCase{db: complete + last[:30], header: header}, started: true},
		{name: "last magic cut short", tc: recoveryCase{db: complete + last[:4], header: header}, started: true},
		{name: "last record with wrong content", tc: recoveryCase{db: complete + strings.Replace(last, "value", "vAlue", 1), header: header}},
		{name: "cut record before a complete one", tc: recoveryCase{db: complete + last[:len(last)-5] + complete, header: header}},
		{name: "length of a middle record too large", tc: recoveryCase{db: complete + strings.Replace(last, fmt.Sprintf("CLUSTER %d ", len(`{"value":"0123456789"}`)+1), "CLUSTER 9923 ", 1) + complete + complete, header: header}},
		{name: "damaged before a cut record", tc: recoveryCase{db: ovsdbRecord("damaged\n") + last[:len(last)-5], header: header}},
		{name: "only a cut record", tc: recoveryCase{db: last[:len(last)-5], header: header}},
		{name: "damaged before a zero-filled tail", tc: recoveryCase{db: ovsdbRecord("damaged\n") + strings.Repeat("\x00", 8), header: header}},
		{name: "garbage after the last record", tc: recoveryCase{db: zeroTail + "x", header: header}},
		{name: "unreadable database", tc: recoveryCase{db: "garbage", header: header, env: liveQuorum}},
		{name: "database of another name", tc: recoveryCase{db: "healthy", header: header, env: []string{"TEST_DB_NAME=OVN_Southbound"}}},
		{name: "standalone database", tc: recoveryCase{db: "healthy", env: []string{"TEST_MODEL=standalone"}}, started: true},
		{name: "first install", tc: recoveryCase{}, started: true},
		{name: "wiped first master, live leader", tc: recoveryCase{env: liveQuorum}, started: true},
		{name: "wiped first master, peers without a leader", tc: recoveryCase{env: []string{"PEER2_CID=" + validClusterID, "PEER3_CID=" + validClusterID}}},
		{name: "wiped first master, southbound peers without a leader", tc: recoveryCase{env: []string{"PEER2_SB_CID=" + validClusterID}}},
		{name: "wiped first master, southbound leader only", tc: recoveryCase{env: []string{"PEER2_SB_CID=" + validClusterID, "PEER2_SB_LEADER=true"}}},
		{name: "wiped first master, two clusters", tc: recoveryCase{env: []string{"PEER2_CID=" + validClusterID, "PEER3_CID=" + otherClusterID}}},
		{name: "wiped second master, peers without a leader", tc: recoveryCase{address: "10.0.0.2", env: []string{"PEER1_CID=" + validClusterID, "PEER3_CID=" + validClusterID}}, started: true},
		{name: "unknown storage model", tc: recoveryCase{db: "healthy", env: []string{"TEST_MODEL=unknown"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			started, dir, output := runRecovery(t, tt.tc)
			if started != tt.started {
				t.Fatalf("started = %t, want %t:\n%s", started, tt.started, output)
			}
			dbFile := filepath.Join(dir, "ovnnb_db.db")
			want := tt.installed
			if want == "" {
				want = tt.tc.db
			}
			if got := readRecoveryFile(t, dbFile); got != want {
				t.Fatalf("database = %q, want %q:\n%s", got, want, output)
			}
			if tt.installed != "" {
				if got := readRecoveryFile(t, dbFile+".backup-"+backupSuffix(t, dbFile)); got != tt.tc.db {
					t.Fatalf("original database was not kept: %q", got)
				}
			}
			if got := readRecoveryFile(t, filepath.Join(dir, "ovnnb_db.hdr")); got != tt.tc.header {
				t.Fatalf("raft header changed: %q", got)
			}
			if trace := readRecoveryFile(t, filepath.Join(dir, "trace")); strings.Contains(trace, "fix-cluster") {
				t.Fatalf("fix-cluster can cut committed entries:\n%s", trace)
			}
		})
	}
}

func backupSuffix(t *testing.T, dbFile string) string {
	t.Helper()
	matches, err := filepath.Glob(dbFile + ".backup-*")
	if err != nil || len(matches) != 1 {
		t.Fatalf("expected one backup, got %v, %v", matches, err)
	}
	return strings.TrimPrefix(matches[0], dbFile+".backup-")
}

func TestStartDBChecksForAClusterBeforeEachBootstrap(t *testing.T) {
	script, err := os.ReadFile(filepath.Join("..", "..", "dist", "images", "start-db.sh"))
	if err != nil {
		t.Fatal(err)
	}
	bootstrap := regexp.MustCompile(`(?m)^ *if \[\[ \$\{result\} -eq 1 .*\n`)
	guarded := regexp.MustCompile(bootstrap.String() + ` *refuse_second_cluster\n`)
	if all, safe := len(bootstrap.FindAll(script, -1)), len(guarded.FindAll(script, -1)); all != 2 || safe != all {
		t.Fatalf("%d of %d bootstrap branches check for a live cluster, want 2 of 2", safe, all)
	}
}

func TestStartDBArchivesAStalePendingJoinOnlyWithALiveLeader(t *testing.T) {
	header := raftHeaderJSON(validClusterID, validServerID)
	// One leader is enough: after a restore only the first node is live.
	started, dir, output := runRecovery(t, recoveryCase{db: "pending", header: header, env: []string{"PEER2_CID=" + validClusterID, "PEER2_LEADER=true"}})
	if !started {
		t.Fatalf("start failed:\n%s", output)
	}
	for _, pattern := range []string{"ovnnb_db.db.failed-join-*", "ovnnb_db.hdr.invalid-*"} {
		if matches, err := filepath.Glob(filepath.Join(dir, pattern)); err != nil || len(matches) != 1 {
			t.Fatalf("%s: %v, %v:\n%s", pattern, matches, err, output)
		}
	}
}

func TestStartDBKeepsTheRaftHeaderWhenItWouldCreateASecondCluster(t *testing.T) {
	for name, tc := range map[string]recoveryCase{
		"zero cluster ID": {header: raftHeaderJSON(zeroClusterID, validServerID)},
		"zero server ID":  {header: raftHeaderJSON(validClusterID, zeroClusterID)},
		"single node":     {header: raftHeaderJSON(validClusterID, validServerID), nodes: "10.0.0.1"},
	} {
		t.Run(name, func(t *testing.T) {
			started, dir, output := runRecovery(t, tc)
			if started {
				t.Fatalf("start must be refused:\n%s", output)
			}
			if got := readRecoveryFile(t, filepath.Join(dir, "ovnnb_db.hdr")); got != tc.header {
				t.Fatalf("raft header was not kept: %q\n%s", got, output)
			}
		})
	}
}

func TestStartDBRejoinsWithAnEmptyDatabaseOnlyFromItsRaftHeader(t *testing.T) {
	header := raftHeaderJSON(validClusterID, validServerID)
	for name, tt := range map[string]struct {
		tc      recoveryCase
		started bool
	}{
		"header and live quorum":    {tc: recoveryCase{emptyDB: true, header: header, env: liveQuorum}, started: true},
		"header, no peer reachable": {tc: recoveryCase{emptyDB: true, header: header}, started: true},
		"header, single node":       {tc: recoveryCase{emptyDB: true, header: header, nodes: "10.0.0.1"}},
		"no header, live quorum":    {tc: recoveryCase{emptyDB: true, env: liveQuorum}},
		"no header, no peer":        {tc: recoveryCase{emptyDB: true}},
	} {
		t.Run(name, func(t *testing.T) {
			started, dir, output := runRecovery(t, tt.tc)
			if started != tt.started {
				t.Fatalf("started = %t, want %t:\n%s", started, tt.started, output)
			}
			want := ""
			if tt.started {
				want = "rebuilt\n"
			}
			if got := readRecoveryFile(t, filepath.Join(dir, "ovnnb_db.db")); got != want {
				t.Fatalf("database = %q, want %q:\n%s", got, want, output)
			}
		})
	}
}
