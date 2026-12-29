package handoff

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	coordination "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/cloudyfolks-io/fabric/pkg/handoff/collector"
	"github.com/cloudyfolks-io/fabric/pkg/handoff/edge"
	"github.com/cloudyfolks-io/fabric/pkg/handoff/signal"
)

type fixedElection struct{ term signal.Election }

func (r *fixedElection) Read(context.Context) (signal.Election, error) { return r.term, nil }

type observedLeases struct {
	*memoryLease
	reports map[string]*coordination.Lease
}

func (m observedLeases) Get(ctx context.Context, key string, opts metav1.GetOptions) (*coordination.Lease, error) {
	if l := m.reports[key]; l != nil {
		return l.DeepCopy(), nil
	}
	return m.memoryLease.Get(ctx, key, opts)
}

func TestServiceRequiresMatchingFreshEvidence(t *testing.T) {
	var c Config
	c.Gateways = []string{"gw1", "gw2", "gw3"}
	c.Edge.Chassis = []string{"a", "b", "c"}
	c.Collector.Speakers = []string{"100.65.0.11", "100.65.0.12", "100.65.0.13"}
	const ip = "192.0.2.2"
	c.Edge.Service = &edge.Service{IP: ip}
	votes := observedLeases{newLease(), make(map[string]*coordination.Lease)}
	e := votes.candidate("gw1")
	e.client = votes
	reader := &fixedElection{signal.Election{Index: 1, UID: "kube-vip-term"}}
	e.service = &serviceAuthority{reader: reader}
	expect(t, e, 0)
	votes.now += reservation
	expect(t, e, votes.now+permit)
	for i := range c.Gateways {
		l := newLease().row
		raw, err := json.Marshal(serviceReport{Challenge: e.service.challenge, Nonce: c.Gateways[i], Node: i, Speaker: 1, Local: i == 1})
		require.NoError(t, err)
		l.Annotations[reportKey] = string(raw)
		votes.reports[reportName(i)] = &l
	}
	fresh := func() map[string]edge.Advertisement {
		return map[string]edge.Advertisement{ip: {Service: true, Chassis: "b", NextHop: c.Collector.Speakers[1]}, "192.0.2.3": {Chassis: "a"}}
	}
	up := map[string]bool{"a": true, "b": true}
	r := fresh()
	grant := c.selectService(t.Context(), e, r, up)
	require.NotNil(t, grant)
	require.Equal(t, "gw2", grant.Nonce)
	require.True(t, c.recheckService(grant, e.service.election(t.Context()), r, up))
	require.False(t, c.recheckService(grant, nil, fresh(), up), "accepted an unread election")
	require.False(t, c.recheckService(nil, e.service.election(t.Context()), fresh(), up))
	reader.term.Transitions++
	require.False(t, c.recheckService(grant, e.service.election(t.Context()), r, up))
	require.NotContains(t, r, ip)
	require.Contains(t, r, "192.0.2.3")

	for _, fault := range []string{"peer", "unreachable", "wrong node", "stale", "missing", "generation", "other holder"} {
		t.Run(fault, func(t *testing.T) {
			orig := votes.reports[reportName(2)]
			slot := orig.DeepCopy()
			votes.reports[reportName(2)] = slot
			defer func() { votes.reports[reportName(2)] = orig; up["b"] = true; reader.term.Index = 1 }()
			r := fresh()
			switch fault {
			case "peer":
				r[ip] = edge.Advertisement{Service: true, Chassis: "b", NextHop: c.Collector.Speakers[0]}
			case "unreachable":
				delete(up, "b")
			case "generation":
				slot.Annotations[generationKey] = "closed"
			case "other holder":
				reader.term.Index = 0
			case "missing":
				slot.UID = ""
			case "stale":
				slot.Annotations[reportKey] = "{}"
			case "wrong node":
				slot.Annotations[reportKey] = votes.reports[reportName(1)].Annotations[reportKey]
			}
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
			defer cancel()
			require.Nil(t, c.selectService(ctx, e, r, up))
			require.NotContains(t, r, ip)
			require.Contains(t, r, "192.0.2.3")
		})
	}
}

// One round of the writer. Each gateway in answers reports on the challenge.
type panel struct {
	t     *testing.T
	votes observedLeases
	e     *elector
	c     Config
	last  map[int]string
	wait  time.Duration
}

