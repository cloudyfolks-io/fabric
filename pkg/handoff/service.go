package handoff

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"slices"
	"strconv"
	"time"

	"golang.org/x/sync/errgroup"
	leasev1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"

	"github.com/cloudyfolks-io/fabric/pkg/handoff/claims"
	"github.com/cloudyfolks-io/fabric/pkg/handoff/edge"
	"github.com/cloudyfolks-io/fabric/pkg/handoff/fence"
	"github.com/cloudyfolks-io/fabric/pkg/handoff/ovsdb"
	"github.com/cloudyfolks-io/fabric/pkg/handoff/signal"
)

const (
	challengeKey = "fabric.cloudyfolks.io/service-challenge"
	reportKey    = "fabric.cloudyfolks.io/service-report"
	grantKey     = "fabric.cloudyfolks.io/service-grant"
	reportBudget = 700 * time.Millisecond
	// The first read of a round precedes the Lease write, which needs the
	// same API. Giving up early would withdraw every load balancer in one
	// slow write, only to publish it again in the next.
	ownerBudget = 1200 * time.Millisecond

	// Counted from before the listener's observation. issue() drains a full
	// permit from after that observation has reached the writer. Stay below
	// it by more than any difference between two boot clocks.
	servicePermit = permit - 200*time.Millisecond

	// A gateway is silent after this many different questions and a full
	// permit without any write. It has to answer for as long as a new writer
	// waits before the service depends on it again.
	unansweredQuestions = 3
	probation           = reservation
)

func newChallenge() string        { return rand.Text() }
func reportName(index int) string { return leaseName + "-observer-" + strconv.Itoa(index) }

type electionReader interface {
	Read(context.Context) (signal.Election, error)
}

// Only the Lease writer may grant. The gateway agents (all in the same
// infrastructure trust domain) never rely on a remote monotonic timestamp.
// A request is unique to one successful Lease CAS. Each reply has a new
// unpredictable nonce and a deadline kept only on the originating machine.
type serviceAuthority struct {
	routerServices func(context.Context) map[string]*claims.Owner
	reader         electionReader
	challenge      string
	last           signal.Election
	drainUntil     time.Duration
	// What each gateway wrote, for as long as nobody else wrote the Lease.
	slots []slot
}

// slot follows the observation Lease of one gateway. Only the writer's own
// clock counts, never a time in the Lease.
type slot struct {
	version string
	since   time.Duration // of the last write, or of the first question
	asked   int           // questions since then, with the current one
	// A gateway that was silent stays optional until it answered every
	// question for a while. Otherwise one that fails again and again would
	// withdraw the address each time.
	optional bool
	trial    time.Duration
	// Nobody waits for an optional gateway, so its answer to one question may
	// only be seen during the next.
	current, previous question
}

type question struct {
	challenge string
	answered  bool
}

// next begins a question to this gateway and judges the one before the last.
func (s *slot) next(now time.Duration, challenge string) {
	s.asked++
	switch {
	case !s.optional || s.previous.challenge == "":
	case !s.previous.answered:
		s.trial = 0
	case s.trial == 0:
		s.trial = now
	case now-s.trial >= probation:
		s.optional = false
	}
	s.previous, s.current = s.current, question{challenge: challenge}
}

// wrote notes a new version of the Lease. It counts even if it is too late for
// its question. Anything but agreement makes the gateway necessary at once.
func (s *slot) wrote(version string, now time.Duration, r serviceReport, index, owner int) {
	s.version, s.since, s.asked = version, now, 0
	if !r.valid(r.Challenge, index, owner) {
		s.optional = false
		return
	}
	for _, q := range []*question{&s.current, &s.previous} {
		q.answered = q.answered || q.challenge == r.Challenge || q.challenge == r.Last
	}
}

func (s *slot) silent(now time.Duration) bool {
	return s.optional || s.asked >= unansweredQuestions && now-s.since >= permit
}

// A report without a nonce is an objection. It is never valid.
type serviceReport struct {
	Challenge, Nonce string
	// The one it answered before. That answer may be gone before it was read.
	Last    string
	Node    int
	Speaker int
	Local   bool
}

type serviceRound struct {
	signal.Election
	Nonce string
}

type serviceGrant struct {
	serviceRound
	Sequence int64
}

func (c Config) authority(api *rest.Config) (*serviceAuthority, error) {
	s := c.Edge.Service
	reg := signal.Registration{Name: s.Name, Namespace: s.Namespace, UID: s.UID, Lease: s.Lease, IP: s.IP, Nodes: c.Gateways}
	for i := range c.Gateways {
		reg.Addresses = append(reg.Addresses, s.Address(i))
	}
	r, err := signal.New(api, reg)
	if err != nil {
		return nil, err
	}
	return &serviceAuthority{reader: r, routerServices: r.RouterServices}, nil
}

