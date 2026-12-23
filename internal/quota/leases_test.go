package quota

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"api-gateway/internal/clock"
	"api-gateway/internal/quota/redistest"
	"api-gateway/internal/store"
)

// eventually waits for another goroutine, not for time to pass.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !cond(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// calls counts Redis calls by script.
type calls struct {
	mu sync.Mutex
	n  map[string]int
}

func (c *calls) observe(script string, _ error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.n == nil {
		c.n = map[string]int{}
	}
	c.n[script]++
}

func (c *calls) of(script string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.n[script]
}

// gateway is one of several limiters that share a customer. Its requests are
// recorded in rec, which stands in for Postgres.
type gateway struct {
	*Limiter
	t     *testing.T
	clk   *clock.Fake
	rec   *record
	calls *calls
}

func newGateway(t *testing.T, name, url string, size int, rec *record) *gateway {
	t.Helper()
	g := &gateway{t: t, clk: clock.NewFake(time.Now()), rec: rec, calls: &calls{}}
	o := batch(size)
	o.Gateway = name
	g.Limiter = NewLimiter(open(t, url, time.Second), Options{Timeout: time.Second, Batch: &o, OnCall: g.calls.observe},
		rec.total, g.clk, slog.New(slog.DiscardHandler))
	return g
}

// serve reserves n requests and sends them.
func (g *gateway) serve(c store.Customer, n int) {
	g.t.Helper()
	for i := range n {
		r, err := g.Reserve(g.t.Context(), c)
		if err != nil || r.Decision != Allowed {
			g.t.Fatalf("request %d of %d: %+v, %v; want allowed", i+1, n, r, err)
		}
		g.rec.add(1)
		g.Sent(r)
	}
}

func (g *gateway) expect(c store.Customer, want Decision) Reservation {
	g.t.Helper()
	r, err := g.Reserve(g.t.Context(), c)
	if err != nil || r.Decision != want {
		g.t.Fatalf("got %+v, %v; want %s", r, err, want)
	}
	return r
}

// leaseID returns the ID of the customer's current lease.
func (g *gateway) leaseID(c store.Customer) string {
	g.leases.mu.Lock()
	defer g.leases.mu.Unlock()
	if le := g.leases.current[c.ID]; le != nil {
		return le.id
	}
	return ""
}

func TestLeaseServesFromMemory(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.restoreTo(0)
	g := newGateway(t, "a", redistest.URL(t), 50, &record{})
	c := f.customer(plan(1000, 1000))
	g.serve(c, 50)
	if n := g.calls.of("acquire"); n != 1 || g.calls.of("report")+g.calls.of("release") != 0 {
		t.Fatalf("%v Redis calls for a full lease, want 1 acquire", g.calls.n)
	}
	g.serve(c, 1)
	f.want("the second lease", 50, 50, 1)
	if n := g.calls.of("acquire"); n != 2 {
		t.Fatalf("%d acquires, want 2", n)
	}
}

func TestConcurrentRequestsOnLeases(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.restoreTo(700)
	rec := &record{used: 700}
	c := f.customer(plan(1_000_000, 1000))
	gateways := []*gateway{newGateway(t, "a", redistest.URL(t), 50, rec), newGateway(t, "b", redistest.URL(t), 50, rec)}
	var allowed, refused atomic.Int64
	var wg sync.WaitGroup
	for _, g := range gateways {
		wg.Go(func() { // reports run meanwhile, and must not disturb the counts
			for range 20 {
				g.reportLeases(t.Context())
			}
		})
		for range 400 {
			wg.Go(func() {
				r, err := g.Reserve(t.Context(), c)
				switch {
				case err != nil:
					t.Error(err)
				case r.Decision == Allowed:
					allowed.Add(1)
					rec.add(1)
					g.Sent(r)
				default:
					refused.Add(1)
				}
			})
		}
	}
	wg.Wait()
	if allowed.Load() != 300 || refused.Load() != 500 {
		t.Fatalf("%d allowed and %d refused, want the 300 that were left and 500", allowed.Load(), refused.Load())
	}
	for _, g := range gateways {
		g.Close(t.Context())
	}
	f.want("after both closed", 1000, 0, 0)
}

