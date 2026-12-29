package handoff

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"
	"golang.org/x/sys/unix"
	leasev1 "k8s.io/api/coordination/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	coordination "k8s.io/client-go/kubernetes/typed/coordination/v1"
	"k8s.io/client-go/rest"

	"github.com/cloudyfolks-io/fabric/pkg/handoff/claims"
	"github.com/cloudyfolks-io/fabric/pkg/handoff/collector"
	"github.com/cloudyfolks-io/fabric/pkg/handoff/edge"
	"github.com/cloudyfolks-io/fabric/pkg/handoff/fence"
	"github.com/cloudyfolks-io/fabric/pkg/handoff/signal"
)

// The Lease annotation and these exact immutable inputs must agree on every
// renewal. A stale pod or an interrupted rollout cannot reactivate an old plan.
type Config struct {
	Collector     collector.Config `json:"collector"`
	ControlVLAN   int              `json:"controlVLAN"`
	Edge          edge.Config      `json:"edge"`
	Uplink        string           `json:"uplink"`
	Gateways      []string         `json:"gateways"`
	Northbound    string           `json:"northbound"`
	Southbound    string           `json:"southbound"`
	RequiredPorts []string         `json:"requiredPorts"`
}

var validPort = regexp.MustCompile("^[a-zA-Z0-9_][a-zA-Z0-9_.-]{0,252}$")

func readConfig(raw []byte) (Config, error) {
	var c Config
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(&c); err != nil {
		return c, err
	}
	if d.Decode(new(any)) != io.EOF {
		return c, errors.New("trailing handoff data")
	}
	if len(c.Uplink) > 15 || !validPort.MatchString(c.Uplink) || c.Uplink == "lo" || len(c.Edge.Chassis) < 3 {
		return c, errors.New("invalid uplink or fewer than three gateway chassis")
	}
	if c.Northbound == "" || c.Southbound == "" || len(c.Gateways) != len(c.Edge.Chassis) {
		return c, errors.New("handoff requires both OVN endpoints and one node per chassis")
	}
	for i, node := range c.Gateways {
		if !validPort.MatchString(node) || slices.Contains(c.Gateways[:i], node) {
			return c, fmt.Errorf("invalid or duplicate gateway node %q", node)
		}
	}
	for _, port := range c.RequiredPorts {
		if !validPort.MatchString(port) {
			return c, errors.New("invalid required port")
		}
	}
	c.Edge.ControlVLAN = c.ControlVLAN
	if err := c.Edge.Validate(); err != nil {
		return c, err
	}
	if svc := c.Edge.Service; svc != nil {
		if fence.IsServiceIncarnation(svc.Interface) || svc.Interface == c.Uplink || svc.Device == c.Uplink || svc.Lease != "kubevip-"+svc.Name {
			return c, errors.New("need separate signal and service devices and exact kube-vip Lease")
		}
	}
	return c, c.Collector.Validate(c.Edge.TransitCIDR, len(c.Gateways))
}

func digest(raw []byte) string { return fmt.Sprintf("%x", sha256.Sum256(raw)) }

// The API servers may share the gateway hosts. By default client-go reuses a
// connection to a dead one for 45 seconds, with every request on it lost.
func impatient() error {
	return errors.Join(os.Setenv("HTTP2_READ_IDLE_TIMEOUT_SECONDS", "1"), os.Setenv("HTTP2_PING_TIMEOUT_SECONDS", "1"))
}

