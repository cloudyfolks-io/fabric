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
	"time"

	"golang.org/x/sys/unix"
	leasev1 "k8s.io/api/coordination/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	coordination "k8s.io/client-go/kubernetes/typed/coordination/v1"
	"k8s.io/client-go/rest"

	"github.com/cloudyfolks-io/fabric/pkg/handoff/edge"
	"github.com/cloudyfolks-io/fabric/pkg/handoff/fence"
)

// The Lease annotation and these exact immutable inputs must agree on every
// renewal. A stale pod or an interrupted rollout cannot reactivate an old plan.
type Config struct {
	Edge          edge.Config `json:"edge"`
	Uplink        string      `json:"uplink"`
	Gateways      []string    `json:"gateways"`
	Northbound    string      `json:"northbound"`
	Southbound    string      `json:"southbound"`
	RequiredPorts []string    `json:"requiredPorts"`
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
	return c, c.Edge.Validate()
}

func digest(raw []byte) string { return fmt.Sprintf("%x", sha256.Sum256(raw)) }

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
		return c.serve(ctx, &elector{client: leases, generation: "active-" + generation, now: fence.Now}, nb, sb)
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

func (c Config) serve(ctx context.Context, e *elector, nb, sb string) error {
	dir := os.Getenv("OVS_RUNDIR")
	if dir == "" {
		dir = "/var/run/openvswitch"
	}
	lock, err := os.OpenFile(filepath.Join(dir, "fabric-handoff.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return fmt.Errorf("lock gateway: %w", err)
	}
	u := uplink{nic: c.Uplink, bridge: "br-" + c.Edge.Provider, dc: strconv.Itoa(c.Edge.DCVLAN), transit: strconv.Itoa(c.Edge.TransitVLAN)}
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
	log.Printf("armed closed gateway %s", e.identity)
	var previous string
	for ctx.Err() == nil {
		attempt, cancel := context.WithTimeout(ctx, 2400*time.Millisecond)
		err = c.renew(attempt, e, u, f, nb, sb)
		cancel()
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
		select {
		case <-ctx.Done():
		case <-time.After(400 * time.Millisecond):
		}
	}
	return nil
}

func (c Config) renew(ctx context.Context, e *elector, u uplink, f *fence.Filter, nb, sb string) error {
	state, err := u.state(ctx)
	if err != nil {
		return err
	}
	if err = c.eligible(ctx, sb, state.chassis); err != nil {
		return err
	}
	if err = c.Edge.Verify(ctx, nb); err != nil {
		return fmt.Errorf("edge verification: %w", err)
	}
	cutoff, err := e.acquire(ctx)
	if err != nil {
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
	return before(e.now, cutoff)
}
