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

// record stands in for the usage record in Postgres.
type record struct {
	mu    sync.Mutex
	used  int64
	err   error
	calls int
	wait  chan struct{} // if set, each call blocks until it is closed
}

func (r *record) total(context.Context, string, string) (int64, error) {
	r.mu.Lock()
	r.calls++
	wait := r.wait
	r.mu.Unlock()
	if wait != nil {
		<-wait
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.used, r.err
}

func (r *record) set(used int64, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.used, r.err = used, err
}

func (r *record) add(n int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.used += n
}

func (r *record) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls
}

// inEachMode runs a test with a Redis call per request and with leases of the
// given size. Size 1 makes every request need Redis, as in simple mode.
func inEachMode(t *testing.T, size int, test func(t *testing.T, m *BatchOptions)) {
	t.Parallel()
	o := batch(size)
	for name, m := range map[string]*BatchOptions{"simple": nil, "batch": &o} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			test(t, m)
		})
	}
}

// newLimiter returns a limiter for f's customer, connecting through redisURL.
// Its clock stands at a date far from Redis's, so every test also covers a
// gateway whose own clock has the wrong month.
func newLimiter(t *testing.T, m *BatchOptions, redisURL string, rec *record) (*Limiter, *clock.Fake) {
	t.Helper()
	return newLimiterWith(t, redisURL, rec, Options{Timeout: 5 * time.Second, Batch: m})
}

func newLimiterWith(t *testing.T, redisURL string, rec *record, opts Options) (*Limiter, *clock.Fake) {
	t.Helper()
	clk := clock.NewFake(time.Date(2031, 5, 1, 0, 0, 0, 0, time.UTC))
	rdb := open(t, redisURL, opts.Timeout)
	return NewLimiter(rdb, opts, rec.total, clk, slog.New(slog.DiscardHandler)), clk
}

func (f *fixture) customer(p store.Plan) store.Customer {
	return store.Customer{ID: f.id, Name: "test", Plan: p}
}

func TestFirstRequestRebuildsFromTheRecord(t *testing.T) {
	inEachMode(t, 50, func(t *testing.T, m *BatchOptions) {
		f := newFixture(t)
		rec := &record{used: 97}
		l, _ := newLimiter(t, m, redistest.URL(t), rec)
		c := f.customer(plan(1000, 100))

		for want := int64(2); want >= 0; want-- {
			r, err := l.Reserve(t.Context(), c)
			if err != nil || r.Decision != Allowed || r.Remaining != want || r.Limit != 100 {
				t.Fatalf("got %+v, %v; want allowed with %d of 100 remaining", r, err, want)
			}
			if r.Period() != f.period.Name {
				t.Fatalf("counted toward %s, want Redis's month %s", r.Period(), f.period.Name)
			}
		}
		r, err := l.Reserve(t.Context(), c)
		if err != nil || r.Decision != QuotaExceeded {
			t.Fatalf("got %+v, %v; want quota exceeded", r, err)
		}
		if month := time.Duration(f.period.end-f.period.start) * time.Second; r.RetryAfter <= 0 || r.RetryAfter > month {
			t.Fatalf("retry after %v, want the time until the month ends", r.RetryAfter)
		}
		if n := rec.count(); n != 1 {
			t.Fatalf("the record was read %d times, want 1", n)
		}
	})
}

func TestQuotaSurvivesRedisLosingItsData(t *testing.T) {
	inEachMode(t, 50, func(t *testing.T, m *BatchOptions) {
		f := newFixture(t)
		rec := &record{used: 0}
		l, _ := newLimiter(t, m, redistest.URL(t), rec)
		c := f.customer(plan(1000, 10))
		for range 6 {
			if r, err := l.Reserve(t.Context(), c); err != nil || r.Decision != Allowed {
				t.Fatalf("got %+v, %v", r, err)
			}
		}
		rec.set(6, nil) // those six have reached Postgres
		f.rdb.Del(t.Context(), quotaKey(f.id, f.period), rateKey(f.id))
		if r, err := l.Reserve(t.Context(), c); err != nil || r.Decision != Allowed || r.Remaining != 3 {
			t.Fatalf("after Redis was emptied: %+v, %v; want 3 of 10 remaining", r, err)
		}
	})
}