const panelVIP = "192.0.2.2"

func newPanel(t *testing.T, n int) *panel {
	p := &panel{t: t, last: make(map[int]string), wait: 300 * time.Millisecond, votes: observedLeases{newLease(), make(map[string]*coordination.Lease)}}
	for i := range n {
		p.c.Gateways = append(p.c.Gateways, fmt.Sprintf("gw%d", i+1))
		p.c.Edge.Chassis = append(p.c.Edge.Chassis, fmt.Sprintf("ch%d", i+1))
		p.c.Collector.Speakers = append(p.c.Collector.Speakers, fmt.Sprintf("100.65.0.%d", i+11))
		l := newLease().row
		p.votes.reports[reportName(i)] = &l
	}
	p.c.Edge.Service = &edge.Service{IP: panelVIP}
	p.e = p.votes.candidate("gw1")
	p.e.client = p.votes
	p.e.service = &serviceAuthority{reader: &fixedElection{signal.Election{Index: 0, UID: "term"}}}
	expect(t, p.e, 0)
	p.votes.now += reservation
	return p
}

func (p *panel) write(i int, r serviceReport) {
	r.Last, p.last[i] = p.last[i], r.Challenge
	raw, err := json.Marshal(r)
	require.NoError(p.t, err)
	l := p.votes.reports[reportName(i)]
	l.ResourceVersion += "1"
	l.Annotations[reportKey] = string(raw)
}

func (p *panel) round(answers ...int) bool {
	expect(p.t, p.e, p.votes.now+permit)
	for _, i := range answers {
		p.write(i, serviceReport{Challenge: p.e.service.challenge, Nonce: newChallenge(), Node: i, Local: i == 0})
	}
	return p.ask()
}

// The writer waits up to p.wait for the answers it needs.
func (p *panel) ask() bool {
	routes := map[string]edge.Advertisement{panelVIP: {Service: true, Chassis: "ch1", NextHop: p.c.Collector.Speakers[0]}}
	ctx, cancel := context.WithTimeout(p.t.Context(), p.wait)
	defer cancel()
	granted := p.c.selectService(ctx, p.e, routes, map[string]bool{"ch1": true}) != nil
	_, published := routes[panelVIP]
	require.Equal(p.t, granted, published)
	return granted
}

func (p *panel) turn(want bool, why string, answers ...int) {
	p.t.Helper()
	if !want {
		p.wait = 10 * time.Millisecond
	}
	require.Equal(p.t, want, p.round(answers...), why)
	p.wait = 300 * time.Millisecond
	p.votes.now += time.Second
}

