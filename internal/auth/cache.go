// Package auth turns an X-API-Key header into a customer, through a short-lived
// cache in front of Postgres.
package auth

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"api-gateway/internal/apikey"
	"api-gateway/internal/clock"
	"api-gateway/internal/store"
)

// ErrUnavailable means a key could not be checked, so the request can be
// neither allowed nor refused as unknown.
var ErrUnavailable = errors.New("API key lookup unavailable")

// Lookup finds the customer for a key hash. It returns store.ErrNotFound for
// an unknown or revoked key; any other error means the answer is not known.
type Lookup func(ctx context.Context, h apikey.Hash) (store.Customer, error)

// idleAfter is how long an entry may go unused before the sweep removes it.
const idleAfter = time.Minute

// Cache remembers lookups, including keys that were not found, for ttl. A
// revoked key or a plan change therefore reaches this gateway within ttl.
// Not-found results are cached too, so repeated bad keys do not reach Postgres
// on every request.
type Cache struct {
	lookup Lookup
	clk    clock.Clock
	ttl    time.Duration
	max    int
	log    *slog.Logger

	mu       sync.Mutex
	entries  map[apikey.Hash]*entry
	inflight map[apikey.Hash]*call
}

type entry struct {
	customer store.Customer
	found    bool
	fetched  time.Time // when the result was last confirmed by a lookup
	used     time.Time
}

// call is one lookup in progress. Requests for the same key wait for it
// instead of sending their own query.
type call struct {
	done     chan struct{}
	customer store.Customer
	found    bool
	err      error
}

// NewCache returns a cache holding at most max entries.
func NewCache(lookup Lookup, clk clock.Clock, ttl time.Duration, maxEntries int, log *slog.Logger) *Cache {
	return &Cache{
		lookup:   lookup,
		clk:      clk,
		ttl:      ttl,
		max:      maxEntries,
		log:      log,
		entries:  map[apikey.Hash]*entry{},
		inflight: map[apikey.Hash]*call{},
	}
}

// Get returns the customer for h, and whether the key exists. The error is
// ErrUnavailable when the answer is not known, or the context's error if ctx
// ended while waiting.
func (c *Cache) Get(ctx context.Context, h apikey.Hash) (store.Customer, bool, error) {
	c.mu.Lock()
	now := c.clk.Now()
	if e, ok := c.entries[h]; ok && now.Sub(e.fetched) < c.ttl {
		e.used = now
		c.mu.Unlock()
		return e.customer, e.found, nil
	}
	cl, waiting := c.inflight[h]
	if !waiting {
		cl = &call{done: make(chan struct{})}
		c.inflight[h] = cl
	}
	c.mu.Unlock()

	if !waiting {
		// The lookup is shared, so one client going away must not cancel it
		// for the others. The store applies its own timeout.
		go c.fetch(context.WithoutCancel(ctx), h, cl)
	}
	select {
	case <-cl.done:
		return cl.customer, cl.found, cl.err
	case <-ctx.Done():
		return store.Customer{}, false, fmt.Errorf("wait for API key lookup: %w", ctx.Err())
	}
}

func (c *Cache) fetch(ctx context.Context, h apikey.Hash, cl *call) {
	cust, err := c.lookup(ctx, h)
	found := err == nil

	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.inflight, h)
	defer close(cl.done)

	now := c.clk.Now()
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		if e, ok := c.entries[h]; ok {
			// Postgres is unreachable, but this key was checked before, so
			// its last answer is used. Revoking a key needs Postgres too, so
			// during a full outage nothing can have changed. If only this
			// gateway lost Postgres, a revocation made meanwhile is missed
			// until it reconnects. The next try waits a full TTL, so an
			// outage costs one slow lookup per key per TTL, not per request.
			c.log.Warn("API key lookup failed; using the cached result", "err", err, "customer_id", e.customer.ID)
			e.fetched, e.used = now, now
			cl.customer, cl.found = e.customer, e.found
			return
		}
		c.log.Warn("API key lookup failed", "err", err)
		cl.err = fmt.Errorf("%w: %w", ErrUnavailable, err)
		return
	}
	c.putLocked(h, &entry{customer: cust, found: found, fetched: now, used: now})
	cl.customer, cl.found = cust, found
}

// putLocked stores e, first evicting an arbitrary entry if the cache is full.
// Go starts each map range at a random place, so the victim is hard to predict
// and no LRU bookkeeping is needed. The cost: a busy key can be evicted and
// looked up again, which only costs one query.
func (c *Cache) putLocked(h apikey.Hash, e *entry) {
	if _, ok := c.entries[h]; !ok && len(c.entries) >= c.max {
		for victim := range c.entries {
			delete(c.entries, victim)
			break
		}
	}
	c.entries[h] = e
}

// Len returns the number of cached keys.
func (c *Cache) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}

// Run removes entries that have not been used for a minute, until ctx ends.
func (c *Cache) Run(ctx context.Context) {
	t := c.clk.NewTicker(idleAfter)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C():
			c.sweep()
		}
	}
}

func (c *Cache) sweep() {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.clk.Now()
	for h, e := range c.entries {
		if now.Sub(e.used) >= idleAfter {
			delete(c.entries, h)
		}
	}
}
