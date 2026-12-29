package handoff

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"testing"
	"time"

	coordination "k8s.io/api/coordination/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type memoryLease struct {
	row        coordination.Lease
	now        time.Duration
	delay      time.Duration
	fail, race bool
}

func newLease() *memoryLease {
	return &memoryLease{row: coordination.Lease{ObjectMeta: metav1.ObjectMeta{
		Name: leaseName, ResourceVersion: "1", UID: "one", Annotations: map[string]string{generationKey: "active"},
	}}}
}

func (m *memoryLease) candidate(name string) *elector {
	return &elector{client: m, now: func() (time.Duration, error) { return m.now, nil }, identity: name, generation: "active"}
}

func (m *memoryLease) Get(context.Context, string, metav1.GetOptions) (*coordination.Lease, error) {
	return m.row.DeepCopy(), nil
}

func (m *memoryLease) Update(_ context.Context, l *coordination.Lease, _ metav1.UpdateOptions) (*coordination.Lease, error) {
	v, _ := strconv.Atoi(m.row.ResourceVersion)
	if m.race {
		m.row.ResourceVersion = strconv.Itoa(v + 1)
	}
	if m.row.ResourceVersion != l.ResourceVersion {
		return nil, errors.New("conflict")
	}
	// Like the API, which keeps microseconds.
	raw, err := json.Marshal(l)
	if err != nil {
		return nil, err
	}
	m.row = coordination.Lease{}
	if err := json.Unmarshal(raw, &m.row); err != nil {
		return nil, err
	}
	m.row.ResourceVersion = strconv.Itoa(v + 1)
	m.now += m.delay
	if m.fail {
		return nil, errors.New("lost ack")
	}
	return m.row.DeepCopy(), nil
}

func expect(t *testing.T, c *elector, want time.Duration) {
	t.Helper()
	got, err := c.acquire(t.Context())
	if got != want || (err == nil) != (want > 0) {
		t.Fatalf("expected %v, got %v, %v", want, got, err)
	}
}

func TestExclusiveHandoff(t *testing.T) {
	m := newLease()
	first, next := m.candidate("first"), m.candidate("next")
	expect(t, first, 0)
	expect(t, next, 0)
	m.now += reservation
	expect(t, first, m.now+permit)
	expect(t, next, 0)
	m.now += time.Second
	expect(t, first, m.now+permit)
	m.now += reservation
	expect(t, next, 0) // new version restarts observation, regardless of timestamp
	m.now += reservation - 1
	expect(t, next, 0)
	m.now++
	expect(t, next, m.now+permit)
	expect(t, first, 0)
	expect(t, m.candidate("next"), 0) // restart with even the same identity
	m.row.UID = "replaced"
	expect(t, next, 0)
	m.row.Annotations[generationKey] = "closed"
	m.now += reservation
	expect(t, next, 0)
}

func TestWriterTenure(t *testing.T) {
	m := newLease()
	c := m.candidate("same")
	expect(t, c, 0)
	m.now += reservation
	expect(t, c, m.now+permit)
	first := c.writer
	m.now += time.Second
	expect(t, c, m.now+permit)
	if first == "" || c.writer != first {
		t.Fatal("writer must be stable during renewal")
	}
	c.abandon()
	m.now += time.Second
	expect(t, c, m.now+permit)
	if c.writer == first {
		t.Fatal("reused writer after a write without a certain outcome")
	}
	first = c.writer
	m.now += permit
	expect(t, c, m.now+permit)
	if c.writer == first {
		t.Fatal("reused writer after permit expiry")
	}
	last := c.writer
	m.row.UID = "replaced"
	expect(t, c, 0)
	m.now += reservation
	expect(t, c, m.now+permit)
	if c.writer == last {
		t.Fatal("reused writer after lease replacement")
	}
}