func TestDeadGatewayIsLeftOut(t *testing.T) {
	// Until the third gateway has been silent for a full permit.
	left := func(t *testing.T) *panel {
		p := newPanel(t, 3)
		p.turn(true, "healthy", 0, 1, 2)
		for range 2 {
			p.turn(false, "left out a gateway that may still hold a permit", 0, 1)
		}
		p.turn(true, "kept waiting for a dead gateway", 0, 1)
		return p
	}
	t.Run("return", func(t *testing.T) {
		p := left(t)
		for range 3 {
			// It fails again and again. Nothing depends on it.
			p.turn(true, "", 0, 1, 2)
			p.turn(true, "withdrew the address for an unstable gateway", 0, 1)
		}
		for range probation/time.Second + 2 {
			p.turn(true, "", 0, 1, 2)
		}
		p.turn(false, "a gateway that returned must answer again", 0, 1)
	})
	t.Run("late answers", func(t *testing.T) {
		p := left(t)
		for range probation/time.Second + 2 {
			p.turn(true, "", 0, 1)
			p.write(2, serviceReport{Challenge: p.e.service.challenge, Nonce: "n", Node: 2})
		}
		p.turn(false, "ignored a gateway that answers each question", 0, 1)
	})
	for name, r := range map[string]serviceReport{
		"objection":       {Node: 2, Speaker: -1, Local: true},
		"broken listener": {Node: 2, Speaker: 2, Local: true},
		"other listener":  {Nonce: "n", Node: 2, Speaker: 1},
		"second listener": {Nonce: "n", Node: 2, Speaker: 2, Local: true},
	} {
		t.Run(name, func(t *testing.T) {
			p := left(t)
			expect(t, p.e, p.votes.now+permit)
			for i := range 2 {
				p.write(i, serviceReport{Challenge: p.e.service.challenge, Nonce: "n", Node: i, Local: i == 0})
			}
			r.Challenge = p.e.service.challenge
			p.write(2, r)
			require.False(t, p.ask())
			p.votes.now += time.Second
			// The same after its question is over, as from a slow host.
			p = left(t)
			for range 5 {
				r.Challenge = p.e.service.challenge
				p.write(2, r)
				p.turn(false, "ignored a late objection", 0, 1)
			}
			p.turn(false, "", 0, 1)
			p.turn(false, "", 0, 1)
			p.turn(true, "an objection outlived its host", 0, 1)
		})
	}
	t.Run("majority", func(t *testing.T) {
		p := left(t)
		for range 6 {
			p.turn(false, "continued alone", 0)
		}
	})
	t.Run("listener", func(t *testing.T) {
		p := newPanel(t, 3)
		for range 6 {
			p.turn(false, "granted without the listener itself", 1, 2)
		}
	})
	t.Run("tenure", func(t *testing.T) {
		p := left(t)
		writer := p.e.writer
		p.votes.now += permit
		p.turn(true, "forgot a dead gateway although nobody else wrote", 0, 1)
		require.NotEqual(t, writer, p.e.writer)
		other := p.votes.candidate("gw2")
		expect(t, other, 0)
		p.votes.now += reservation
		expect(t, other, p.votes.now+permit)
		expect(t, p.e, 0)
		p.votes.now += reservation
		p.turn(false, "kept what it knew from before another writer", 0, 1)
		// The same if the answer to the first write back is lost.
		p = left(t)
		other = p.votes.candidate("gw2")
		expect(t, other, 0)
		p.votes.now += reservation
		expect(t, other, p.votes.now+permit)
		expect(t, p.e, 0)
		p.votes.now += reservation
		p.e.client = lostAnswer{p.votes}
		_, err := p.e.acquire(t.Context())
		require.Error(t, err)
		p.e.client = p.votes
		p.votes.now += time.Second
		p.turn(false, "kept what it knew from before another writer after a lost answer", 0, 1)
		p.turn(false, "", 0, 1)
	})
	// Nobody waits for the third gateway, so its answers may be seen late.
	t.Run("probation", func(t *testing.T) {
		for name, test := range map[string]struct {
			early, late func(round int) bool
			ends        bool
		}{
			"early":     {early: func(int) bool { return true }, ends: true},
			"late":      {late: func(int) bool { return true }, ends: true},
			"alternate": {early: func(i int) bool { return i%2 == 0 }, late: func(i int) bool { return i%2 == 1 }, ends: true},
			"half":      {early: func(i int) bool { return i%2 == 0 }},
			"half late": {late: func(i int) bool { return i%2 == 0 }},
			"most":      {early: func(i int) bool { return i%5 != 0 }},
		} {
			t.Run(name, func(t *testing.T) {
				p := left(t)
				start, rounds := p.votes.now, 0
				for ; rounds < 40 && p.e.service.slots[2].optional; rounds++ {
					answers := []int{0, 1}
					if test.early != nil && test.early(rounds) {
						answers = append(answers, 2)
					}
					granted := p.round(answers...)
					require.True(t, granted || !p.e.service.slots[2].optional)
					p.votes.now += time.Second
					if test.late != nil && test.late(rounds) {
						p.write(2, serviceReport{Challenge: p.e.service.challenge, Nonce: "n", Node: 2})
					}
				}
				require.Equal(t, test.ends, rounds < 40)
				if test.ends {
					require.GreaterOrEqual(t, p.votes.now-start, 6*time.Second)
					require.LessOrEqual(t, rounds, 10)
				}
			})
		}
	})
	t.Run("lost path", func(t *testing.T) {
		p := newPanel(t, 3)
		p.turn(true, "", 0, 1, 2)
		p.turn(false, "", 0, 1)
		p.votes.now += time.Second
		require.Nil(t, p.c.selectService(t.Context(), p.e, map[string]edge.Advertisement{}, nil))
		p.turn(false, "counted silence without a path", 0, 1)
		p = left(t)
		require.Nil(t, p.c.selectService(t.Context(), p.e, map[string]edge.Advertisement{}, nil))
		p.turn(true, "forgot a dead gateway", 0, 1)
		p.write(2, serviceReport{Challenge: "another", Node: 2, Speaker: 2, Local: true})
		require.Nil(t, p.c.selectService(t.Context(), p.e, map[string]edge.Advertisement{}, nil))
		p.turn(false, "missed an objection from the time without a path", 0, 1)
		// It is asked anew, for the full time.
		p = newPanel(t, 3)
		p.turn(true, "", 0, 1, 2)
		p.turn(false, "", 0, 1)
		p.turn(false, "", 0, 1)
		require.Nil(t, p.c.selectService(t.Context(), p.e, map[string]edge.Advertisement{}, nil))
		p.turn(false, "counted questions from before the lost path", 0, 1)
		p.turn(false, "", 0, 1)
		p.turn(false, "", 0, 1)
		p.turn(true, "", 0, 1)
	})
	t.Run("two of five", func(t *testing.T) {
		p := newPanel(t, 5)
		for range 3 {
			p.turn(false, "", 0, 1, 2)
		}
		p.turn(true, "", 0, 1, 2)
		for range 4 {
			p.turn(false, "continued with two of five", 0, 1)
		}
	})
	// A slow writer asks seldom. Time alone is not silence.
	t.Run("seldom", func(t *testing.T) {
		p := newPanel(t, 3)
		require.True(t, p.round(0, 1, 2))
		for range 2 {
			p.votes.now += permit - 1
			require.False(t, p.round(0, 1), "one missed question")
		}
		p.votes.now += permit - 1
		require.True(t, p.round(0, 1))
	})
}