// A paused gateway wakes up with a lease that Redis has given to another one.
func TestPausedGatewayDoesNotUseItsOldLease(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.restoreTo(0)
	rec := &record{}
	c := f.customer(plan(1000, 4))
	paused, other := newGateway(t, "a", redistest.URL(t), 50, rec), newGateway(t, "b", redistest.URL(t), 50, rec)
	r := paused.expect(c, Allowed)
	paused.Release(t.Context(), r) // a lease of one, not used yet
	paused.clk.Advance(8 * time.Second)
	f.expire(paused.leaseID(c))
	other.serve(c, 4)
	paused.expect(c, QuotaExceeded)
	if rec.used != 4 {
		t.Fatalf("%d served, want 4", rec.used)
	}
}

func TestLeaseIsUsedUntilItsDeadline(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.restoreTo(0)
	relay := redistest.NewRelay(t)
	g := newGateway(t, "a", relay.URL, 50, &record{})
	c := f.customer(plan(1000, 1000))
	g.serve(c, 1)

	// A report moves the deadline to 8 s after it was sent.
	g.clk.Advance(5 * time.Second)
	g.serve(c, 1)
	g.reportLeases(t.Context())
	f.want("reported", 2, 48, 1)

	relay.Cut()
	g.clk.Advance(4 * time.Second)
	g.serve(c, 1) // Redis is away, but the lease is still good
	g.clk.Advance(4*time.Second - 1)
	g.reportLeases(t.Context()) // fails, so the deadline stays
	g.serve(c, 1)
	g.clk.Advance(1)
	if _, err := g.Reserve(t.Context(), c); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("err = %v at the deadline, want ErrUnavailable", err)
	}
	relay.Restore()
	g.serve(c, 1)
}

func TestLateReportIsRejectedAndCaughtUp(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.restoreTo(0)
	g := newGateway(t, "a", redistest.URL(t), 50, &record{})
	c := f.customer(plan(1000, 1000))
	g.serve(c, 15)
	g.reportLeases(t.Context())
	g.serve(c, 5)
	unsent := g.expect(c, Allowed)
	id := g.leaseID(c)
	f.expire(id)
	f.reclaimed()
	f.want("reclaimed", 15, 0, 0)

	g.reportLeases(t.Context())
	if g.leaseID(c) != "" {
		t.Fatal("the gateway kept a lease that Redis had rejected")
	}
	f.want("after the late report", 15, 0, 0)
	g.CatchUp(t.Context())
	f.want("caught up from the usage record", 20, 0, 0)

	// The request that was still on its way when the lease was lost.
	g.rec.add(1)
	g.Sent(unsent)
	g.CatchUp(t.Context())
	f.want("after the last request", 21, 0, 0)

	g.serve(c, 1)
	if g.leaseID(c) == id {
		t.Fatal("the old lease was used again")
	}
}

// The crashed gateway had written its usage to Postgres but not to Redis.
func TestCrashedGatewaysUsageIsCaughtUp(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.restoreTo(0)
	rec := &record{}
	c := f.customer(plan(1000, 1000))
	crashed, other := newGateway(t, "a", redistest.URL(t), 50, rec), newGateway(t, "b", redistest.URL(t), 50, rec)
	crashed.serve(c, 20)
	f.expire(crashed.leaseID(c))
	other.serve(c, 1)
	f.want("reclaimed on the next acquire", 0, 50, 1)
	other.Close(t.Context())
	f.want("without the crashed gateway's requests", 1, 0, 0)
	other.CatchUp(t.Context())
	f.want("caught up", 21, 0, 0)
}

// Unused quota in a live lease hides that Redis is missing requests. They must
// be added once it no longer does.
func TestCatchUpLooksAgainWhileQuotaIsLeased(t *testing.T) {
	t.Parallel()
	for name, end := range map[string]func(*gateway){
		"the customer goes idle": func(g *gateway) {
			g.clk.Advance(10 * time.Second)
			g.reportLeases(g.t.Context())
		},
		"the gateway stops": func(g *gateway) { g.Close(g.t.Context()) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.restoreTo(0)
			g := newGateway(t, "a", redistest.URL(t), 50, &record{})
			c := f.customer(plan(1000, 1000))
			g.serve(c, 20)
			f.expire(g.leaseID(c))
			g.reportLeases(t.Context()) // rejected
			g.serve(c, 1)
			g.reportLeases(t.Context())
			g.CatchUp(t.Context())
			f.want("hidden by the new lease", 1, 49, 1)
			reads := g.rec.count()
			g.CatchUp(t.Context())
			if g.rec.count() != reads {
				t.Fatal("looked again at once")
			}
			end(g)
			g.CatchUp(t.Context())
			f.want("no lease left to hide it", 21, 0, 0)
			reads = g.rec.count()
			g.clk.Advance(time.Hour)
			g.CatchUp(t.Context())
			if g.rec.count() != reads {
				t.Fatal("looked again with nothing left to find")
			}
		})
	}
}