func (c Config) candidate(routes map[string]edge.Advertisement) int {
	ad := routes[c.Edge.Service.IP]
	i := slices.Index(c.Edge.Chassis, ad.Chassis)
	if !ad.Service || i < 0 || c.Collector.Speakers[i] != ad.NextHop {
		return -1
	}
	return i
}

func (r serviceReport) valid(challenge string, index, owner int) bool {
	return challenge != "" && r.Challenge == challenge && r.Nonce != "" && r.Node == index && r.Speaker == owner && r.Local == (owner == index)
}

// Wait only for this challenge. Even the current DC host must submit a
// fresh local observation. An objection and any disagreement on the listener
// withdraw just the reserved /32. An old report cannot be replayed.
//
// A dead gateway must not withdraw the address for as long as it is away. One
// that wrote nothing at all to several questions of the same writer, for a
// full permit, is left out. Any deadline from its last report is over by then,
// and it can only arm again from a grant for a new report of its own. The
// listener itself and a strict majority must always answer.
func (e *elector) reports(ctx context.Context, n, owner int) string {
	s := e.service
	start, err := e.now()
	if err != nil {
		return ""
	}
	if len(s.slots) != n {
		s.slots = make([]slot, n)
	}
	for i := range s.slots {
		was := s.slots[i].optional
		if s.slots[i].next(start, s.challenge); was && !s.slots[i].optional {
			log.Printf("service depends on gateway %d again", i+1)
		}
	}
	answered := make([]bool, n)
	count := 0
	var nonce string
	for {
		waiting := false
		for i, done := range answered {
			if done {
				continue
			}
			l, err := e.client.Get(ctx, reportName(i), metav1.GetOptions{})
			if err != nil || l.UID == "" || l.ResourceVersion == "" || l.DeletionTimestamp != nil || l.Annotations[generationKey] != e.generation {
				return ""
			}
			now, err := e.now()
			if err != nil {
				return ""
			}
			var r serviceReport
			if json.Unmarshal([]byte(l.Annotations[reportKey]), &r) != nil {
				r = serviceReport{}
			}
			q := &s.slots[i]
			if q.version == "" {
				// What it holds is older than the first question.
				q.version = l.ResourceVersion
			}
			if q.since == 0 {
				q.since = now
			}
			if q.version != l.ResourceVersion {
				was := q.optional
				if q.wrote(l.ResourceVersion, now, r, i, owner); was && !q.optional {
					log.Printf("gateway %d objects to the service listener", i+1)
				}
			}
			if r.Challenge != s.challenge {
				silent := i != owner && q.silent(start)
				if silent && !q.optional {
					log.Printf("service continues without silent gateway %d", i+1)
					q.optional = true
				}
				waiting = waiting || !silent
				continue
			}
			if !r.valid(s.challenge, i, owner) {
				return ""
			}
			q.asked, q.current.answered = 0, true
			answered[i] = true
			count++
			if i == owner {
				nonce = r.Nonce
			}
		}
		if !waiting && count > n/2 {
			return nonce
		}
		select {
		case <-ctx.Done():
			return ""
		case <-time.After(60 * time.Millisecond):
		}
	}
}

func (c Config) selectService(ctx context.Context, e *elector, routes map[string]edge.Advertisement, listeners map[string]bool) *serviceRound {
	ip := c.Edge.Service.IP
	i := c.candidate(routes)
	if i < 0 || !listeners[c.Edge.Chassis[i]] {
		// Without a path no gateway has anything to report. What one wrote
		// meanwhile still counts later.
		for i, s := range e.service.slots {
			e.service.slots[i] = slot{version: s.version, optional: s.optional}
		}
		delete(routes, ip)
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, reportBudget)
	defer cancel()
	reports := make(chan string, 1)
	go func() { reports <- e.reports(ctx, len(c.Gateways), i) }()
	term, err := e.service.reader.Read(ctx)
	if err != nil || term.Index != i || term.UID == "" {
		cancel()
	}
	if nonce := <-reports; nonce != "" && ctx.Err() == nil {
		return &serviceRound{Election: term, Nonce: nonce}
	}
	delete(routes, ip)
	return nil
}

func (a *serviceAuthority) election(ctx context.Context) *signal.Election {
	ctx, cancel := context.WithTimeout(ctx, 400*time.Millisecond)
	defer cancel()
	current, err := a.reader.Read(ctx)
	if err != nil {
		return nil
	}
	return &current
}

