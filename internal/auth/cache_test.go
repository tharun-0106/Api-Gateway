package auth

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"api-gateway/internal/apikey"
	"api-gateway/internal/clock"
	"api-gateway/internal/store"
)

var start = time.Date(2027, 1, 15, 12, 0, 0, 0, time.UTC)

// fakeStore answers lookups from a map and counts them. A non-nil failWith
// makes every lookup fail; a non-nil gate holds lookups until it is closed.
type fakeStore struct {
	mu       sync.Mutex
	keys     map[apikey.Hash]store.Customer
	failWith error
	gate     chan struct{}
	calls    atomic.Int64
}

func newFakeStore() *fakeStore { return &fakeStore{keys: map[apikey.Hash]store.Customer{}} }

func (f *fakeStore) add(name string) (apikey.Hash, store.Customer) {
	_, h := apikey.Generate()
	c := store.Customer{ID: name + "-id", Name: name, Plan: store.Plan{ID: "pro", PerMinute: 100, PerMonth: 100000}}
	f.set(h, c)
	return h, c
}

func (f *fakeStore) set(h apikey.Hash, c store.Customer) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.keys[h] = c
}

func (f *fakeStore) remove(h apikey.Hash) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.keys, h)
}

func (f *fakeStore) fail(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failWith = err
}

func (f *fakeStore) lookup(ctx context.Context, h apikey.Hash) (store.Customer, error) {
	f.calls.Add(1)
	f.mu.Lock()
	gate, failWith := f.gate, f.failWith
	f.mu.Unlock()
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return store.Customer{}, ctx.Err()
		}
	}
	if failWith != nil {
		return store.Customer{}, failWith
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	c, ok := f.keys[h]
	if !ok {
		return store.Customer{}, store.ErrNotFound
	}
	return c, nil
}

func newTestCache(f *fakeStore, clk clock.Clock, maxEntries int) *Cache {
	return NewCache(f.lookup, clk, 5*time.Second, maxEntries, slog.New(slog.DiscardHandler))
}

func mustGet(t *testing.T, c *Cache, h apikey.Hash) (store.Customer, bool) {
	t.Helper()
	cust, found, err := c.Get(t.Context(), h)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	return cust, found
}

func TestCacheHitWithinTTL(t *testing.T) {
	f := newFakeStore()
	h, want := f.add("acme")
	clk := clock.NewFake(start)
	c := newTestCache(f, clk, 100)

	for range 3 {
		got, found := mustGet(t, c, h)
		if !found || got != want {
			t.Fatalf("got %+v, %v; want %+v, true", got, found, want)
		}
		clk.Advance(time.Second)
	}
	if n := f.calls.Load(); n != 1 {
		t.Fatalf("%d lookups within the TTL, want 1", n)
	}
}

func TestCacheRefetchesAfterTTL(t *testing.T) {
	f := newFakeStore()
	h, cust := f.add("acme")
	clk := clock.NewFake(start)
	c := newTestCache(f, clk, 100)
	mustGet(t, c, h)

	// A plan change becomes visible once the entry expires, not before.
	cust.Plan.ID = "enterprise"
	f.set(h, cust)
	clk.Advance(5*time.Second - time.Nanosecond)
	if got, _ := mustGet(t, c, h); got.Plan.ID != "pro" {
		t.Fatalf("plan = %s before the TTL, want the cached pro", got.Plan.ID)
	}
	clk.Advance(time.Nanosecond)
	if got, _ := mustGet(t, c, h); got.Plan.ID != "enterprise" {
		t.Fatalf("plan = %s after the TTL, want enterprise", got.Plan.ID)
	}

	// A revoked key stops working once the entry expires.
	f.remove(h)
	clk.Advance(5 * time.Second)
	if _, found := mustGet(t, c, h); found {
		t.Fatal("revoked key still found after the TTL")
	}
}

func TestCacheRemembersUnknownKeys(t *testing.T) {
	f := newFakeStore()
	_, h := apikey.Generate()
	clk := clock.NewFake(start)
	c := newTestCache(f, clk, 100)

	for range 5 {
		if _, found := mustGet(t, c, h); found {
			t.Fatal("unknown key found")
		}
	}
	if n := f.calls.Load(); n != 1 {
		t.Fatalf("%d lookups for one unknown key, want 1", n)
	}
	clk.Advance(5 * time.Second)
	mustGet(t, c, h)
	if n := f.calls.Load(); n != 2 {
		t.Fatalf("%d lookups after the TTL, want 2", n)
	}
}

