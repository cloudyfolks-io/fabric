package netapitest

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"sync"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
)

// The fakes are safe to use while controllers run. Fail makes every later call that
// returns an error return this one; nil ends that.
type failure struct {
	mu  sync.Mutex
	err error
}

func (f *failure) Fail(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = err
}

// Programmed is what an owner has applied.
type Programmed struct {
	NATs []netapi.NAT
	LBs  []netapi.LB
}

// Programmer keeps what was applied in memory.
type Programmer struct {
	failure
	rows   map[netapi.Owner]Programmed
	counts map[netapi.Owner]map[string]netapi.HealthCount
}

func (p *Programmer) Apply(_ context.Context, o netapi.Owner, nats []netapi.NAT, lbs []netapi.LB) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.err != nil {
		return p.err
	}
	if p.rows == nil {
		p.rows = map[netapi.Owner]Programmed{}
	}
	p.rows[o] = Programmed{NATs: slices.Clone(nats), LBs: slices.Clone(lbs)}
	return nil
}

func (p *Programmer) ApplyNATs(ctx context.Context, o netapi.Owner, plan netapi.NATPlan) error {
	if plan.DryRun {
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.err
	}
	if len(plan.Wanted) == 0 {
		return p.Remove(ctx, o)
	}
	return p.Apply(ctx, o, plan.Wanted, nil)
}

func (p *Programmer) Remove(_ context.Context, o netapi.Owner) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.err != nil {
		return p.err
	}
	delete(p.rows, o)
	return nil
}

func (p *Programmer) Health(_ context.Context, o netapi.Owner) (map[string]netapi.HealthCount, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.counts[o], p.err
}

// Of returns what the owner has applied.
func (p *Programmer) Of(o netapi.Owner) (Programmed, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	rows, ok := p.rows[o]
	return rows, ok
}

// SetHealth sets what Health returns for the owner.
func (p *Programmer) SetHealth(o netapi.Owner, counts map[string]netapi.HealthCount) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.counts == nil {
		p.counts = map[netapi.Owner]map[string]netapi.HealthCount{}
	}
	p.counts[o] = counts
}

// Addresses hands out the addresses that Add gave a pool, in order, and keeps the claims
// in memory. It gives one address to a claim that names none.
type Addresses struct {
	failure
	free   map[string][]string // by pool
	claims map[string]netapi.Claim
}

// Add gives the pool addresses to hand out.
func (a *Addresses) Add(pool string, addresses ...string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.free == nil {
		a.free = map[string][]string{}
	}
	a.free[pool] = append(a.free[pool], addresses...)
}

func (a *Addresses) Claim(_ context.Context, c netapi.Claim) (netapi.Claim, error) {
	return a.claim(c, nil)
}

func (a *Addresses) ClaimShared(holders []string, successor netapi.Claim) error {
	if len(holders) == 0 || slices.Contains(holders, "") || successor.Key == "" || slices.Contains(holders, successor.Key) || len(successor.Addresses) == 0 {
		return errors.New("shared reservation requires distinct keys and assigned addresses")
	}
	_, err := a.claim(successor, holders)
	return err
}

func (a *Addresses) claim(c netapi.Claim, shared []string) (netapi.Claim, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.err != nil {
		return netapi.Claim{}, a.err
	}
	key := c.Pool + "/" + c.Key
	held, ok := a.claims[key]
	if ok && (len(c.Addresses) == 0 || slices.Equal(c.Addresses, held.Addresses)) {
		return held, nil
	}
	for other, claim := range a.claims {
		for _, address := range c.Addresses {
			if other != key && !slices.Contains(shared, claim.Key) && claim.Pool == c.Pool && slices.Contains(claim.Addresses, address) {
				return netapi.Claim{}, &netapi.Refusal{Reason: netv1.ReasonAddressInUse, Message: address + " is held by " + claim.Key}
			}
		}
	}
	if len(c.Addresses) == 0 {
		if len(a.free[c.Pool]) == 0 {
			return netapi.Claim{}, &netapi.Refusal{Reason: netv1.ReasonAddressExhausted, Message: fmt.Sprintf("pool %s is empty", c.Pool)}
		}
		c.Addresses = []string{a.free[c.Pool][0]}
	}
	if ok {
		a.giveBack(held)
	}
	if a.free != nil {
		a.free[c.Pool] = slices.DeleteFunc(a.free[c.Pool], func(f string) bool { return slices.Contains(c.Addresses, f) })
	}
	if c.MAC == "" {
		c.MAC = fmt.Sprintf("00:00:5e:00:53:%02x", len(a.claims)%256)
	}
	c.Addresses = slices.Clone(c.Addresses)
	if a.claims == nil {
		a.claims = map[string]netapi.Claim{}
	}
	a.claims[key] = c
	return c, nil
}

