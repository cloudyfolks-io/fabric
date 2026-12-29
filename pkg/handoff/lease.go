// Package handoff coordinates the single public uplink of an isolated OVN edge.
package handoff

import (
	"context"
	"errors"
	"fmt"
	"time"

	coordination "k8s.io/api/coordination/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/cloudyfolks-io/fabric/pkg/handoff/edge"
)

const (
	leaseName     = "fabric-handoff"
	generationKey = "fabric.cloudyfolks.io/handoff-generation"
	permit        = 3 * time.Second
	reservation   = 6 * time.Second
)

var errStandby = errors.New("waiting for exclusive ownership")

type leaseClient interface {
	Get(context.Context, string, metav1.GetOptions) (*coordination.Lease, error)
	Update(context.Context, *coordination.Lease, metav1.UpdateOptions) (*coordination.Lease, error)
}

// Only the Lease's UID and resourceVersion count. Wall times are for operators.
// Even an empty or recreated Lease must be observed unchanged for a full
// reservation before the first write. Each process has a fresh identity and
// compares the response to its last successful write before taking the fast
// renewal path. No contender releases a reservation early, even on shutdown.
type elector struct {
	service              *serviceAuthority
	client               leaseClient
	now                  func() (time.Duration, error)
	identity, generation string
	uid                  types.UID
	observed, written    string
	since                time.Duration
	writer               string
	lastPermit           time.Duration
	// A write without an answer. It may still have succeeded.
	unanswered *coordination.Lease
	// The highest sequence number that any own write needs.
	floor int64
	// The last permit covers a graph that is no longer the wanted one.
	outdated bool
	// The previous round ended with a permit. Only a hint to read ahead.
	held bool
	// The last verified northbound graph, valid while the leader still
	// reports its version.
	view *edge.Snapshot
}

func (e *elector) observe(ctx context.Context) (*coordination.Lease, time.Duration, error) {
	l, err := e.client.Get(ctx, leaseName, metav1.GetOptions{})
	if err != nil {
		return nil, 0, fmt.Errorf("read handoff lease: %w", err)
	}
	if l.UID == "" || l.ResourceVersion == "" || l.DeletionTimestamp != nil || locked(l) || e.generation == "" || l.Annotations[generationKey] != e.generation {
		return nil, 0, errors.New("missing, retiring or mismatched handoff lease")
	}
	now, err := e.now()
	if err != nil {
		return nil, 0, err
	}
	if e.uid != l.UID || e.observed != l.ResourceVersion || now < e.since {
		written := ""
		if now >= e.since && e.sent(l) {
			// Our own last write did succeed. Nobody can have held the Lease
			// since, because every other writer replaces the holder.
			written = l.ResourceVersion
		}
		e.uid, e.observed, e.since, e.written = l.UID, l.ResourceVersion, now, written
		e.unanswered = nil
	}
	return l, now, nil
}

// sent recognizes the exact content of the unanswered write. The identity is
// random for each process, the challenge and the nonce for each round.
func (e *elector) sent(l *coordination.Lease) bool {
	u := e.unanswered
	if u == nil || u.UID != l.UID || l.Spec.HolderIdentity == nil || *l.Spec.HolderIdentity != e.identity ||
		u.Spec.RenewTime == nil || l.Spec.RenewTime == nil || !u.Spec.RenewTime.Time.Truncate(time.Microsecond).Equal(l.Spec.RenewTime.Time) ||
		u.Spec.LeaseTransitions == nil || l.Spec.LeaseTransitions == nil || *u.Spec.LeaseTransitions != *l.Spec.LeaseTransitions {
		return false
	}
	return u.Annotations[challengeKey] == l.Annotations[challengeKey] && u.Annotations[grantKey] == l.Annotations[grantKey]
}

// Give the current OVN redirect owner first choice. If its uplink or local
// collector fails while Geneve remains healthy, the other gateways can
// eventually contend. A later acquire must still win the same Lease CAS.
func (e *elector) standbyReady(ctx context.Context, index int) error {
	_, now, err := e.observe(ctx)
	if err != nil {
		return err
	}
	if now-e.since < reservation+time.Duration(2+index)*time.Second {
		return errStandby
	}
	return nil
}

func (e *elector) acquire(ctx context.Context) (time.Duration, error) {
	l, now, err := e.observe(ctx)
	if err != nil {
		return 0, err
	}
	renewed := e.written == l.ResourceVersion && l.Spec.HolderIdentity != nil && *l.Spec.HolderIdentity == e.identity
	if !renewed && now-e.since < reservation {
		return 0, errStandby
	}
	spec := &l.Spec
	seconds := int32(reservation / time.Second)
	stamp := metav1.NewMicroTime(time.Now())
	if !renewed {
		spec.AcquireTime = &stamp
		var transitions int32
		if spec.LeaseTransitions != nil {
			transitions = *spec.LeaseTransitions
		}
		transitions++
		spec.LeaseTransitions = &transitions
	}
	spec.HolderIdentity = &e.identity
	spec.LeaseDurationSeconds = &seconds
	spec.RenewTime = &stamp
	// The next writer round invalidates the previous service challenge.
	delete(l.Annotations, challengeKey)
	delete(l.Annotations, grantKey)
	if e.service != nil {
		if !renewed {
			// Another writer may have asked since. Not after the write, whose
			// answer may be lost.
			e.service.slots = nil
		}
		e.service.challenge = newChallenge()
		l.Annotations[challengeKey] = e.service.challenge
	}
	// Start the local deadline BEFORE the compare-and-swap. A delayed ACK,
	// retransmit or descheduled process must consume the permit, never extend it.
	cutoff := now + permit
	out, err := e.client.Update(ctx, l, metav1.UpdateOptions{})
	if err != nil {
		e.unanswered = l
		return 0, fmt.Errorf("reserve handoff: %w", err)
	}
	e.unanswered = nil
	if out.UID != e.uid || out.ResourceVersion == "" || out.ResourceVersion == e.observed || out.DeletionTimestamp != nil || locked(out) ||
		out.Annotations[generationKey] != e.generation || out.Spec.HolderIdentity == nil || *out.Spec.HolderIdentity != e.identity {
		return 0, errors.New("lease update was not confirmed")
	}
	// Force a new OVN revision for each tenure, including a return to the
	// same process after its old permit elapsed or the Lease was recreated.
	if !renewed || now >= e.lastPermit {
		e.writer = e.identity + "/" + string(out.UID) + "/" + out.ResourceVersion
	}
	e.lastPermit = cutoff
	e.since = now
	e.observed, e.written = out.ResourceVersion, out.ResourceVersion
	if err := before(e.now, cutoff); err != nil {
		return 0, err
	}
	return cutoff, nil
}

// abandon ends the tenure of the writer after a write that may have succeeded
// without its sequence number. Under the same writer the next round would find
// nothing to write, and take an older number that every chassis has reached.
func (e *elector) abandon() { e.lastPermit = 0 }

func before(clock func() (time.Duration, error), deadline time.Duration) error {
	now, err := clock()
	if err != nil {
		return err
	}
	if now >= deadline {
		return errors.New("gateway permit expired")
	}
	return nil
}