func TestHealthyStandbyPromotion(t *testing.T) {
	m := newLease()
	current, standby := m.candidate("bound"), m.candidate("backup")
	expect(t, current, 0)
	if !errors.Is(standby.standbyReady(t.Context(), 1), errStandby) {
		t.Fatal("standby contended immediately")
	}
	m.now += reservation
	expect(t, current, m.now+permit)
	if !errors.Is(standby.standbyReady(t.Context(), 1), errStandby) {
		t.Fatal("lease write did not reset standby observation")
	}
	m.now += reservation + 3*time.Second - 1
	if !errors.Is(standby.standbyReady(t.Context(), 1), errStandby) {
		t.Fatal("did not give the bound chassis priority")
	}
	m.now++
	if err := standby.standbyReady(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	// Recovery between eligibility and the CAS prevents promotion.
	expect(t, current, m.now+permit)
	expect(t, standby, 0)
	m.now += reservation + 3*time.Second
	if err := standby.standbyReady(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	expect(t, standby, m.now+permit)
	expect(t, current, 0)
	if !errors.Is(standby.standbyReady(t.Context(), 1), errStandby) {
		t.Fatal("promotion permitted another write before binding moved")
	}
}

func TestDelayedAndUncertainGrants(t *testing.T) {
	for _, mode := range []string{"delayed", "lost", "conflict", "deleted", "unchanged"} {
		t.Run(mode, func(t *testing.T) {
			m := newLease()
			c := m.candidate("owner")
			expect(t, c, 0)
			m.now += reservation
			switch mode {
			case "delayed":
				m.delay = permit
			case "lost":
				m.fail = true
			case "conflict":
				m.race = true
			case "deleted":
				stamp := metav1.Now()
				m.row.DeletionTimestamp = &stamp
			case "unchanged":
				c.client = unchanged{m}
			}
			expect(t, c, 0)
		})
	}
}

// A lost answer must not cost six seconds without any gateway. Only the very
// write that was sent counts, and only while nobody else has written.
func TestLostAnswerKeepsTheTenure(t *testing.T) {
	held := func(t *testing.T) (*memoryLease, *elector) {
		m := newLease()
		c := m.candidate("owner")
		expect(t, c, 0)
		m.now += reservation
		expect(t, c, m.now+permit)
		m.now += time.Second
		m.fail = true
		expect(t, c, 0)
		m.fail = false
		m.now += time.Second
		return m, c
	}
	t.Run("renewal", func(t *testing.T) {
		m, c := held(t)
		writer := c.writer
		next := m.candidate("next")
		expect(t, next, 0)
		expect(t, c, m.now+permit)
		if c.writer != writer {
			t.Fatal("changed writer within one tenure")
		}
		m.now += reservation
		expect(t, next, 0) // the renewal restarts its observation
	})
	t.Run("expired", func(t *testing.T) {
		m, c := held(t)
		writer := c.writer
		m.now += permit
		expect(t, c, m.now+permit)
		if c.writer == writer {
			t.Fatal("reused writer after permit expiry")
		}
	})
	t.Run("first write", func(t *testing.T) {
		m := newLease()
		c := m.candidate("owner")
		expect(t, c, 0)
		m.now += reservation
		m.fail = true
		expect(t, c, 0)
		m.fail = false
		expect(t, c, m.now+permit)
		if c.writer == "" {
			t.Fatal("no writer identity")
		}
	})
	for name, change := range map[string]func(*memoryLease){
		"other holder":    func(m *memoryLease) { other := "next"; m.row.Spec.HolderIdentity = &other },
		"other time":      func(m *memoryLease) { s := metav1.NewMicroTime(time.Now().Add(time.Second)); m.row.Spec.RenewTime = &s },
		"other term":      func(m *memoryLease) { *m.row.Spec.LeaseTransitions++ },
		"other challenge": func(m *memoryLease) { m.row.Annotations[challengeKey] = "x" },
		"other grant":     func(m *memoryLease) { m.row.Annotations[grantKey] = "x" },
		"recreated":       func(m *memoryLease) { m.row.UID = "two" },
	} {
		t.Run(name, func(t *testing.T) {
			m, c := held(t)
			change(m)
			m.row.ResourceVersion += "0"
			expect(t, c, 0)
			m.now += reservation - 1
			expect(t, c, 0)
		})
	}
	// Without an unanswered write even our own identity is a stranger.
	m, c := held(t)
	expect(t, c, m.now+permit)
	m.row.ResourceVersion += "0"
	expect(t, c, 0)
}

type unchanged struct{ *memoryLease }

func (m unchanged) Update(_ context.Context, l *coordination.Lease, _ metav1.UpdateOptions) (*coordination.Lease, error) {
	return l, nil
}

func TestMaintenanceInterlock(t *testing.T) {
	for _, mode := range []string{"normal", "uncertain", "paused"} {
		t.Run(mode, func(t *testing.T) {
			m := newLease()
			m.row.Annotations[generationKey] = "prepare"
			err := maintain(t.Context(), m, "prepare", 0, func() error {
				if !locked(&m.row) {
					t.Fatal("unlocked during mutation")
				}
				switch mode {
				case "uncertain":
					return errors.New("lost OVN connection")
				case "paused":
					m.row.ResourceVersion = "3"
					m.row.Annotations[generationKey] = "active"
					other := m.candidate("gateway")
					expect(t, other, 0)
					m.now += reservation * 2
					expect(t, other, 0)
				}
				return nil
			})
			if locked(&m.row) != (mode != "normal") || (err != nil) != (mode != "normal") {
				t.Fatalf("lock error: %v, %v", m.row, err)
			}
		})
	}
}