func Run(ctx context.Context, action, config, namespace, nb, sb string) error {
	raw, err := os.ReadFile(config)
	if err != nil {
		return err
	}
	c, err := readConfig(raw)
	if err != nil {
		return err
	}
	generation := digest(raw)
	if action == "validate" {
		return nil
	}
	if nb != c.Northbound {
		return errors.New("northbound endpoint differs from the approved plan")
	}
	if action == "verify" {
		return c.Edge.Verify(ctx, nb)
	}
	if sb != c.Southbound || !slices.Contains(c.Gateways, os.Getenv("NODE_NAME")) {
		return errors.New("southbound endpoint or local node differs from the approved plan")
	}
	if namespace == "" {
		return errors.New("missing handoff namespace")
	}
	api, err := rest.InClusterConfig()
	if err != nil {
		return err
	}
	api.ContentType = "application/json"
	api.Timeout = 2 * time.Second
	if err := impatient(); err != nil {
		return err
	}
	if c.Edge.Service != nil {
		api.QPS, api.Burst = 60, 100
	}
	client, err := coordination.NewForConfig(api)
	if err != nil {
		return err
	}
	leases := client.Leases(namespace)
	switch action {
	case "prepare", "remove":
		work := c.Edge.Prepare
		if action == "remove" {
			work = c.Edge.Remove
		}
		return maintain(ctx, leases, action+"-"+generation, reservation, func() error { return work(ctx, nb) })
	case "run":
		e := &elector{client: leases, generation: "active-" + generation, now: fence.Now}
		if c.Edge.Service != nil {
			if e.service, err = c.authority(api); err != nil {
				return err
			}
		}
		return c.serve(ctx, e, nb, sb)
	default:
		return fmt.Errorf("unknown handoff action %q", action)
	}
}

const lockKey = "fabric.cloudyfolks.io/handoff-maintenance"

func locked(l *leasev1.Lease) bool {
	return l.Annotations[lockKey] != "" || slices.Contains(l.Finalizers, lockKey)
}

// The Job takes a non-expiring interlock before touching OVN. Merely
// changing phase cannot cause a paused writer to race a new owner. A
// finalizer prevents Lease recreation while the operation is outstanding.
// On an ambiguous result, preserve the lock for operator recovery.
func maintain(ctx context.Context, client leaseClient, generation string, hold time.Duration, work func() error) error {
	l, err := client.Get(ctx, leaseName, metav1.GetOptions{})
	if err != nil {
		return err
	}
	if l.UID == "" || l.ResourceVersion == "" || l.DeletionTimestamp != nil || l.Annotations[generationKey] != generation || locked(l) {
		return errors.New("maintenance requires the matching closed phase and no outstanding operation")
	}
	token := rand.Text()
	l.Annotations[lockKey] = token
	l.Finalizers = append(l.Finalizers, lockKey)
	start, err := client.Update(ctx, l, metav1.UpdateOptions{})
	if err != nil {
		return fmt.Errorf("acquire maintenance interlock: %w", err)
	}
	if start.UID != l.UID || start.ResourceVersion == l.ResourceVersion || start.Annotations[lockKey] != token || !slices.Contains(start.Finalizers, lockKey) {
		return errors.New("maintenance interlock was not confirmed")
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(hold):
	}
	current, err := client.Get(ctx, leaseName, metav1.GetOptions{})
	if err != nil {
		return err
	}
	if current.UID != start.UID || current.ResourceVersion != start.ResourceVersion || current.DeletionTimestamp != nil ||
		current.Annotations[generationKey] != generation || current.Annotations[lockKey] != token || !slices.Contains(current.Finalizers, lockKey) {
		return errors.New("handoff changed during drain, retaining interlock")
	}
	if err = work(); err != nil {
		return fmt.Errorf("maintenance failed, retaining interlock: %w", err)
	}
	// Compare-and-swap against the version from BEFORE the OVN transaction.
	delete(current.Annotations, lockKey)
	current.Finalizers = slices.DeleteFunc(current.Finalizers, func(v string) bool { return v == lockKey })
	if _, err = client.Update(ctx, current, metav1.UpdateOptions{}); err != nil {
		return fmt.Errorf("release maintenance interlock: %w", err)
	}
	return nil
}

// A permit lasts three seconds from the start of its round, and the service
// permit almost as long from an observation inside it. Start healthy rounds a second
// apart, so the next one has the rest of the permit to finish in.
const (
	cadence   = time.Second
	pause     = 100 * time.Millisecond
	slowRound = 1500 * time.Millisecond
)