func (a *Addresses) giveBack(c netapi.Claim) {
	if a.free == nil {
		a.free = map[string][]string{}
	}
	for _, address := range c.Addresses {
		shared := false
		for _, other := range a.claims {
			if other.Key != c.Key && other.Pool == c.Pool && slices.Contains(other.Addresses, address) {
				shared = true
				break
			}
		}
		if !shared {
			a.free[c.Pool] = append(a.free[c.Pool], address)
		}
	}
}

func (a *Addresses) Release(pool, key string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if held, ok := a.claims[pool+"/"+key]; ok {
		a.giveBack(held)
		delete(a.claims, pool+"/"+key)
	}
}

// Held returns the claim of the key in the pool.
func (a *Addresses) Held(pool, key string) (netapi.Claim, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	c, ok := a.claims[pool+"/"+key]
	return c, ok
}

// Reservations returns a detached snapshot of all claims for an exact key.
func (a *Addresses) Reservations(key string) map[string][]string {
	a.mu.Lock()
	defer a.mu.Unlock()
	held := make(map[string][]string)
	for _, claim := range a.claims {
		if claim.Key == key {
			held[claim.Pool] = slices.Clone(claim.Addresses)
		}
	}
	return held
}

// RouterPorts records which routers exist and where they attach.
type RouterPorts struct {
	failure
	routers   map[string]netapi.Owner
	attached  map[string]bool // by port "<router>-<externalNetwork>"
	announced map[netip.Addr]string
	// addresses is what AttachExternal returns.
	addresses []netip.Addr
}

// SetAddresses sets what AttachExternal returns.
func (r *RouterPorts) SetAddresses(addresses ...netip.Addr) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.addresses = addresses
}

func (r *RouterPorts) EnsureRouter(router string, owner netapi.Owner) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err != nil {
		return r.err
	}
	if r.routers == nil {
		r.routers = map[string]netapi.Owner{}
	}
	r.routers[router] = owner
	return nil
}

func (r *RouterPorts) DeleteRouter(router string, _ netapi.Owner) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err != nil {
		return r.err
	}
	delete(r.routers, router)
	return nil
}

func (r *RouterPorts) AttachExternal(router, externalNetwork string) (string, []netip.Addr, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err != nil {
		return "", nil, r.err
	}
	port := router + "-" + externalNetwork
	if r.attached == nil {
		r.attached = map[string]bool{}
	}
	r.attached[port] = true
	return port, slices.Clone(r.addresses), nil
}

func (r *RouterPorts) DetachExternal(router, externalNetwork string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err != nil {
		return r.err
	}
	delete(r.attached, router+"-"+externalNetwork)
	return nil
}

func (r *RouterPorts) Announce(router, _ string, address netip.Addr) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err != nil {
		return r.err
	}
	if r.announced == nil {
		r.announced = map[netip.Addr]string{}
	}
	r.announced[address] = router
	return nil
}

// Router returns the owner of a router.
func (r *RouterPorts) Router(router string) (netapi.Owner, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	o, ok := r.routers[router]
	return o, ok
}

// Attached says whether the router is on the external network.
func (r *RouterPorts) Attached(router, externalNetwork string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.attached[router+"-"+externalNetwork]
}

// AnnouncedBy returns the router that announced the address.
func (r *RouterPorts) AnnouncedBy(address netip.Addr) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.announced[address]
}