func TestIdleLeaseIsReleased(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.restoreTo(0)
	g := newGateway(t, "a", redistest.URL(t), 50, &record{})
	c := f.customer(plan(1000, 1000))
	g.serve(c, 3)
	slow := g.expect(c, Allowed)

	g.clk.Advance(5 * time.Second)
	g.reportLeases(t.Context())
	f.want("idle, but one request is not sent yet", 3, 47, 1)
	g.rec.add(1)
	g.Sent(slow)
	g.reportLeases(t.Context())
	f.want("idle", 4, 0, 0)

	g.serve(c, 1)
	f.want("used again", 4, 50, 1)
	g.clk.Advance(5*time.Second - 1)
	g.reportLeases(t.Context())
	f.want("not idle for long enough", 5, 49, 1)
}

// The unit of a request on its way must not be given to another gateway.
func TestSpentLeaseWaitsForItsLastRequest(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.restoreTo(0)
	g := newGateway(t, "a", redistest.URL(t), 50, &record{})
	c := f.customer(plan(1000, 8)) // leases of 2, then 1
	g.serve(c, 1)
	slow := g.expect(c, Allowed)
	g.serve(c, 1)
	f.want("a new lease beside the spent one", 0, 3, 2)
	g.reportLeases(t.Context())
	f.want("reported", 2, 1, 1)
	g.Release(t.Context(), slow) // never sent
	g.reportLeases(t.Context())
	f.want("given back", 2, 0, 0)
}

func TestLeaseEndsWithItsMonth(t *testing.T) {
	t.Parallel()
	for name, end := range map[string]func(*gateway, store.Customer){
		"by a report":  func(g *gateway, _ store.Customer) { g.reportLeases(t.Context()) },
		"by a request": func(g *gateway, c store.Customer) { g.serve(c, 1) },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.restoreTo(0)
			g := newGateway(t, "a", redistest.URL(t), 50, &record{})
			c := f.customer(plan(1000, 1000))
			g.serve(c, 2)
			id := g.leaseID(c)
			// Move the month's end here rather than the clock, which would pass the
			// deadline too.
			g.leases.mu.Lock()
			left := g.leases.current[c.ID].monthEnd.Sub(g.clk.Now())
			if want := time.Until(time.Unix(f.period.end, 0)); (left - want).Abs() > time.Minute {
				t.Errorf("the month ends in %v, want %v", left, want)
			}
			g.leases.current[c.ID].monthEnd = g.clk.Now()
			g.leases.mu.Unlock()

			end(g, c)
			if g.leaseID(c) == id {
				t.Fatal("the old month's lease is still in use")
			}
			if n := f.rdb.Exists(t.Context(), leasePrefix(f.id)+id).Val(); n != 0 {
				t.Fatal("the old month's lease was not released")
			}
			if used, _ := f.counts(); used != 2 {
				t.Fatalf("used = %d, want the 2 sent under the old lease", used)
			}
		})
	}
}

func TestLostAcquireReply(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.restoreTo(0)
	relay := redistest.NewRelay(t)
	g := newGateway(t, "a", relay.URL, 50, &record{})
	c := f.customer(plan(1000, 1000))
	g.serve(c, 50) // so the scripts are loaded, and the next request needs a lease
	g.reportLeases(t.Context())
	f.want("spent", 50, 0, 0)
	relay.LoseNextReply()
	if _, err := g.Reserve(t.Context(), c); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("err = %v, want ErrUnavailable", err)
	}
	f.want("granted without anyone knowing", 50, 50, 1)
	ids := f.rdb.ZRange(t.Context(), leasesKey(f.id, f.period), 0, -1).Val()
	g.serve(c, 1)
	f.want("asked again", 50, 100, 2)
	f.expire(ids[0])
	f.reclaimed()
	f.want("the lost lease expired", 50, 50, 1)
}

