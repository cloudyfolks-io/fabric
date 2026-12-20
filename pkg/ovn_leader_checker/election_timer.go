package ovn_leader_checker

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"

	"k8s.io/klog/v2"

	"github.com/cloudyfolks-io/fabric/pkg/ovs"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnsb"
)

// The range that ovsdb-server accepts for the raft election timer.
const (
	minElectionTimerMs = 100
	maxElectionTimerMs = 600000
)

var electionTimerPattern = regexp.MustCompile(`(?m)^Election timer:\s*(\d+)\s*$`)

// validateElectionTimer accepts 0, which keeps the current timer, or a value
// that ovsdb-server accepts.
func validateElectionTimer(ms int) error {
	if ms == 0 || (ms >= minElectionTimerMs && ms <= maxElectionTimerMs) {
		return nil
	}
	return fmt.Errorf("electionTimer must be 0 (keep the current timer) or from %d to %d milliseconds, got %d", minElectionTimerMs, maxElectionTimerMs, ms)
}

// parseElectionTimer reads the "Election timer" line of cluster/status.
func parseElectionTimer(status string) (int, error) {
	match := electionTimerPattern.FindStringSubmatch(status)
	if match == nil {
		return 0, errors.New("no election timer in cluster status")
	}
	return strconv.Atoi(match[1])
}

// nextElectionTimer returns the value to request next on the way from current
// to target, or 0 when nothing is left to do. ovsdb-server refuses to more
// than double the timer in one change, so a raise takes several steps; a
// lower value is accepted in one.
func nextElectionTimer(current, target int) int {
	switch {
	case target == 0 || current == target:
		return 0
	case target < current:
		return target
	default:
		return min(target, current*2)
	}
}

type dbControlFunc func(db, command string, args ...string) (string, error)

// reconcileElectionTimer moves the election timer of one clustered database
// one step towards target. Only the leader may change it, so the caller runs
// it on the leader only. A change is replicated through raft and kept on
// disk, so it survives restarts and leader changes; the next probe takes the
// next step until the timer reaches target.
func reconcileElectionTimer(control dbControlFunc, db, database string, target int) (int, error) {
	if target == 0 {
		return 0, nil
	}
	status, err := control(db, "cluster/status", database)
	if err != nil {
		return 0, fmt.Errorf("read cluster status of %s: %w: %s", database, err, status)
	}
	current, err := parseElectionTimer(status)
	if err != nil {
		return 0, fmt.Errorf("read election timer of %s: %w", database, err)
	}
	next := nextElectionTimer(current, target)
	if next == 0 {
		return current, nil
	}
	if output, err := control(db, "cluster/change-election-timer", database, strconv.Itoa(next)); err != nil {
		return current, fmt.Errorf("change election timer of %s from %d to %d ms: %w: %s", database, current, next, err, output)
	}
	klog.Infof("changed election timer of %s from %d to %d ms, target %d ms", database, current, next, target)
	return next, nil
}

func reconcileElectionTimers(cfg *Configuration, nbLeader, sbLeader bool) {
	if cfg.ElectionTimer == 0 {
		return
	}
	if nbLeader {
		if _, err := reconcileElectionTimer(ovs.OvnDatabaseControl, "nb", ovnnb.DatabaseName, cfg.ElectionTimer); err != nil {
			klog.Error(err)
		}
	}
	if sbLeader {
		if _, err := reconcileElectionTimer(ovs.OvnDatabaseControl, "sb", ovnsb.DatabaseName, cfg.ElectionTimer); err != nil {
			klog.Error(err)
		}
	}
}
