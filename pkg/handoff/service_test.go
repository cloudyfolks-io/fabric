package handoff

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	coordination "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"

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
}

const panelVIP = "192.0.2.2"

func newPanel(t *testing.T, n int) *panel {
	p := &panel{t: t, votes: observedLeases{newLease(), make(map[string]*coordination.Lease)}}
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

func (p *panel) ask() bool {
	routes := map[string]edge.Advertisement{panelVIP: {Service: true, Chassis: "ch1", NextHop: p.c.Collector.Speakers[0]}}
	ctx, cancel := context.WithTimeout(p.t.Context(), 10*time.Millisecond)
	defer cancel()
	granted := p.c.selectService(ctx, p.e, routes, map[string]bool{"ch1": true}) != nil
	_, published := routes[panelVIP]
	require.Equal(p.t, granted, published)
	return granted
}

func TestDeadGatewayIsLeftOut(t *testing.T) {
	// Until the third gateway has been silent for a full permit.
	left := func(t *testing.T) *panel {
		p := newPanel(t, 3)
		require.True(t, p.round(0, 1, 2))
		p.votes.now += time.Second
		for range 3 {
			require.False(t, p.round(0, 1), "left out a gateway that may still hold a permit")
			p.votes.now += time.Second
		}
		require.True(t, p.round(0, 1))
		p.votes.now += time.Second
		return p
	}
	t.Run("return", func(t *testing.T) {
		p := left(t)
		require.True(t, p.round(0, 1))
		p.votes.now += time.Second
		require.True(t, p.round(0, 1, 2))
		p.votes.now += time.Second
		require.False(t, p.round(0, 1), "a gateway that reported must answer again")
	})
	t.Run("late answer", func(t *testing.T) {
		p := left(t)
		p.write(2, serviceReport{Challenge: "previous", Nonce: "n", Node: 2})
		require.False(t, p.round(0, 1), "ignored a live gateway")
	})
	t.Run("objection", func(t *testing.T) {
		p := left(t)
		expect(t, p.e, p.votes.now+permit)
		for i := range 2 {
			p.write(i, serviceReport{Challenge: p.e.service.challenge, Nonce: "n", Node: i, Local: i == 0})
		}
		p.write(2, serviceReport{Challenge: p.e.service.challenge, Nonce: "n", Node: 2, Speaker: -1, Local: true})
		require.False(t, p.ask())
	})
	t.Run("majority", func(t *testing.T) {
		p := left(t)
		for range 6 {
			require.False(t, p.round(0), "continued alone")
			p.votes.now += time.Second
		}
	})
	t.Run("listener", func(t *testing.T) {
		p := newPanel(t, 3)
		for range 6 {
			require.False(t, p.round(1, 2), "granted without the listener itself")
			p.votes.now += time.Second
		}
	})
	t.Run("new tenure", func(t *testing.T) {
		p := left(t)
		p.votes.now += permit
		require.False(t, p.round(0, 1), "kept a wait across an expired tenure")
	})
	t.Run("lost path", func(t *testing.T) {
		p := left(t)
		require.Nil(t, p.c.selectService(t.Context(), p.e, map[string]edge.Advertisement{}, nil))
		require.False(t, p.round(0, 1), "counted silence without a question")
	})
	t.Run("two of five", func(t *testing.T) {
		p := newPanel(t, 5)
		for range 3 {
			require.False(t, p.round(0, 1, 2))
			p.votes.now += time.Second
		}
		require.True(t, p.round(0, 1, 2))
		for range 4 {
			p.votes.now += time.Second
			require.False(t, p.round(0, 1))
		}
	})
	// A slow writer asks seldom. One short question is not three seconds.
	t.Run("seldom", func(t *testing.T) {
		p := newPanel(t, 3)
		require.True(t, p.round(0, 1, 2))
		p.votes.now += permit - 1
		require.False(t, p.round(0, 1))
	})
}

func TestFindingObjectsToASecondClaim(t *testing.T) {
	fault := errors.New("collector down")
	for _, test := range []struct {
		name           string
		speaker        int
		local          bool
		broken         error
		report, usable bool
	}{
		{"listener", 1, true, nil, true, true},
		{"other listener", 0, false, nil, true, true},
		{"route without BGP", -1, true, nil, true, false},
		{"route, other speaker", 0, true, nil, true, false},
		{"route, broken gateway", -1, true, fault, true, false},
		{"BGP without route", 1, false, nil, true, false},
		{"no path at all", -1, false, nil, false, false},
		{"broken gateway", -1, false, fault, false, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			report, err := finding(1, test.speaker, test.local, test.broken)
			require.Equal(t, test.report, report)
			require.Equal(t, test.usable, err == nil)
			r := serviceReport{Challenge: "c", Nonce: "n", Node: 1, Speaker: test.speaker, Local: test.local}
			for owner := range 3 {
				require.Equal(t, test.usable && owner == test.speaker, r.valid("c", 1, owner))
			}
		})
	}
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