// The current election must have been read after the projection was written.
func (c Config) recheckService(round *serviceRound, current *signal.Election, routes map[string]edge.Advertisement, listeners map[string]bool) bool {
	if round != nil && current != nil && *current == round.Election &&
		c.candidate(routes) == round.Index && listeners[c.Edge.Chassis[round.Index]] {
		return true
	}
	delete(routes, c.Edge.Service.IP)
	return false
}

func validLease(l *leasev1.Lease, generation string) bool {
	return l.UID != "" && l.ResourceVersion != "" && l.DeletionTimestamp == nil && !locked(l) &&
		l.Annotations[generationKey] == generation && l.Spec.HolderIdentity != nil && *l.Spec.HolderIdentity != ""
}

// An agent can only arm from a report sent BEFORE this write. Draining
// three seconds starting at the writer after collecting the report therefore
// outlasts that report on the listener, even if the API reply is lost.
// A different writer must already have observed six seconds of silence.
func (e *elector) issue(ctx context.Context, round *serviceRound, seq int64, cutoff time.Duration) error {
	s := e.service
	now, err := e.now()
	if err != nil {
		return err
	}
	if now < s.drainUntil && s.last != round.Election {
		return errors.New("draining prior service grant")
	}
	if seq <= 0 || round.Nonce == "" || s.challenge == "" || now >= cutoff {
		return errors.New("incomplete or expired grant")
	}
	l, err := e.client.Get(ctx, leaseName, metav1.GetOptions{})
	if err != nil {
		return err
	}
	if !validLease(l, e.generation) || l.UID != e.uid || l.ResourceVersion != e.written ||
		*l.Spec.HolderIdentity != e.identity || l.Annotations[challengeKey] != s.challenge {
		return errors.New("service writer changed before grant")
	}
	raw, err := json.Marshal(serviceGrant{serviceRound: *round, Sequence: seq})
	if err != nil {
		return err
	}
	l.Annotations[grantKey] = string(raw)
	if err = before(e.now, cutoff); err != nil {
		return err
	}
	s.last, s.drainUntil = round.Election, now+permit
	out, err := e.client.Update(ctx, l, metav1.UpdateOptions{})
	if err != nil {
		e.unanswered = l
		return err
	}
	e.unanswered = nil
	if !validLease(out, e.generation) || out.UID != e.uid || out.ResourceVersion == e.written ||
		*out.Spec.HolderIdentity != e.identity || out.Annotations[grantKey] != string(raw) || out.Annotations[challengeKey] != s.challenge {
		return errors.New("unconfirmed service grant")
	}
	e.observed, e.written = out.ResourceVersion, out.ResourceVersion
	return before(e.now, cutoff)
}

// The listener goroutine uses only immutable configuration and the
// thread-safe API client. It cannot renew the DC Lease or write OVN.
type listener struct {
	cfg                           Config
	client                        leaseClient
	generation                    string
	index                         int
	filter                        *fence.Filter
	shut                          func() error
	table                         func(ip, device string) (bool, error)
	paths                         func(context.Context) (map[string]edge.Advertisement, error)
	challenge, uid, holder, nonce string
	last                          string
	deadline                      time.Duration
}

func (c Config) startListener(ctx context.Context, e *elector) (func(), error) {
	index := slices.Index(c.Gateways, os.Getenv("NODE_NAME"))
	if index < 0 {
		return nil, errors.New("unknown listener node")
	}
	worker, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		supervise(worker, time.Second, func() *listener {
			// New identity, no old nonce or deadline. A replacement is
			// never attached until the previous device is detached and a
			// new, closed pair of filters has been installed.
			paths := func(ctx context.Context) (map[string]edge.Advertisement, error) { return c.advertisements(ctx, index) }
			return &listener{cfg: c, index: index, client: e.client, generation: e.generation, table: signal.Local, paths: paths}
		})
	}()
	return func() { cancel(); <-done }, nil
}

// supervise replaces a listener that ended. From its last report until the next
// one is attached this host objects, also while OVS hangs in the cleanup and
// while attempt after attempt fails at once.
func supervise(ctx context.Context, pause time.Duration, next func() *listener) {
	var objecting func()
	attached := func() {
		if objecting != nil {
			objecting()
		}
		objecting = nil
	}
	detached := func() {
		if objecting == nil {
			objecting = next().protesting(ctx, pause)
		}
	}
	defer attached()
	for ctx.Err() == nil {
		detached()
		if err := next().run(ctx, attached, detached); err != nil && ctx.Err() == nil {
			log.Printf("service attachment closed, retrying: %v", err)
		}
		select {
		case <-ctx.Done():
		case <-time.After(pause):
		}
	}
}

