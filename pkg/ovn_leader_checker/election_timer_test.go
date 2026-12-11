package ovn_leader_checker

import (
	"errors"
	"fmt"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
)

// clusterStatus is the cluster/status output of OVN 25.03 as seen on a
// single-member cluster, with the election timer substituted.
func clusterStatus(timer int) string {
	return fmt.Sprintf(`5b93
Name: OVN_Northbound
Cluster ID: 22ae (22ae1819-7f16-413c-8e6d-77e7cf7c620e)
Server ID: 5b93 (5b93aacf-d80a-4ebb-801c-89c96b4d1015)
Address: ssl:[10.0.0.11]:6643
Status: cluster member
Role: leader
Term: 2
Leader: self
Vote: self

Last Election won: 53805293 ms ago
Election timer: %d
Log: [2, 3842]
Entries not yet committed: 0
Entries not yet applied: 0
Connections:
Disconnections: 10291
Servers:
    5b93 (5b93 at ssl:[10.0.0.11]:6643) (self) next_index=3597 match_index=3841
`, timer)
}

// fakeRaft answers cluster/status and applies cluster/change-election-timer
// with the rule that ovsdb-server enforces: at most double in one change.
type fakeRaft struct {
	timer   int
	changes []int
	fail    error
}

func (f *fakeRaft) control(db, command string, args ...string) (string, error) {
	if db != "nb" || len(args) == 0 || args[0] != ovnnb.DatabaseName {
		return "", fmt.Errorf("unexpected target %s %v", db, args)
	}
	switch command {
	case "cluster/status":
		return clusterStatus(f.timer), nil
	case "cluster/change-election-timer":
		if f.fail != nil {
			return "election timer change pending", f.fail
		}
		next, err := strconv.Atoi(args[1])
		if err != nil {
			return "", err
		}
		if next > f.timer*2 {
			return "", fmt.Errorf("new election timer %d is more than double the current %d", next, f.timer)
		}
		f.timer = next
		f.changes = append(f.changes, next)
		return "change of election timer initiated.", nil
	}
	return "", fmt.Errorf("unexpected command %s", command)
}

func TestParseElectionTimer(t *testing.T) {
	timer, err := parseElectionTimer(clusterStatus(5000))
	require.NoError(t, err)
	require.Equal(t, 5000, timer)

	_, err = parseElectionTimer("Name: OVN_Northbound\nRole: follower\n")
	require.Error(t, err)
}

func TestValidateElectionTimer(t *testing.T) {
	for _, ms := range []int{0, 100, 5000, 600000} {
		require.NoError(t, validateElectionTimer(ms), ms)
	}
	for _, ms := range []int{-1, 1, 99, 600001} {
		require.Error(t, validateElectionTimer(ms), ms)
	}
}

func TestNextElectionTimer(t *testing.T) {
	tests := []struct{ current, target, want int }{
		{5000, 0, 0},
		{5000, 5000, 0},
		{1000, 10000, 2000},
		{8000, 10000, 10000},
		{10000, 5000, 5000},
	}
	for _, tt := range tests {
		require.Equal(t, tt.want, nextElectionTimer(tt.current, tt.target), "%d -> %d", tt.current, tt.target)
	}
}

func TestReconcileElectionTimerRaisesInSteps(t *testing.T) {
	raft := &fakeRaft{timer: 1000}
	for range 10 {
		_, err := reconcileElectionTimer(raft.control, "nb", ovnnb.DatabaseName, 10000)
		require.NoError(t, err)
	}
	require.Equal(t, []int{2000, 4000, 8000, 10000}, raft.changes, "one change per probe, never more than double")
	require.Equal(t, 10000, raft.timer)
}

func TestReconcileElectionTimerLowersInOneStep(t *testing.T) {
	raft := &fakeRaft{timer: 16000}
	_, err := reconcileElectionTimer(raft.control, "nb", ovnnb.DatabaseName, 5000)
	require.NoError(t, err)
	require.Equal(t, []int{5000}, raft.changes)
}

func TestReconcileElectionTimerKeepsTheTimerByDefault(t *testing.T) {
	raft := &fakeRaft{timer: 5000}
	_, err := reconcileElectionTimer(func(string, string, ...string) (string, error) {
		t.Fatal("the default must not touch the database")
		return "", nil
	}, "nb", ovnnb.DatabaseName, 0)
	require.NoError(t, err)

	_, err = reconcileElectionTimer(raft.control, "nb", ovnnb.DatabaseName, 5000)
	require.NoError(t, err)
	require.Empty(t, raft.changes, "a timer at its target is not changed")
}

func TestReconcileElectionTimerReportsAPendingChange(t *testing.T) {
	raft := &fakeRaft{timer: 1000, fail: errors.New("exit status 2")}
	_, err := reconcileElectionTimer(raft.control, "nb", ovnnb.DatabaseName, 4000)
	require.ErrorContains(t, err, "election timer change pending")
	require.Equal(t, 1000, raft.timer)
}