func TestRequestsShareARunningRebuild(t *testing.T) {
	inEachMode(t, 50, func(t *testing.T, m *BatchOptions) {
		f := newFixture(t)
		rec := &record{used: 50, wait: make(chan struct{})}
		l, _ := newLimiter(t, m, redistest.URL(t), rec)
		c := f.customer(plan(100_000, 60))

		// Clients that leave stop waiting. They neither stop the rebuild nor start
		// another one.
		gone, cancel := context.WithCancel(t.Context())
		cancel()
		for range 20 {
			if _, err := l.Reserve(gone, c); !errors.Is(err, context.Canceled) {
				t.Fatalf("err = %v, want context.Canceled", err)
			}
		}
		close(rec.wait)
		if r, err := l.Reserve(t.Context(), c); err != nil || r.Remaining != 9 {
			t.Fatalf("got %+v, %v; want 9 remaining", r, err)
		}
		if n := rec.count(); n != 1 {
			t.Fatalf("the record was read %d times, want 1", n)
		}
	})
}

// A request that found the quota missing just before a rebuild finished may
// start another. That must not change what is allowed.
func TestConcurrentRequestsDuringRebuilds(t *testing.T) {
	inEachMode(t, 50, func(t *testing.T, m *BatchOptions) {
		f := newFixture(t)
		l, _ := newLimiter(t, m, redistest.URL(t), &record{used: 50})
		c := f.customer(plan(100_000, 60))
		var allowed atomic.Int64
		var wg sync.WaitGroup
		for range 100 {
			wg.Go(func() {
				r, err := l.Reserve(t.Context(), c)
				if err != nil {
					t.Error(err)
				} else if r.Decision == Allowed {
					allowed.Add(1)
				}
			})
		}
		wg.Wait()
		if allowed.Load() != 10 {
			t.Fatalf("%d allowed, want the 10 that were left", allowed.Load())
		}
	})
}

func TestFailedRebuildIsRetriedAfterASecond(t *testing.T) {
	inEachMode(t, 50, func(t *testing.T, m *BatchOptions) {
		f := newFixture(t)
		rec := &record{err: errors.New("postgres is down")}
		l, clk := newLimiter(t, m, redistest.URL(t), rec)
		c := f.customer(plan(100, 100))
		for range 5 {
			if _, err := l.Reserve(t.Context(), c); !errors.Is(err, ErrUnavailable) {
				t.Fatalf("err = %v, want ErrUnavailable", err)
			}
		}
		if n := rec.count(); n != 1 {
			t.Fatalf("Postgres was asked %d times within a second, want 1", n)
		}
		rec.set(5, nil)
		clk.Advance(rebuildRetry)
		if r, err := l.Reserve(t.Context(), c); err != nil || r.Remaining != 94 {
			t.Fatalf("after Postgres came back: %+v, %v; want 94 remaining", r, err)
		}

		l.rebuilds[rebuildKey{"someone", "2027-01"}] = &rebuild{failed: clk.Now()}
		l.sweep()
		if len(l.rebuilds) != 1 {
			t.Fatal("sweep forgot a failure that is still fresh")
		}
		clk.Advance(rebuildRetry)
		l.sweep()
		if len(l.rebuilds) != 0 {
			t.Fatal("sweep kept an old failure")
		}
	})
}

func TestReleaseReturnsOneRequest(t *testing.T) {
	inEachMode(t, 50, func(t *testing.T, m *BatchOptions) {
		f := newFixture(t)
		l, _ := newLimiter(t, m, redistest.URL(t), &record{})
		c := f.customer(plan(100, 1))
		r, err := l.Reserve(t.Context(), c)
		if err != nil || r.Decision != Allowed {
			t.Fatalf("got %+v, %v", r, err)
		}
		// The client is gone, which is when many releases happen.
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		l.Release(ctx, r)
		if r, err := l.Reserve(t.Context(), c); err != nil || r.Decision != Allowed {
			t.Fatalf("after the release: %+v, %v; want the one request back", r, err)
		}
		r, err = l.Reserve(t.Context(), c)
		if err != nil || r.Decision != QuotaExceeded {
			t.Fatalf("got %+v, %v; want quota exceeded", r, err)
		}
		l.Release(t.Context(), r) // nothing was reserved, so nothing to give back
		if n := f.used(); n != 1 {
			t.Fatalf("used = %d, want 1", n)
		}
	})
}