// Where a round spent its time. A gateway closing for a slow database or
// API server must be distinguishable from one closing for a fault.
type laps struct {
	start, last time.Time
	steps       []string
}

func newLaps() *laps { now := time.Now(); return &laps{start: now, last: now} }

func (l *laps) done(step string) {
	now := time.Now()
	l.steps = append(l.steps, fmt.Sprintf("%s %d", step, now.Sub(l.last).Milliseconds()))
	l.last = now
}

func (c Config) serve(ctx context.Context, e *elector, nb, sb string) error {
	dir := os.Getenv("OVS_RUNDIR")
	if dir == "" {
		dir = "/var/run/openvswitch"
	}
	lock, err := os.OpenFile(filepath.Join(dir, "fabric-handoff.lock"), os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // The operator sets the run directory of OVS.
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return fmt.Errorf("lock gateway: %w", err)
	}
	u := uplink{
		nic: c.Uplink, bridge: "br-" + c.Edge.Provider, dc: strconv.Itoa(c.Edge.DCVLAN),
		transit: strconv.Itoa(c.Edge.TransitVLAN), control: strconv.Itoa(c.ControlVLAN),
	}
	if err = u.close(ctx); err != nil {
		return fmt.Errorf("close before attaching filters: %w", err)
	}
	f, err := fence.New(u.nic, c.Edge.DCVLAN)
	if err != nil {
		return err
	}
	defer func() {
		if err := f.Close(); err != nil {
			log.Printf("clear permit: %v", err)
		}
		if err := u.close(context.WithoutCancel(ctx)); err != nil {
			log.Printf("withdraw DC trunk: %v", err)
		}
	}()
	e.identity = os.Getenv("NODE_NAME") + "-" + u.nic + "-" + rand.Text()
	if e.service != nil {
		stop, err := c.startListener(ctx, e)
		if err != nil {
			return err
		}
		defer stop()
	}
	log.Printf("armed closed gateway %s", e.identity)
	var previous string
	failures := 0
	for ctx.Err() == nil {
		priorWrite := e.written
		round := newLaps()
		attempt, cancel := context.WithTimeout(ctx, 2400*time.Millisecond)
		err = c.renew(attempt, e, u, f, nb, sb, round)
		cancel()
		round.done("end")
		if total := round.last.Sub(round.start); total >= slowRound {
			log.Printf("slow round, %d ms: %s", total.Milliseconds(), strings.Join(round.steps, ", "))
		}
		e.held = err == nil
		status := "forwarding"
		if err != nil {
			status = "closed: " + err.Error()
			// Never rely on a successful cleanup for expiry. On filter drift, exit
			// so the next start has to re-arm both directions with the trunk shut.
			filterErr := f.Set(0)
			if closeErr := u.close(context.WithoutCancel(ctx)); closeErr != nil || filterErr != nil {
				return errors.Join(err, closeErr, filterErr)
			}
		}
		if previous != status {
			log.Print(status)
			previous = status
		}
		// If we can write the Lease but repeatedly fail to install or
		// acknowledge the flows, leave enough time for a healthy standby
		// to take over. Pre-election failures already stop all writes.
		delay := 400 * time.Millisecond
		if err == nil {
			delay = pause
			if !e.outdated {
				delay = max(pause, cadence-time.Since(round.start))
			}
		}
		if err == nil || errors.Is(err, errStandby) {
			failures = 0
		} else if e.written != "" && priorWrite != e.written {
			failures++
			if failures >= 3 {
				delay = reservation + time.Duration(4+len(c.Gateways))*time.Second
				failures = 0
			}
		}
		select {
		case <-ctx.Done():
		case <-time.After(delay):
		}
	}
	return nil
}

func (c Config) advertisements(ctx context.Context, index int) (map[string]edge.Advertisement, error) {
	paths, err := c.Collector.Read(ctx, filepath.Join("/run/fabric-handoff-frr", c.Collector.Receivers[index]), index)
	if err != nil {
		return nil, fmt.Errorf("read BGP collector: %w", err)
	}
	return c.advertised(paths), nil
}

