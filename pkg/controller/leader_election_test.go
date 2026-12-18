package controller

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	coordinationv1 "k8s.io/api/coordination/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/leaderelection"
	"k8s.io/client-go/tools/leaderelection/resourcelock"
)

const (
	testLeaseNamespace = "kube-system"
	testLeaseName      = "fabric-controller"
)

// testLeaderElection keeps the timings short; it satisfies validate().
var testLeaderElection = LeaderElectionConfiguration{
	LeaseDuration: 2 * time.Second,
	RenewDeadline: time.Second,
	RetryPeriod:   250 * time.Millisecond,
}

// newLeaseClient returns a fake clientset whose Leases have resource
// versions and refuse an update with a stale one, like the API server.
func newLeaseClient() *fake.Clientset {
	client := fake.NewClientset()
	gvr := coordinationv1.SchemeGroupVersion.WithResource("leases")
	tracker := client.Tracker()
	var mu sync.Mutex
	version := 0

	client.PrependReactor("create", "leases", func(action k8stesting.Action) (bool, runtime.Object, error) {
		mu.Lock()
		defer mu.Unlock()
		lease := action.(k8stesting.CreateAction).GetObject().(*coordinationv1.Lease).DeepCopy()
		version++
		lease.ResourceVersion = strconv.Itoa(version)
		if err := tracker.Create(gvr, lease, lease.Namespace); err != nil {
			return true, nil, err
		}
		return true, lease, nil
	})
	client.PrependReactor("update", "leases", func(action k8stesting.Action) (bool, runtime.Object, error) {
		mu.Lock()
		defer mu.Unlock()
		lease := action.(k8stesting.UpdateAction).GetObject().(*coordinationv1.Lease).DeepCopy()
		current, err := tracker.Get(gvr, lease.Namespace, lease.Name)
		if err != nil {
			return true, nil, err
		}
		if current.(*coordinationv1.Lease).ResourceVersion != lease.ResourceVersion {
			return true, nil, k8serrors.NewConflict(gvr.GroupResource(), lease.Name, errors.New("the object has been modified"))
		}
		version++
		lease.ResourceVersion = strconv.Itoa(version)
		if err := tracker.Update(gvr, lease, lease.Namespace); err != nil {
			return true, nil, err
		}
		return true, lease, nil
	})
	return client
}

// stallingLock is a Lease lock whose API calls hang while the API server is
// unreachable for its process, until their context ends.
type stallingLock struct {
	resourcelock.Interface
	mu      sync.Mutex
	stalled chan struct{}
}

func (l *stallingLock) stall() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.stalled = make(chan struct{})
}

func (l *stallingLock) resume() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.stalled != nil {
		close(l.stalled)
		l.stalled = nil
	}
}