func TestUnreachableRedisIsUnavailable(t *testing.T) {
	inEachMode(t, 1, func(t *testing.T, m *BatchOptions) {
		f := newFixture(t)
		relay := redistest.NewRelay(t)
		l, _ := newLimiter(t, m, relay.URL, &record{})
		c := f.customer(plan(100, 100))
		if _, err := l.Reserve(t.Context(), c); err != nil {
			t.Fatal(err)
		}
		relay.Cut()
		if _, err := l.Reserve(t.Context(), c); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("err = %v, want ErrUnavailable", err)
		}
		relay.Restore()
		if r, err := l.Reserve(t.Context(), c); err != nil || r.Decision != Allowed {
			t.Fatalf("after Redis came back: %+v, %v", r, err)
		}
	})
}

func TestOpenAllowsWithinTheLocalRateLimit(t *testing.T) {
	inEachMode(t, 50, func(t *testing.T, m *BatchOptions) {
		for name, broken := range map[string]func(*redistest.Relay, *record){
			"Redis is unreachable": func(r *redistest.Relay, _ *record) { r.Cut() },
			"Redis is empty and Postgres is down": func(_ *redistest.Relay, rec *record) {
				rec.set(0, errors.New("postgres is down"))
			},
		} {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				f := newFixture(t)
				relay, rec := redistest.NewRelay(t), &record{}
				broken(relay, rec)
				l, clk := newLimiterWith(t, relay.URL, rec, Options{Timeout: 5 * time.Second, Open: true, Batch: m})
				c := f.customer(plan(3, 1)) // the monthly limit cannot be enforced now
				for i := range 3 {
					r, err := l.Reserve(t.Context(), c)
					if err != nil || r.Decision != Allowed || r.Remaining != Unknown {
						t.Fatalf("request %d: %+v, %v; want allowed with unknown remaining", i+1, r, err)
					}
					if want := PeriodAt(clk.Now()).Name; r.Period() != want {
						t.Fatalf("counted toward %s, want the gateway's own month %s", r.Period(), want)
					}
				}
				r, err := l.Reserve(t.Context(), c)
				if err != nil || r.Decision != RateLimited || r.RetryAfter != 20*time.Second {
					t.Fatalf("fourth request: %+v, %v; want rate limited for 20 s", r, err)
				}
			})
		}
	})
}

func TestUsageFromAnOutageReachesRedis(t *testing.T) {
	inEachMode(t, 1, func(t *testing.T, m *BatchOptions) {
		for name, fail := range map[string]func(*redistest.Relay){
			"Redis was cut off": (*redistest.Relay).Cut,
			// The scripts ran but nobody heard back, so Redis has counted these
			// requests already. They must not be added a second time.
			"only replies were lost": (*redistest.Relay).Mute,
		} {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				f := newFixture(t)
				relay, rec := redistest.NewRelay(t), &record{}
				l, _ := newLimiterWith(t, relay.URL, rec, Options{Timeout: 300 * time.Millisecond, Open: true, Batch: m})
				// Without Redis the gateway goes by its own clock, so set it right.
				l.clk = clock.NewFake(time.Unix(f.period.start, 0).Add(time.Hour))
				c := f.customer(plan(1000, 100))
				sent := int64(0)
				serve := func(n int) {
					t.Helper()
					for range n {
						r, err := l.Reserve(t.Context(), c)
						if err != nil || r.Decision != Allowed {
							t.Fatalf("got %+v, %v", r, err)
						}
						sent++
						rec.set(sent, nil)
						l.Sent(r)
					}
				}
				serve(2)
				fail(relay)
				serve(3)
				l.CatchUp(t.Context()) // Redis is still away: nothing happens
				relay.Restore()
				l.CatchUp(t.Context())
				if n := f.used(); n != 5 {
					t.Fatalf("Redis counts %d after the outage, want all 5", n)
				}
				serve(1)
				reads := rec.count()
				l.CatchUp(t.Context())
				if rec.count() != reads || f.used() != 6 {
					t.Fatalf("caught up again with nothing to do; used = %d, want 6", f.used())
				}
			})
		}
	})
}

func TestCatchUpRetriesWhenPostgresFails(t *testing.T) {
	inEachMode(t, 50, func(t *testing.T, m *BatchOptions) {
		f := newFixture(t)
		f.restoreTo(1)
		rec := &record{err: errors.New("postgres is down")}
		l, _ := newLimiter(t, m, redistest.URL(t), rec)
		l.Sent(Reservation{customerID: f.id, period: f.period})
		l.CatchUp(t.Context())
		rec.set(9, nil)
		l.CatchUp(t.Context())
		if n := f.used(); n != 9 {
			t.Fatalf("used = %d, want 9 once Postgres answered", n)
		}
	})
}