// The slot of the second gateway, and a filter that only counts.
func TestListenerObjectsToASecondClaim(t *testing.T) {
	fault := errors.New("no database")
	for _, test := range []struct {
		name string
		finding
		writes, objects, shuts, arms bool
	}{
		{name: "listener", finding: finding{speaker: 1, local: true}, writes: true, arms: true},
		{name: "other listener", finding: finding{speaker: 0}, writes: true, shuts: true},
		{name: "route without BGP", finding: finding{speaker: -1, local: true}, writes: true, objects: true, shuts: true},
		{name: "route, other speaker", finding: finding{speaker: 0, local: true}, writes: true, objects: true, shuts: true},
		{name: "BGP without route", finding: finding{speaker: 1}, writes: true, objects: true, shuts: true},
		{name: "two speakers", finding: finding{speaker: -1, contested: true}, writes: true, objects: true, shuts: true},
		{name: "unregistered route", finding: finding{speaker: 0, contested: true, broken: signal.ErrConflict}, writes: true, objects: true, shuts: true},
		{name: "broken listener", finding: finding{speaker: 1, local: true, broken: fault}, writes: true, objects: true, shuts: true},
		{name: "broken, BGP names it", finding: finding{speaker: 1, broken: fault}, writes: true, objects: true, shuts: true},
		{name: "no path at all", finding: finding{speaker: -1}},
		{name: "broken elsewhere", finding: finding{speaker: 0, broken: fault}},
	} {
		t.Run(test.name, func(t *testing.T) {
			own := newLease()
			l := &listener{client: timely{own}, generation: "active", index: 1, challenge: "c"}
			shuts := 0
			l.shut = func() error { shuts++; return nil }
			lease := newLease().row
			holder := "writer"
			lease.Spec.HolderIdentity = &holder
			// The observation used up its time.
			ctx, cancel := context.WithCancel(t.Context())
			if test.broken != nil {
				cancel()
			}
			defer cancel()
			err := l.conclude(ctx, &lease, time.Second, test.finding)
			require.Equal(t, test.objects || !test.writes, err != nil)
			require.Equal(t, test.shuts, shuts > 0)
			require.Equal(t, test.arms, l.nonce != "")
			raw, written := own.row.Annotations[reportKey]
			require.Equal(t, test.writes, written)
			if !written {
				return
			}
			var r serviceReport
			require.NoError(t, json.Unmarshal([]byte(raw), &r))
			for owner := range 3 {
				require.Equal(t, !test.objects && owner == test.speaker, r.valid("c", 1, owner))
			}
			if test.arms {
				require.Equal(t, r.Nonce, l.nonce)
				require.Equal(t, time.Second+servicePermit, l.deadline)
			}
			require.Equal(t, map[bool]string{true: "c"}[!test.objects], l.last)
			require.Empty(t, r.Last)
			if !test.objects {
				l.challenge = "d"
				require.NoError(t, l.conclude(t.Context(), &lease, time.Second, test.finding))
				require.NoError(t, json.Unmarshal([]byte(own.row.Annotations[reportKey]), &r))
				require.Equal(t, "c", r.Last)
			}
			// Closed before the request, because nothing else closes it then.
			own.fail, shuts, l.nonce = true, 0, ""
			require.Error(t, l.conclude(t.Context(), &lease, time.Second, test.finding))
			require.Equal(t, test.shuts, shuts > 0)
			require.Empty(t, l.nonce)
		})
	}
}