func (l *stallingLock) wait(ctx context.Context) error {
	l.mu.Lock()
	stalled := l.stalled
	l.mu.Unlock()
	if stalled == nil {
		return nil
	}
	select {
	case <-stalled:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (l *stallingLock) Get(ctx context.Context) (*resourcelock.LeaderElectionRecord, []byte, error) {
	if err := l.wait(ctx); err != nil {
		return nil, nil, err
	}
	return l.Interface.Get(ctx)
}

func (l *stallingLock) Create(ctx context.Context, record resourcelock.LeaderElectionRecord) error {
	if err := l.wait(ctx); err != nil {
		return err
	}
	return l.Interface.Create(ctx, record)
}

func (l *stallingLock) Update(ctx context.Context, record resourcelock.LeaderElectionRecord) error {
	if err := l.wait(ctx); err != nil {
		return err
	}
	return l.Interface.Update(ctx, record)
}

// leaders counts the candidates that act as leader and remembers whether two
// ever did at once.
type leaders struct {
	acting atomic.Int32
	split  atomic.Bool
}

// candidate is one fabric-controller process taking part in the election.
type candidate struct {
	identity string
	lock     *stallingLock
	cancel   context.CancelFunc
	done     chan struct{}

	mu      sync.Mutex
	leading bool
	stopped bool
	since   time.Time
}

func newLeaseLock(client *fake.Clientset, identity string) *stallingLock {
	return &stallingLock{Interface: &resourcelock.LeaseLock{
		LeaseMeta:  metav1.ObjectMeta{Namespace: testLeaseNamespace, Name: testLeaseName},
		Client:     client.CoordinationV1(),
		LockConfig: resourcelock.ResourceLockConfig{Identity: identity},
	}}
}

// startCandidate starts a process with the given Lease identity.
func startCandidate(t *testing.T, client *fake.Clientset, identity string, all *leaders) *candidate {
	t.Helper()
	c := &candidate{identity: identity, lock: newLeaseLock(client, identity), done: make(chan struct{})}
	elector, err := NewLeaderElector(c.lock, testLeaderElection, testLeaseName, leaderelection.LeaderCallbacks{
		OnStartedLeading: func(context.Context) {
			c.mu.Lock()
			defer c.mu.Unlock()
			if c.stopped {
				return
			}
			c.leading = true
			c.since = time.Now()
			if all.acting.Add(1) > 1 {
				all.split.Store(true)
			}
		},
		OnStoppedLeading: func() {
			c.mu.Lock()
			defer c.mu.Unlock()
			c.stopped = true
			if c.leading {
				c.leading = false
				all.acting.Add(-1)
			}
		},
	})
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	c.cancel = cancel
	go func() {
		defer close(c.done)
		elector.Run(ctx)
	}()
	t.Cleanup(c.stop)
	return c
}

// stop ends the process without giving up the Lease, like a crash.
func (c *candidate) stop() {
	c.cancel()
	<-c.done
}

func (c *candidate) isLeading() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.leading
}

func (c *candidate) leadingSince() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.since
}

func holderOf(t *testing.T, client *fake.Clientset) string {
	t.Helper()
	lease, err := client.CoordinationV1().Leases(testLeaseNamespace).Get(context.Background(), testLeaseName, metav1.GetOptions{})
	require.NoError(t, err)
	if lease.Spec.HolderIdentity == nil {
		return ""
	}
	return *lease.Spec.HolderIdentity
}

func waitLeading(t *testing.T, c *candidate) {
	t.Helper()
	require.Eventually(t, c.isLeading, 4*testLeaderElection.LeaseDuration, 10*time.Millisecond, "%s never became leader", c.identity)
}

func TestLeaderElectionIdentity(t *testing.T) {
	first := LeaderElectionIdentity("fabric-controller-x")
	second := LeaderElectionIdentity("fabric-controller-x")
	require.True(t, strings.HasPrefix(first, "fabric-controller-x_"), first)
	require.NotEqual(t, "fabric-controller-x", first)
	require.NotEqual(t, first, second, "each process needs its own identity")
}

func TestNewLeaderElectorDoesNotReleaseOnCancel(t *testing.T) {
	client := newLeaseClient()
	all := &leaders{}
	c := startCandidate(t, client, LeaderElectionIdentity("fabric-controller-x"), all)
	waitLeading(t, c)

	c.stop()
	require.Equal(t, c.identity, holderOf(t, client), "the elector cleared the Lease when it stopped; only ReleaseLease may")
}

func TestReleaseLease(t *testing.T) {
	client := newLeaseClient()
	ctx := context.Background()

	missing := newLeaseLock(client, "fabric-controller-x_1")
	released, err := ReleaseLease(ctx, missing)
	require.NoError(t, err)
	require.False(t, released, "there is no Lease to release")

	all := &leaders{}
	holder := startCandidate(t, client, "fabric-controller-y_1", all)
	waitLeading(t, holder)
	holder.stop()

	other := newLeaseLock(client, "fabric-controller-x_1")
	released, err = ReleaseLease(ctx, other)
	require.NoError(t, err)
	require.False(t, released, "a process released the Lease of another holder")
	require.Equal(t, holder.identity, holderOf(t, client))

	released, err = ReleaseLease(ctx, holder.lock)
	require.NoError(t, err)
	require.True(t, released)
	require.Empty(t, holderOf(t, client))
}