func TestCacheMergesConcurrentLookups(t *testing.T) {
	f := newFakeStore()
	h, want := f.add("acme")
	f.gate = make(chan struct{})
	c := newTestCache(f, clock.NewFake(start), 100)

	const n = 50
	var wg sync.WaitGroup
	results := make(chan store.Customer, n)
	for range n {
		wg.Go(func() {
			got, found, err := c.Get(t.Context(), h)
			if err != nil || !found {
				t.Errorf("Get = %v, %v", found, err)
			}
			results <- got
		})
	}
	// Every caller is now either waiting on the single lookup or about to.
	waitUntil(t, func() bool { return f.calls.Load() == 1 })
	close(f.gate)
	wg.Wait()
	close(results)
	for got := range results {
		if got != want {
			t.Fatalf("got %+v, want %+v", got, want)
		}
	}
	if calls := f.calls.Load(); calls != 1 {
		t.Fatalf("%d lookups for %d concurrent requests, want 1", calls, n)
	}
}

// A caller that gives up must not cancel the lookup others are waiting on.
func TestCacheCallerLeavingDoesNotCancelLookup(t *testing.T) {
	f := newFakeStore()
	h, _ := f.add("acme")
	f.gate = make(chan struct{})
	c := newTestCache(f, clock.NewFake(start), 100)

	ctx, cancel := context.WithCancel(t.Context())
	first := make(chan error, 1)
	go func() {
		_, _, err := c.Get(ctx, h)
		first <- err
	}()
	waitUntil(t, func() bool { return f.calls.Load() == 1 })

	second := make(chan bool, 1)
	go func() {
		_, found, err := c.Get(t.Context(), h)
		if err != nil {
			t.Errorf("second caller: %v", err)
		}
		second <- found
	}()
	cancel()
	if err := <-first; !errors.Is(err, context.Canceled) {
		t.Fatalf("first caller err = %v, want context.Canceled", err)
	}
	close(f.gate)
	if !<-second {
		t.Fatal("second caller did not get the key")
	}
}

func TestCacheSizeIsBounded(t *testing.T) {
	f := newFakeStore()
	c := newTestCache(f, clock.NewFake(start), 10)
	for range 100 {
		_, h := apikey.Generate()
		mustGet(t, c, h)
	}
	if n := c.Len(); n != 10 {
		t.Fatalf("cache holds %d entries, want the limit of 10", n)
	}
}

func TestCacheSweepRemovesIdleEntries(t *testing.T) {
	f := newFakeStore()
	busy, _ := f.add("busy")
	idle, _ := f.add("idle")
	clk := clock.NewFake(start)
	c := newTestCache(f, clk, 100)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { c.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()
	waitUntil(t, func() bool { return clk.Waiters() == 1 })

	mustGet(t, c, busy)
	mustGet(t, c, idle)
	clk.Advance(30 * time.Second)
	mustGet(t, c, busy) // used again, so not idle at the sweep
	clk.Advance(30 * time.Second)

	waitUntil(t, func() bool { return c.Len() == 1 })
	c.mu.Lock()
	_, kept := c.entries[busy]
	c.mu.Unlock()
	if !kept {
		t.Fatal("the sweep removed the entry still in use")
	}
}

func TestCacheLookupFailureIsUnavailable(t *testing.T) {
	f := newFakeStore()
	f.fail(errors.New("connection refused"))
	_, h := apikey.Generate()
	c := newTestCache(f, clock.NewFake(start), 100)

	if _, _, err := c.Get(t.Context(), h); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("err = %v, want ErrUnavailable", err)
	}
	// Failures are not cached: the next request tries again.
	f.fail(nil)
	mustGet(t, c, h)
	if n := f.calls.Load(); n != 2 {
		t.Fatalf("%d lookups, want 2", n)
	}
}

// waitUntil polls cond. It waits for goroutines to reach a point, not for
// time to pass.
func waitUntil(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for condition")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestCacheServesLastResultWhenLookupFails(t *testing.T) {
	f := newFakeStore()
	known, want := f.add("acme")
	_, unknown := apikey.Generate()
	clk := clock.NewFake(start)
	c := newTestCache(f, clk, 100)
	mustGet(t, c, known)
	mustGet(t, c, unknown)

	f.fail(errors.New("connection refused"))
	clk.Advance(5 * time.Second)
	calls := f.calls.Load()

	got, found := mustGet(t, c, known)
	if !found || got != want {
		t.Fatalf("known key during outage = %+v, %v; want the cached customer", got, found)
	}
	if _, found := mustGet(t, c, unknown); found {
		t.Fatal("key cached as unknown was found during the outage")
	}
	// After a failed refresh, the next try waits a full TTL.
	clk.Advance(5*time.Second - time.Nanosecond)
	mustGet(t, c, known)
	if n := f.calls.Load() - calls; n != 2 {
		t.Fatalf("%d lookups during the outage, want 2 (one per key per TTL)", n)
	}

	// A key never seen before cannot be answered.
	_, fresh := apikey.Generate()
	if _, _, err := c.Get(t.Context(), fresh); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("new key during outage: err = %v, want ErrUnavailable", err)
	}

	// Once Postgres is back, changes show up again.
	f.fail(nil)
	f.remove(known)
	clk.Advance(5 * time.Second)
	if _, found := mustGet(t, c, known); found {
		t.Fatal("key removed after recovery is still found")
	}
}