// Each source counts, whatever happens to the others.
func TestListenerCollectsEveryClaim(t *testing.T) {
	const own, other, unknown = "ch2", "ch1", ""
	fault := errors.New("no database")
	path := func(chassis, speaker string) map[string]edge.Advertisement {
		return map[string]edge.Advertisement{panelVIP: {Service: true, Chassis: chassis, NextHop: speaker}}
	}
	for _, test := range []struct {
		name            string
		local           bool
		table, bgp, ovs error
		routes          map[string]edge.Advertisement
		objects         bool
	}{
		{name: "conflict", table: signal.ErrConflict, routes: path(other, "s1"), objects: true},
		{name: "conflict, no BGP", table: signal.ErrConflict, bgp: fault, objects: true},
		{name: "conflict, no attachment", table: signal.ErrConflict, ovs: fault, routes: path(other, "s1"), objects: true},
		{name: "several speakers", routes: path(unknown, ""), objects: true},
		{name: "several speakers, no attachment", ovs: fault, routes: path(unknown, ""), objects: true},
		{name: "own speaker, no table", table: fault, routes: path(own, "s2"), objects: true},
		{name: "own speaker, no attachment", ovs: fault, routes: path(own, "s2"), objects: true},
		{name: "own route, no attachment", local: true, ovs: fault, routes: path(own, "s2"), objects: true},
		{name: "own route, no BGP", local: true, bgp: fault, objects: true},
		{name: "no claim, no table", table: fault, routes: path(other, "s1")},
		{name: "no claim, no attachment", ovs: fault, routes: path(other, "s1")},
		{name: "no claim, no BGP", bgp: fault},
	} {
		t.Run(test.name, func(t *testing.T) {
			row := newLease()
			holder := "writer"
			row.row.Spec.HolderIdentity = &holder
			row.row.Annotations[challengeKey] = "c"
			l := &listener{client: timely{row}, generation: "active", index: 1, shut: func() error { return nil }}
			l.cfg.Edge.Service = &edge.Service{IP: panelVIP, Device: "dummy"}
			l.cfg.Edge.Chassis, l.cfg.Collector.Speakers = []string{other, own}, []string{"s1", "s2"}
			l.table = func(ip, device string) (bool, error) {
				require.Equal(t, []string{panelVIP, "dummy"}, []string{ip, device})
				return test.local, test.table
			}
			l.paths = func(context.Context) (map[string]edge.Advertisement, error) { return test.routes, test.bgp }
			objection := func() bool {
				var r serviceReport
				raw, written := row.row.Annotations[reportKey]
				require.True(t, !written || json.Unmarshal([]byte(raw), &r) == nil && r.Challenge == "c" && r.Nonce == "")
				delete(row.row.Annotations, reportKey)
				return written
			}
			lease := row.row
			require.Error(t, l.witness(t.Context(), &lease, 0, func(also func() error) error { return errors.Join(test.ovs, also()) }))
			require.Equal(t, test.objects, objection())
			if test.ovs != nil {
				// The same before there is any attachment.
				l.shut = func() error { return errors.New("closed filter") }
				require.ErrorIs(t, l.protest(t.Context(), test.ovs), test.ovs)
				require.Equal(t, test.objects, objection())
			}
		})
	}
}

// lostAnswer writes, but nobody hears about it.
type lostAnswer struct{ observedLeases }

