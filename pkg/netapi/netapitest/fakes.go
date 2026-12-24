// Package netapitest has the fakes of pkg/netapi for tests.
package netapitest

import (
	"context"
	"fmt"
	"net/netip"
	"slices"
	"sync"

	"github.com/cloudyfolks-io/fabric/pkg/netapi"
)

// Programmed is what an owner has applied.
type Programmed struct {
	NATs []netapi.NAT
	LBs  []netapi.LB
}

// Programmer keeps what was applied in memory.
type Programmer struct {
	mu     sync.Mutex
	Rows   map[netapi.Owner]Programmed
	Counts map[netapi.Owner]map[string]netapi.HealthCount
	Err    error
}

func (p *Programmer) Apply(_ context.Context, o netapi.Owner, nats []netapi.NAT, lbs []netapi.LB) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.Err != nil {
		return p.Err
	}
	if p.Rows == nil {
		p.Rows = map[netapi.Owner]Programmed{}
	}
	p.Rows[o] = Programmed{NATs: slices.Clone(nats), LBs: slices.Clone(lbs)}
	return nil
}

func (p *Programmer) Remove(_ context.Context, o netapi.Owner) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.Err != nil {
		return p.Err
	}
	delete(p.Rows, o)
	return nil
}

func (p *Programmer) Health(_ context.Context, o netapi.Owner) (map[string]netapi.HealthCount, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.Counts[o], p.Err
}

// Addresses hands out the addresses of Free, in order, and keeps the claims in memory.
type Addresses struct {
	mu     sync.Mutex
	Free   map[string][]string // by pool
	Claims map[string]netapi.Claim
}

func (a *Addresses) Claim(_ context.Context, c netapi.Claim) (netapi.Claim, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	key := c.Pool + "/" + c.Key
	if held, ok := a.Claims[key]; ok && (len(c.Addresses) == 0 || slices.Equal(c.Addresses, held.Addresses)) {
		return held, nil
	}
	for other, held := range a.Claims {
		for _, address := range c.Addresses {
			if other != key && held.Pool == c.Pool && slices.Contains(held.Addresses, address) {
				return netapi.Claim{}, &netapi.Refusal{Reason: "AddressInUse", Message: address + " is held by " + held.Key}
			}
		}
	}
	if len(c.Addresses) == 0 {
		if len(a.Free[c.Pool]) == 0 {
			return netapi.Claim{}, &netapi.Refusal{Reason: "AddressExhausted", Message: fmt.Sprintf("pool %s is empty", c.Pool)}
		}
		c.Addresses, a.Free[c.Pool] = a.Free[c.Pool][:1], a.Free[c.Pool][1:]
	}
	if a.Claims == nil {
		a.Claims = map[string]netapi.Claim{}
	}
	a.Claims[key] = c
	return c, nil
}

func (a *Addresses) Release(pool, key string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.Claims, pool+"/"+key)
}

// RouterPorts records which routers exist and where they attach.
type RouterPorts struct {
	mu        sync.Mutex
	Routers   map[string]netapi.Owner
	Attached  map[string][]netip.Addr // by port "<router>-<externalNetwork>"
	Announced map[netip.Addr]string   // router
	// Addresses is what AttachExternal returns.
	Addresses []netip.Addr
}

func (r *RouterPorts) EnsureRouter(router string, owner netapi.Owner) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.Routers == nil {
		r.Routers = map[string]netapi.Owner{}
	}
	r.Routers[router] = owner
	return nil
}

func (r *RouterPorts) DeleteRouter(router string, _ netapi.Owner) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.Routers, router)
	return nil
}

func (r *RouterPorts) AttachExternal(router, externalNetwork string) (string, []netip.Addr, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	port := router + "-" + externalNetwork
	if r.Attached == nil {
		r.Attached = map[string][]netip.Addr{}
	}
	r.Attached[port] = r.Addresses
	return port, r.Addresses, nil
}

func (r *RouterPorts) DetachExternal(router, externalNetwork string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.Attached, router+"-"+externalNetwork)
	return nil
}

func (r *RouterPorts) Announce(router, _ string, address netip.Addr) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.Announced == nil {
		r.Announced = map[netip.Addr]string{}
	}
	r.Announced[address] = router
	return nil
}