// silence is a request without any answer from the API server. It extends no
// permit, but it is no reason to end one before its own deadline either.
type silence struct{ error }

func (s silence) Unwrap() error { return s.error }

func unanswered(err error) error {
	var answer apierrors.APIStatus
	if err == nil || errors.As(err, &answer) {
		return err
	}
	return silence{err}
}

func (l *listener) run(ctx context.Context, attached, detached func()) (err error) {
	// Each step until then may wait for a hanging OVS.
	if err = l.detach(ctx); err != nil {
		return err
	}
	f, err := fence.NewService(l.cfg.Edge.Service.Interface)
	if err != nil {
		return fmt.Errorf("arm closed service port: %w", err)
	}
	l.filter = f
	l.shut = func() error { return f.Set(0) }
	defer func() {
		detached()
		err = errors.Join(err, f.Close(), l.detach(context.WithoutCancel(ctx)))
	}()
	if err = l.attach(ctx); err != nil {
		return err
	}
	attached()
	var previous string
	for ctx.Err() == nil {
		round, stop := context.WithTimeout(ctx, 650*time.Millisecond)
		err = l.step(round)
		stop()
		if err != nil {
			l.nonce = ""
			if _, quiet := errors.AsType[silence](err); !quiet {
				if closeErr := l.shut(); closeErr != nil {
					return errors.Join(err, closeErr)
				}
			}
			if err.Error() != previous {
				log.Printf("service not renewed: %v", err)
				previous = err.Error()
			}
		} else if l.nonce != "" {
			previous = ""
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(100 * time.Millisecond):
		}
	}
	return nil
}

// protesting objects in every round for as long as this host has a claim to the
// address but no attachment. The returned function ends it, and waits for the
// last report, because the listener itself writes the next one.
func (l *listener) protesting(ctx context.Context, pause time.Duration) func() {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	other := *l
	go func() {
		defer close(done)
		for ctx.Err() == nil {
			_ = other.protest(ctx, errors.New("no service attachment"))
			select {
			case <-ctx.Done():
			case <-time.After(pause):
			}
		}
	}()
	return func() { cancel(); <-done }
}

// protest never arms anything and never writes a valid report.
func (l *listener) protest(ctx context.Context, cause error) error {
	ctx, cancel := context.WithTimeout(ctx, 650*time.Millisecond)
	defer cancel()
	lease, err := l.client.Get(ctx, leaseName, metav1.GetOptions{})
	if err != nil || !validLease(lease, l.generation) || lease.Annotations[challengeKey] == "" {
		return cause
	}
	l.shut = func() error { return nil } // the listener closes its own port
	return l.witness(ctx, lease, 0, func(also func() error) error { return errors.Join(cause, also()) })
}

func (l *listener) realized(ctx context.Context, seq int64) error {
	c, s := l.cfg, l.cfg.Edge.Service
	data, err := southbound(ctx, c.Southbound,
		sbSelect("Port_Binding", "logical_port,chassis", ovsdb.Equal("logical_port", s.Port(l.index)), ovsdb.Equal("up", true)),
		sbSelect("Chassis", "name,_uuid", ovsdb.Equal("name", c.Edge.Chassis[l.index])))
	if err != nil {
		return err
	}
	port, err := references(data[0], "logical_port", "chassis")
	if err != nil {
		return err
	}
	chassis, err := references(data[1], "name", "_uuid")
	if err != nil {
		return err
	}
	if id := port[s.Port(l.index)]; id == "" || id != chassis[c.Edge.Chassis[l.index]] {
		return errors.New("wrong or down service binding")
	}
	if seq > 0 {
		return applied(ctx, c.Southbound, c.Edge.Chassis[l.index], seq)
	}
	return nil
}

// The attachment and its realized binding. Nothing cancels the others on a
// failure, because port may be in the middle of replacing the attachment.
func (l *listener) ready(ctx context.Context, seq int64, also func() error) error {
	var g errgroup.Group
	g.Go(func() error { return l.port(ctx) })
	g.Go(func() error { return l.realized(ctx, seq) })
	if also != nil {
		g.Go(also)
	}
	return g.Wait()
}

// finding is what this host knows about the address.
type finding struct {
	local     bool // in the host table, as registered
	contested bool // there in another way, or with several speakers in BGP
	speaker   int  // the only one that BGP names, or -1
	broken    error
}

func (l *listener) observe(ctx context.Context, lease *leasev1.Lease, started time.Duration) error {
	return l.witness(ctx, lease, started, func(also func() error) error { return l.ready(ctx, 0, also) })
}

