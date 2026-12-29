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