func (c Config) advertised(paths map[string]collector.Path) map[string]edge.Advertisement {
	routes := make(map[string]edge.Advertisement, len(paths))
	for ip, path := range paths {
		i := slices.Index(c.Collector.Speakers, path.Peer)
		if svc := c.Edge.Service; svc != nil && ip == svc.IP {
			// Without a chassis the path names no candidate, but it is no
			// absence either.
			routes[ip] = edge.Advertisement{Service: true}
			if i >= 0 && path.NextHop == path.Peer {
				routes[ip] = edge.Advertisement{NextHop: path.NextHop, Chassis: c.Edge.Chassis[i], Service: true}
			}
			continue
		}
		if i >= 0 && !slices.Contains(c.Collector.Speakers, path.NextHop) && !slices.Contains(c.Collector.Receivers, path.NextHop) {
			routes[ip] = edge.Advertisement{NextHop: path.NextHop, Chassis: c.Edge.Chassis[i]}
		}
	}
	return routes
}

// Independent sources, read at the same time. Everything here is fresh from
// after the call, regardless of the order in which the answers arrive.
type evidence struct {
	snapshot *edge.Snapshot
	routes   map[string]edge.Advertisement
	election *signal.Election
	owners   map[string]string
}

func (c Config) gather(ctx context.Context, e *elector, nb string, index int, round *serviceRound, eligible func(context.Context) (map[string]string, error)) (*evidence, error) {
	var ev evidence
	var services map[string]*claims.Owner
	g, ctx := errgroup.WithContext(ctx)
	g.Go(func() (err error) {
		if ev.snapshot, err = c.Edge.Refresh(ctx, nb, e.view); err != nil {
			return fmt.Errorf("edge verification: %w", err)
		}
		return nil
	})
	g.Go(func() (err error) {
		ev.routes, err = c.advertisements(ctx, index)
		return err
	})
	if e.service != nil {
		budget := reportBudget
		if eligible == nil {
			budget = ownerBudget
		}
		g.Go(func() error {
			services = e.service.owners(ctx, budget)
			return nil
		})
	}
	if round != nil {
		g.Go(func() error {
			ev.election = e.service.election(ctx)
			return nil
		})
	}
	if eligible != nil {
		g.Go(func() (err error) {
			ev.owners, err = eligible(ctx)
			return err
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	e.view = ev.snapshot
	if e.service != nil {
		for ip, ad := range ev.routes {
			ad.Frontend = services[ip]
			ev.routes[ip] = ad
		}
	}
	return &ev, nil
}

func (c Config) renew(ctx context.Context, e *elector, u uplink, f *fence.Filter, nb, sb string, lap *laps) error {
	started, err := e.now()
	if err != nil {
		return err
	}
	index := slices.Index(c.Gateways, os.Getenv("NODE_NAME"))
	if index < 0 {
		return errors.New("unknown gateway node")
	}
	var state portState
	var owners map[string]string
	var first *evidence
	listeners := make(map[string]bool)
	g, local := errgroup.WithContext(ctx)
	g.Go(func() (err error) {
		state, err = u.state(local)
		return err
	})
	g.Go(func() (err error) {
		owners, err = c.eligible(local, sb, c.Edge.Chassis[index], listeners)
		return err
	})
	if e.held {
		// The gateway that held the last permit will most likely renew it.
		// A standby must not load the database until it may contend.
		g.Go(func() (err error) {
			first, err = c.gather(local, e, nb, index, nil, nil)
			return err
		})
	}
	err = g.Wait()
	lap.done("local")
	if err != nil {
		return err
	}
	if state.chassis != c.Edge.Chassis[index] {
		return errors.New("unexpected local chassis for gateway node")
	}
	standby := owners[c.Edge.Name+"-dc"] != state.chassis
	if standby {
		if err = e.standbyReady(ctx, index); err != nil {
			return err
		}
	}
	// Take the writer revision before reserving the Lease. A suspended
	// process must never re-read it to retry a write with an old grant.
	if first == nil {
		first, err = c.gather(ctx, e, nb, index, nil, nil)
		lap.done("read")
		if err != nil {
			return err
		}
	}
	snapshot, routes := first.snapshot, first.routes
	cutoff, err := e.acquire(ctx)
	lap.done("lease")
	if err != nil {
		return err
	}
	// A paused gateway cannot turn a stale BGP or OVN read into a fresh
	// permit by only contacting the API server after it resumes.
	cutoff = min(cutoff, started+permit)
	if err = before(e.now, cutoff); err != nil {
		return err
	}
	if standby {
		// Taking control of the election grants no forwarding rights. Wait
		// for a fresh iteration with the DC redirect bound to this chassis.
		err = snapshot.Promote(ctx, nb, e.writer, state.chassis)
		lap.done("promote")
		if err != nil {
			return fmt.Errorf("promote healthy gateway: %w", err)
		}
		return errStandby
	}
	var round *serviceRound
	if e.service != nil {
		round = c.selectService(ctx, e, routes, listeners)
		lap.done("service")
	}
	err = snapshot.Sync(ctx, nb, e.writer, routes, owners)
	lap.done("write")
	if err != nil {
		e.abandon()
		return fmt.Errorf("synchronize BGP routes: %w", err)
	}
	e.floor = max(e.floor, snapshot.Advanced())
	// NAT updates, withdrawals and redirect failover are independent of
	// our writer lock. Recheck all sources before extending the gate. None
	// of these reads may start before Sync has returned.
	after, err := c.gather(ctx, e, nb, index, round, func(ctx context.Context) (map[string]string, error) {
		return c.eligible(ctx, sb, state.chassis, listeners)
	})
	lap.done("reread")
	if err != nil {
		return err
	}
	if after.owners[c.Edge.Name+"-dc"] != state.chassis {
		return errStandby
	}
	if e.service != nil && !c.recheckService(round, after.election, after.routes, listeners) {
		round = nil
	}
	// Tenants can change faster than any round. Such a change since the first
	// read is for the next round, at once. The cutoff is counted from before
	// that read, so no path outlives its withdrawal by more than one permit.
	seq, err := snapshot.Check(after.snapshot, e.writer, after.routes, after.owners)
	e.outdated = errors.Is(err, edge.ErrProjectionChanged) && seq > 0
	if err != nil && !e.outdated {
		return fmt.Errorf("verify BGP routes: %w", err)
	}
	// A new database leader can expose our write before its number.
	seq = max(seq, e.floor)
	// The writer must also see the selected chassis acknowledge this
	// exact projection. Its own local controller is insufficient.
	var remote chan error
	if round != nil && snapshot.ServiceOwner() == c.Edge.Chassis[round.Index] && c.Edge.Chassis[round.Index] != state.chassis {
		remote = make(chan error, 1)
		go func() {
			check, cancel := context.WithTimeout(ctx, reportBudget)
			defer cancel()
			remote <- applied(check, sb, c.Edge.Chassis[round.Index], seq)
		}()
	}
	err = applied(ctx, sb, state.chassis, seq)
	lap.done("flows")
	if err != nil {
		return err
	}
	if err = before(e.now, cutoff); err != nil {
		return err
	}
	if err = f.Set(cutoff); err != nil {
		return err
	}
	if err = before(e.now, cutoff); err != nil {
		return err
	}
	if !state.tagged {
		if _, err = ovs(ctx, state.guard...); err != nil {
			return fmt.Errorf("admit DC trunk: %w", err)
		}
	}
	if round != nil && snapshot.ServiceOwner() == c.Edge.Chassis[round.Index] {
		if remote != nil {
			err = <-remote
		}
		if err == nil {
			check, cancel := context.WithTimeout(ctx, reportBudget)
			defer cancel()
			err = e.issue(check, round, seq, cutoff)
		}
		if err != nil {
			log.Printf("service permit withheld: %v", err)
		}
	}
	return before(e.now, cutoff)
}