// witness collects every trace of the address on this host. No failure hides
// what the other sources know.
func (l *listener) witness(ctx context.Context, lease *leasev1.Lease, started time.Duration, with func(also func() error) error) error {
	s := l.cfg.Edge.Service
	l.challenge, l.nonce = lease.Annotations[challengeKey], ""
	local, err := l.table(s.IP, s.Device)
	f := finding{local: local, contested: errors.Is(err, signal.ErrConflict), speaker: -1}
	f.broken = errors.Join(err, with(func() error {
		routes, err := l.paths(ctx)
		if err != nil {
			return err
		}
		_, seen := routes[s.IP]
		f.speaker = l.cfg.candidate(routes)
		f.contested = f.contested || seen && f.speaker < 0
		return nil
	}))
	return l.conclude(ctx, lease, started, f)
}

// The writer may leave out a silent gateway. So a host with any claim to the
// address never stays silent. It objects when something else is wrong with it.
func (l *listener) conclude(ctx context.Context, lease *leasev1.Lease, started time.Duration, f finding) error {
	broken := f.broken
	if broken == nil && (f.speaker < 0 || f.local != (f.speaker == l.index)) {
		broken = fmt.Errorf("local table and BGP disagree or missing (node %d local %t speaker %d)", l.index, f.local, f.speaker)
	}
	if broken != nil && !f.local && !f.contested && f.speaker != l.index {
		return broken
	}
	if !f.local || broken != nil {
		// Before any request that may stay unanswered.
		if err := l.shut(); err != nil {
			return err
		}
	}
	r := serviceReport{Challenge: l.challenge, Nonce: newChallenge(), Last: l.last, Node: l.index, Speaker: f.speaker, Local: f.local}
	if broken != nil {
		// The fault may have used up all the time. A late objection counts.
		r.Nonce = ""
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), 500*time.Millisecond)
		defer cancel()
	}
	if err := l.report(ctx, r); err != nil || broken != nil {
		l.last = ""
		return errors.Join(broken, err)
	}
	l.last = l.challenge
	if f.local {
		l.uid, l.holder, l.nonce, l.deadline = string(lease.UID), *lease.Spec.HolderIdentity, r.Nonce, started+servicePermit
	}
	return nil
}

func (l *listener) report(ctx context.Context, r serviceReport) error {
	own, err := l.client.Get(ctx, reportName(l.index), metav1.GetOptions{})
	if err != nil {
		return unanswered(err)
	}
	if own.UID == "" || own.ResourceVersion == "" || own.DeletionTimestamp != nil || own.Annotations[generationKey] != l.generation {
		return errors.New("wrong gateway observation slot")
	}
	raw, err := json.Marshal(r)
	if err != nil {
		return err
	}
	own.Annotations[reportKey] = string(raw)
	_, err = l.client.Update(ctx, own, metav1.UpdateOptions{})
	return unanswered(err)
}

func (l *listener) step(ctx context.Context) error {
	started, err := fence.Now()
	if err != nil {
		return err
	}
	lease, err := l.client.Get(ctx, leaseName, metav1.GetOptions{})
	if err != nil {
		return unanswered(err)
	}
	if !validLease(lease, l.generation) || lease.Annotations[challengeKey] == "" {
		return errors.New("no active handoff writer")
	}
	if lease.Annotations[challengeKey] != l.challenge {
		return l.observe(ctx, lease, started)
	}
	if l.nonce == "" || lease.Annotations[grantKey] == "" {
		return nil
	}
	var grant serviceGrant
	err = json.Unmarshal([]byte(lease.Annotations[grantKey]), &grant)
	if err != nil || grant.Index != l.index || grant.Nonce != l.nonce || grant.Sequence <= 0 ||
		string(lease.UID) != l.uid || *lease.Spec.HolderIdentity != l.holder || grant.UID == "" {
		return errors.New("mismatched service grant")
	}
	l.nonce = "" // at most one Set for this observation, including after a pause
	if err = l.ready(ctx, grant.Sequence, nil); err != nil {
		return err
	}
	if ok, err := signal.Local(l.cfg.Edge.Service.IP, l.cfg.Edge.Service.Device); err != nil || !ok {
		return errors.New("lost local service route before granting")
	}
	if err = before(fence.Now, l.deadline); err != nil {
		return err
	}
	return l.filter.Set(l.deadline)
}

// Refresh the independent Service evidence before Sync and again before
// Check. An unavailable or incomplete API read cannot extend a stale
// listener. Ordinary CGNAT paths need no such permission.
func (a *serviceAuthority) owners(ctx context.Context, budget time.Duration) map[string]*claims.Owner {
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	return a.routerServices(ctx)
}