func (m lostAnswer) Update(ctx context.Context, l *coordination.Lease, o metav1.UpdateOptions) (*coordination.Lease, error) {
	if _, err := m.observedLeases.Update(ctx, l, o); err != nil {
		return nil, err
	}
	return nil, errors.New("lost")
}

// While OVS hangs, and not after the listener has its attachment.
func TestObjectsUntilAttached(t *testing.T) {
	row := newLease()
	holder, writes := "writer", make(chan string, 100)
	row.row.Spec.HolderIdentity = &holder
	row.row.Annotations[challengeKey] = "c"
	l := &listener{client: counted{row, writes}, generation: "active", index: 1}
	l.cfg.Edge.Service = &edge.Service{IP: panelVIP}
	l.table = func(string, string) (bool, error) { return false, signal.ErrConflict }
	var busy atomic.Bool
	l.paths = func(context.Context) (map[string]edge.Advertisement, error) {
		busy.Store(true)
		defer busy.Store(false)
		time.Sleep(5 * time.Millisecond)
		return nil, errors.New("none")
	}
	attached := l.protesting(t.Context(), time.Millisecond)
	for range 5 {
		var r serviceReport
		require.NoError(t, json.Unmarshal([]byte(<-writes), &r))
		require.Equal(t, "c", r.Challenge)
		require.Empty(t, r.Nonce)
	}
	for !busy.Load() {
		time.Sleep(time.Millisecond)
	}
	attached()
	require.False(t, busy.Load(), "a late objection may follow the first report")
	for len(writes) > 0 {
		<-writes
	}
	time.Sleep(20 * time.Millisecond)
	require.Empty(t, writes)
	require.Empty(t, l.challenge, "the listener itself must begin anew")
	attached()
}

// An attempt can fail faster than the API answers one objection.
func TestObjectsThroughFailingAttempts(t *testing.T) {
	row := newLease()
	holder, writes := "writer", make(chan string, 100)
	row.row.Spec.HolderIdentity = &holder
	row.row.Annotations[challengeKey] = "c"
	attempts := 0
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		supervise(ctx, time.Millisecond, func() *listener {
			attempts++
			l := &listener{client: distant{counted{row, writes}}, generation: "active", index: 1}
			l.cfg.Edge.Service = &edge.Service{IP: panelVIP}
			l.table = func(string, string) (bool, error) { return false, signal.ErrConflict }
			l.paths = func(context.Context) (map[string]edge.Advertisement, error) { return nil, errors.New("none") }
			return l
		})
	}()
	for range 3 {
		select {
		case raw := <-writes:
			var r serviceReport
			require.NoError(t, json.Unmarshal([]byte(raw), &r))
			require.Equal(t, "c", r.Challenge)
			require.Empty(t, r.Nonce)
		case <-time.After(5 * time.Second):
			require.Fail(t, "no objection")
		}
	}
	cancel()
	<-done
	require.Greater(t, attempts, 3)
}

type distant struct{ counted }

func (d distant) Get(ctx context.Context, name string, o metav1.GetOptions) (*coordination.Lease, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(100 * time.Millisecond):
		return d.counted.Get(ctx, name, o)
	}
}

type counted struct {
	*memoryLease
	writes chan string
}

func (m counted) Update(ctx context.Context, l *coordination.Lease, o metav1.UpdateOptions) (*coordination.Lease, error) {
	out, err := m.memoryLease.Update(ctx, l, o)
	m.writes <- l.Annotations[reportKey]
	return out, err
}

func TestSeveralPathsAreNoAbsence(t *testing.T) {
	c := Config{}
	c.Edge.Service = &edge.Service{IP: panelVIP}
	c.Edge.Chassis, c.Collector.Speakers = []string{"ch1", "ch2"}, []string{"s1", "s2"}
	require.Empty(t, c.advertised(nil))
	for path, want := range map[collector.Path]edge.Advertisement{
		{Peer: "s2", NextHop: "s2"}: {Service: true, Chassis: "ch2", NextHop: "s2"},
		{}:                          {Service: true},
		{Peer: "s2", NextHop: "s1"}: {Service: true},
		{Peer: "s3", NextHop: "s3"}: {Service: true},
	} {
		routes := c.advertised(map[string]collector.Path{panelVIP: path, "192.0.2.3": {}})
		require.Equal(t, map[string]edge.Advertisement{panelVIP: want}, routes)
		require.Equal(t, want.Chassis != "", c.candidate(routes) >= 0)
	}
}

