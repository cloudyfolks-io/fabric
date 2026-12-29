// Package signal validates the independent Kubernetes and host observations
// required before a BGP speaker can identify a public Service listener.
package signal

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"sync"
	"time"

	leasev1 "k8s.io/api/coordination/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	coordination "k8s.io/client-go/kubernetes/typed/coordination/v1"
	core "k8s.io/client-go/kubernetes/typed/core/v1"
	discovery "k8s.io/client-go/kubernetes/typed/discovery/v1"
	"k8s.io/client-go/rest"

	"github.com/cloudyfolks-io/fabric/pkg/handoff/fence"
)

// ErrConflict means that this host does route the address, but not as the
// registration allows. Any other failed observation says nothing about it.
var ErrConflict = errors.New("conflicting host route")

// Registration pins a single classless kube-vip Service. Nodes and Addresses
// are in the same order as the gateway chassis and the BGP speakers.
type Registration struct {
	Namespace, Name, UID, IP, Lease string
	Nodes, Addresses                []string
}

// Election identifies one kube-vip Lease term, including replacement under
// the same name. Index selects the local endpoint in the registration.
type Election struct {
	Index       int
	UID         string
	Transitions int32
}

// Reader is reused across calls so that freshness can be measured by the
// observer's boot clock independently of the holder's wall clock.
type Reader struct {
	reg       Registration
	services  core.ServiceInterface
	endpoints core.EndpointsInterface
	slices    discovery.EndpointSliceInterface
	leases    coordination.LeaseInterface
	now       func() (time.Duration, error)

	mu   sync.Mutex
	last observation
}

type observation struct {
	Election
	renewed        time.Time
	started, until time.Duration
}

func (reg Registration) validate() error {
	ip, err := netip.ParseAddr(reg.IP)
	if err != nil || !ip.Is4() || !ip.IsGlobalUnicast() || reg.UID == "" ||
		len(validation.IsDNS1123Label(reg.Namespace)) > 0 || len(validation.IsDNS1123Label(reg.Name)) > 0 ||
		reg.Lease != "kubevip-"+reg.Name || len(reg.Nodes) == 0 || len(reg.Nodes) != len(reg.Addresses) {
		return errors.New("invalid public Service registration")
	}
	for i, node := range reg.Nodes {
		a, err := netip.ParseAddr(reg.Addresses[i])
		if err != nil || !a.Is4() || !a.IsGlobalUnicast() || a == ip || len(validation.IsDNS1123Subdomain(node)) > 0 ||
			slices.Contains(reg.Nodes[:i], node) || slices.Contains(reg.Addresses[:i], reg.Addresses[i]) {
			return fmt.Errorf("invalid or duplicate Service endpoint at index %d", i)
		}
	}
	return nil
}

func New(c *rest.Config, registration Registration) (*Reader, error) {
	if err := registration.validate(); err != nil {
		return nil, err
	}
	if c == nil {
		return nil, errors.New("missing Kubernetes client configuration")
	}
	coreAPI, err := core.NewForConfig(c)
	if err != nil {
		return nil, err
	}
	discoveryAPI, err := discovery.NewForConfig(c)
	if err != nil {
		return nil, err
	}
	coordinationAPI, err := coordination.NewForConfig(c)
	if err != nil {
		return nil, err
	}
	registration.Nodes = slices.Clone(registration.Nodes)
	registration.Addresses = slices.Clone(registration.Addresses)
	return &Reader{
		reg:       registration,
		services:  coreAPI.Services(metav1.NamespaceAll),
		endpoints: coreAPI.Endpoints(registration.Namespace),
		slices:    discoveryAPI.EndpointSlices(registration.Namespace),
		leases:    coordinationAPI.Leases(registration.Namespace),
		now:       fence.Now,
	}, nil
}

// Read brackets the Kubernetes objects with Lease reads. The owner must
// have renewed during the lifetime of this Reader, in this exact term.
func (r *Reader) Read(ctx context.Context) (Election, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	before, err := r.observe(ctx)
	if err != nil {
		return Election{}, err
	}
	if err = r.checkService(ctx, before.Index); err != nil {
		return Election{}, err
	}
	after, err := r.observe(ctx)
	if err != nil {
		return Election{}, err
	}
	if before != after {
		return Election{}, errors.New("public Service election changed during verification")
	}
	now, err := r.now()
	if err != nil {
		return Election{}, err
	}
	if now < r.last.started || now >= r.last.until {
		return Election{}, errors.New("waiting for a fresh kube-vip Lease renewal")
	}
	if err := ctx.Err(); err != nil {
		return Election{}, err
	}
	return after, nil
}

func (r *Reader) observe(ctx context.Context) (Election, error) {
	start, err := r.now()
	if err != nil {
		return Election{}, err
	}
	l, err := r.leases.Get(ctx, r.reg.Lease, metav1.GetOptions{})
	if err != nil {
		return Election{}, fmt.Errorf("get kube-vip Lease: %w", err)
	}
	return r.record(l, start)
}

// kube-vip 0.8.9 uses a 15 second Lease and renews every two seconds.
// RenewTime is a progress marker, never a remote deadline. A changed stamp
// was written after the previous observation began. That earlier boot-clock
// sample bounds the new grant even across a pause, a delayed API response or
// clock skew. Reserve the entire maximum kernel permit before expiry.
func (r *Reader) record(l *leasev1.Lease, start time.Duration) (Election, error) {
	const freshWindow = (15 - 3) * time.Second
	s := l.Spec
	if l.Namespace != r.reg.Namespace || l.Name != r.reg.Lease || l.UID == "" || l.ResourceVersion == "" ||
		l.DeletionTimestamp != nil || s.HolderIdentity == nil || s.LeaseDurationSeconds == nil ||
		*s.LeaseDurationSeconds != 15 || s.LeaseTransitions == nil || *s.LeaseTransitions < 0 ||
		s.RenewTime == nil || s.RenewTime.IsZero() {
		r.last = observation{}
		return Election{}, errors.New("invalid kube-vip Lease")
	}
	term := Election{Index: slices.Index(r.reg.Nodes, *s.HolderIdentity), UID: string(l.UID), Transitions: *s.LeaseTransitions}
	if term.Index < 0 || start < r.last.started {
		r.last = observation{}
		return Election{}, errors.New("unknown kube-vip holder or boot clock regression")
	}
	current := observation{Election: term, renewed: s.RenewTime.Time, started: start}
	if r.last.Election == term {
		switch {
		case current.renewed.Before(r.last.renewed):
			r.last = observation{}
			return Election{}, errors.New("kube-vip Lease renewal regressed")
		case current.renewed.After(r.last.renewed):
			current.until = r.last.started + freshWindow
		default:
			current.until = r.last.until
		}
	}
	r.last = current
	return term, nil
}