func TestRetryAfterWhileQuotaIsLentOut(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.restoreTo(9)
	rec := &record{used: 9}
	c := f.customer(plan(1000, 10))
	a, b := newGateway(t, "a", redistest.URL(t), 50, rec), newGateway(t, "b", redistest.URL(t), 50, rec)
	held := a.expect(c, Allowed)
	if r := b.expect(c, QuotaExceeded); r.RetryAfter != 10*time.Second || r.Remaining != 0 || r.Limit != 10 {
		t.Fatalf("got %+v; want to try again after a lease time", r)
	}
	rec.add(1)
	a.Sent(held)
	a.reportLeases(t.Context())
	left := time.Until(time.Unix(f.period.end, 0))
	if r := b.expect(c, QuotaExceeded); (r.RetryAfter - left).Abs() > time.Minute {
		t.Fatalf("retry after %v once all is used, want until the month ends in %v", r.RetryAfter, left)
	}
}

func TestPlanChangeWithALease(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.restoreTo(0)
	g := newGateway(t, "a", redistest.URL(t), 50, &record{})
	if r := g.expect(f.customer(plan(1000, 1000)), Allowed); r.Remaining != 999 {
		t.Fatalf("%d remaining, want 999", r.Remaining)
	}
	// What is leased may still be used after a downgrade, but no more is granted.
	small := f.customer(plan(1000, 10))
	for range 49 {
		if r := g.expect(small, Allowed); r.Limit != 10 {
			t.Fatalf("limit %d, want 10", r.Limit)
		}
	}
	g.expect(small, QuotaExceeded)
	if r := g.expect(f.customer(plan(1000, 100)), Allowed); r.Remaining != 49 {
		t.Fatalf("%d remaining after an upgrade, want 49", r.Remaining)
	}
}

func TestCloseReturnsEverything(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.restoreTo(0)
	g := newGateway(t, "a", redistest.URL(t), 50, &record{})
	c := f.customer(plan(1000, 1000))
	g.serve(c, 3)
	cutOff := g.expect(c, Allowed)
	g.Close(t.Context())
	f.want("closed with one request cut off", 4, 0, 0)
	if _, err := g.Reserve(t.Context(), c); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("err = %v after closing, want ErrUnavailable", err)
	}
	g.Release(t.Context(), cutOff)
	g.reportLeases(t.Context())
	g.Close(t.Context())
	f.want("closed again", 4, 0, 0)
}

// A client that has left must not leave a lease behind that nobody gives back.
func TestCloseWaitsForARunningRefill(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	rec := &record{wait: make(chan struct{})}
	g := newGateway(t, "a", redistest.URL(t), 50, rec)
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := g.Reserve(gone, f.customer(plan(1000, 1000))); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	closed := make(chan struct{})
	go func() { defer close(closed); g.Close(t.Context()) }()
	eventually(t, "Close to start", g.leases.isClosed)
	close(rec.wait)
	<-closed
	f.want("closed", 0, 0, 0)
}

func TestRunReportsLeases(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.restoreTo(0)
	g := newGateway(t, "a", redistest.URL(t), 50, &record{})
	g.gatewaysKey = "gateways:{" + f.id + "}"
	g.serve(f.customer(plan(1000, 1000)), 7)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); g.Run(ctx) }()
	defer func() { cancel(); <-done }()
	eventually(t, "three tickers", func() bool { return g.clk.Waiters() == 3 })
	g.clk.Advance(time.Second)
	eventually(t, "a report", func() bool { used, _ := f.counts(); return used == 7 })
}

// Thousands of leases must be renewed well before their deadlines, and an outage
// must not cost one timeout for each.
func TestReportingStopsWhenRedisIsAway(t *testing.T) {
	t.Parallel()
	f, relay := newFixture(t), redistest.NewRelay(t)
	g := newGateway(t, "a", relay.URL, 50, &record{})
	g.gatewaysKey = "gateways:{" + f.id + "}"
	g.leases.opts.LeaseTime = time.Hour // real time passes in Redis, more on a busy machine
	const customers = 50
	for range customers {
		c := store.Customer{ID: redistest.CustomerID(), Plan: plan(1000, 1000)}
		g.serve(c, 1)
		t.Cleanup(func() { f.rdb.Del(context.WithoutCancel(t.Context()), quotaKey(c.ID, f.period)) })
	}
	g.reportLeases(t.Context())
	if n := g.calls.of("report"); n != customers {
		t.Fatalf("%d reports, want %d", n, customers)
	}
	relay.Cut()
	g.reportLeases(t.Context())
	if n := g.calls.of("report") - customers; n > maxReports {
		t.Fatalf("%d calls to an unreachable Redis, want at most %d", n, maxReports)
	}
	relay.Restore()
	g.reportLeases(t.Context())
	if n := len(g.leases.current); n != customers {
		t.Fatalf("%d leases left after the outage, want %d", n, customers)
	}
	g.Close(t.Context())
}