// client-go reads both when it makes its transport.
func TestDeadConnectionsAreGivenUp(t *testing.T) {
	for _, limit := range []string{"HTTP2_READ_IDLE_TIMEOUT_SECONDS", "HTTP2_PING_TIMEOUT_SECONDS"} {
		t.Setenv(limit, "")
	}
	require.NoError(t, impatient())
	require.Equal(t, "1", os.Getenv("HTTP2_READ_IDLE_TIMEOUT_SECONDS"))
	require.Equal(t, "1", os.Getenv("HTTP2_PING_TIMEOUT_SECONDS"))
}

// timely fails like a client whose context is over.
type timely struct{ *memoryLease }

func (m timely) Get(ctx context.Context, name string, o metav1.GetOptions) (*coordination.Lease, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return m.memoryLease.Get(ctx, name, o)
}

func (m timely) Update(ctx context.Context, l *coordination.Lease, o metav1.UpdateOptions) (*coordination.Lease, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return m.memoryLease.Update(ctx, l, o)
}

func TestServiceLeaseCASAndLostReply(t *testing.T) {
	for _, fault := range []string{"none", "race", "unknown outcome", "recreated", "stale challenge", "expired", "zero sequence"} {
		t.Run(fault, func(t *testing.T) {
			m := newLease()
			e := m.candidate("owner")
			e.service = &serviceAuthority{}
			expect(t, e, 0)
			m.now += reservation
			cutoff := m.now + permit
			expect(t, e, cutoff)
			round := &serviceRound{Election: signal.Election{Index: 1, UID: "election"}, Nonce: newChallenge()}
			seq := int64(14)
			switch fault {
			case "race":
				m.race = true
			case "unknown outcome":
				m.fail = true
			case "recreated":
				m.row.UID = "two"
			case "stale challenge":
				m.row.Annotations[challengeKey] = "stale"
			case "expired":
				m.now = cutoff
			case "zero sequence":
				seq = 0
			}
			err := e.issue(t.Context(), round, seq, cutoff)
			if fault == "none" {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
			if fault != "none" && fault != "unknown outcome" {
				require.NotContains(t, m.row.Annotations, grantKey)
				return
			}
			var grant serviceGrant
			require.NoError(t, json.Unmarshal([]byte(m.row.Annotations[grantKey]), &grant))
			require.Equal(t, *round, grant.serviceRound)
			require.Equal(t, seq, grant.Sequence)
			m.fail = false
			if fault == "unknown outcome" {
				// The next round continues, but the drain still counts.
				m.now += time.Second
				expect(t, e, m.now+permit)
				require.NotContains(t, m.row.Annotations, grantKey)
				m.now -= time.Second
			}
			round.Transitions++
			m.now += servicePermit
			require.ErrorContains(t, e.issue(t.Context(), round, seq, cutoff), "draining")
			if fault == "none" {
				expect(t, e, m.now+permit)
				require.NotContains(t, m.row.Annotations, grantKey)
				m.now++
				require.ErrorContains(t, e.issue(t.Context(), round, seq, m.now+permit), "draining")
			}
		})
	}
}

// Only a request that got no answer may leave the last grant to its deadline.
func TestSilenceIsNoAnswer(t *testing.T) {
	var quiet silence
	require.NoError(t, unanswered(nil))
	for _, err := range []error{context.DeadlineExceeded, &net.OpError{Op: "dial", Err: errors.New("refused")}} {
		require.ErrorAs(t, unanswered(err), &quiet)
		require.ErrorIs(t, unanswered(err), err)
	}
	lease := schema.GroupResource{Group: "coordination.k8s.io", Resource: "leases"}
	for _, err := range []error{
		apierrors.NewNotFound(lease, leaseName), apierrors.NewConflict(lease, leaseName, errors.New("changed")),
		apierrors.NewForbidden(lease, leaseName, errors.New("denied")),
	} {
		require.False(t, errors.As(unanswered(fmt.Errorf("get: %w", err)), &quiet), "%v", err)
	}
	l := &listener{client: observedLeases{newLease(), nil}, generation: "other"}
	require.False(t, errors.As(l.step(t.Context()), &quiet), "a contradicting Lease must close")
}