// TestLeaderElectionAfterRestartWithSamePodName replays N14: the API server
// stops answering the leader, another replica takes the Lease, the old
// leader gives up late and its container restarts in the same pod. Only one
// process may act as leader at any time and the Lease must stay with the
// replica that took it.
func TestLeaderElectionAfterRestartWithSamePodName(t *testing.T) {
	const restartedPod, otherPod = "fabric-controller-x", "fabric-controller-y"
	client := newLeaseClient()
	all := &leaders{}

	old := startCandidate(t, client, LeaderElectionIdentity(restartedPod), all)
	waitLeading(t, old)
	other := startCandidate(t, client, LeaderElectionIdentity(otherPod), all)

	// The API server stops answering the leader; it cannot renew.
	old.lock.stall()
	waitLeading(t, other)
	require.False(t, old.isLeading(), "the old leader still acts as leader after the Lease moved")

	// The API server answers again while the old process gives up and
	// exits; the late release must not clear the record of the new holder.
	old.lock.resume()
	released, err := ReleaseLease(context.Background(), old.lock)
	require.NoError(t, err)
	require.False(t, released)
	old.stop()
	require.Equal(t, other.identity, holderOf(t, client))

	// The container restarts in the same pod.
	restarted := startCandidate(t, client, LeaderElectionIdentity(restartedPod), all)
	require.Never(t, restarted.isLeading, 2*testLeaderElection.LeaseDuration, 20*time.Millisecond,
		"the restarted process took the Lease of %s", other.identity)
	require.True(t, other.isLeading())
	require.Equal(t, other.identity, holderOf(t, client))
	require.False(t, all.split.Load(), "two processes acted as leader at once")
}

// TestLeaderElectionRestartWaitsForLeaseExpiry checks that a container that
// restarts after a crash waits for the Lease of its previous process to
// expire like any other candidate, and that only one candidate then leads.
func TestLeaderElectionRestartWaitsForLeaseExpiry(t *testing.T) {
	const restartedPod, otherPod = "fabric-controller-x", "fabric-controller-y"

	t.Run("pod name as identity takes the Lease at once", func(t *testing.T) {
		// The identity used before N14: the restarted process takes the
		// record of its previous process for its own.
		client := newLeaseClient()
		all := &leaders{}
		crashed := startCandidate(t, client, restartedPod, all)
		waitLeading(t, crashed)
		crashed.stop()

		start := time.Now()
		restarted := startCandidate(t, client, restartedPod, all)
		waitLeading(t, restarted)
		require.Less(t, restarted.leadingSince().Sub(start), testLeaderElection.LeaseDuration/2)
	})

	t.Run("process identity waits for the Lease to expire", func(t *testing.T) {
		client := newLeaseClient()
		all := &leaders{}
		crashed := startCandidate(t, client, LeaderElectionIdentity(restartedPod), all)
		waitLeading(t, crashed)
		crashed.stop()

		start := time.Now()
		restarted := startCandidate(t, client, LeaderElectionIdentity(restartedPod), all)
		other := startCandidate(t, client, LeaderElectionIdentity(otherPod), all)
		require.Eventually(t, func() bool { return restarted.isLeading() || other.isLeading() },
			4*testLeaderElection.LeaseDuration, 10*time.Millisecond)

		leader := restarted
		if other.isLeading() {
			leader = other
		}
		require.GreaterOrEqual(t, leader.leadingSince().Sub(start), testLeaderElection.LeaseDuration-testLeaderElection.RetryPeriod,
			"%s took the Lease before the Lease of the crashed process expired", leader.identity)

		require.Never(t, func() bool { return restarted.isLeading() && other.isLeading() },
			testLeaderElection.LeaseDuration, 20*time.Millisecond)
		require.Equal(t, leader.identity, holderOf(t, client))
		require.False(t, all.split.Load(), "two processes acted as leader at once")
	})
}
