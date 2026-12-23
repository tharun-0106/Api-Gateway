package quota

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"

	"api-gateway/internal/clock"
	"api-gateway/internal/store"
)

// ErrUnavailable means quota could not be checked: Redis is unreachable, or it
// lost the customer's quota and Postgres cannot say what it was.
var ErrUnavailable = errors.New("quota unavailable")

// rebuildRetry is how long a failed rebuild is remembered. Without it, every
// request would wait for its own Postgres timeout while Postgres is down.
const rebuildRetry = time.Second

// Total returns a customer's recorded usage for a period, from Postgres.
type Total func(ctx context.Context, customerID, period string) (int64, error)

// Decision is the answer to a request for quota.
type Decision string

const (
	Allowed       Decision = "allowed"
	RateLimited   Decision = "rate_limited"
	QuotaExceeded Decision = "quota_exceeded"
)

// Reservation is the outcome of one Reserve call.
type Reservation struct {
	Decision   Decision
	Limit      int64         // requests per month
	Remaining  int64         // left this month
	RetryAfter time.Duration // when a refused request could succeed

	customerID string
	period     Period
	gen        string
}

// Period is the month this request counts toward, fixed when it was reserved.
func (r Reservation) Period() string { return r.period.Name }

// Limiter enforces plans with one Redis script per request.
type Limiter struct {
	scripts scripts
	total   Total
	clk     clock.Clock
	log     *slog.Logger

	period atomic.Pointer[Period] // Redis's current month, as last seen
	down   atomic.Bool            // so an outage is logged once, not per request

	mu       sync.Mutex
	rebuilds map[rebuildKey]*rebuild
}

type rebuildKey struct{ customer, period string }

// rebuild is one attempt to restore a customer's quota, shared by every request
// that needs it. Failed attempts stay in the map for rebuildRetry.
type rebuild struct {
	done   chan struct{}
	err    error
	failed time.Time // zero while running
}

// NewLimiter returns a limiter over rdb, which rebuilds missing quota from total.
func NewLimiter(rdb *redis.Client, timeout time.Duration, total Total, clk clock.Clock, log *slog.Logger) *Limiter {
	l := &Limiter{
		scripts:  scripts{rdb: rdb, timeout: timeout},
		total:    total,
		clk:      clk,
		log:      log,
		rebuilds: map[rebuildKey]*rebuild{},
	}
	p := PeriodAt(clk.Now()) // a first guess; Redis corrects it
	l.period.Store(&p)
	return l
}

// Reserve takes one request from the customer's quota and rate limit, or says
// why not. The error is ErrUnavailable, or the context's if the client left.
func (l *Limiter) Reserve(ctx context.Context, c store.Customer) (Reservation, error) {
	// Normally one round. A new month and a missing quota each add one, and
	// both can happen together.
	for range 4 {
		p := *l.period.Load()
		r, err := l.scripts.reserve(ctx, c.ID, p, c.Plan)
		if err != nil {
			l.noteDown(err)
			return Reservation{}, fmt.Errorf("%w: %w", ErrUnavailable, err)
		}
		l.noteUp()

		res := Reservation{Limit: c.Plan.PerMonth, Remaining: r.remaining, customerID: c.ID, period: p}
		switch r.status {
		case statusOK:
			res.Decision, res.gen = Allowed, r.gen
			return res, nil
		case statusRate:
			res.Decision, res.RetryAfter = RateLimited, r.wait
			return res, nil
		case statusQuota:
			res.Decision, res.RetryAfter = QuotaExceeded, time.Duration(p.end-r.now)*time.Second
			return res, nil
		case statusPeriod:
			current := PeriodAt(time.Unix(r.now, 0))
			l.period.Store(&current)
		case statusMissing:
			if err := l.rebuild(ctx, c.ID, p); err != nil {
				return Reservation{}, err
			}
		default:
			return Reservation{}, fmt.Errorf("%w: unknown status %q", ErrUnavailable, r.status)
		}
	}
	return Reservation{}, fmt.Errorf("%w: quota state kept changing", ErrUnavailable)
}

// Release gives back a reservation whose request was never sent. If it fails,
// Redis counts one request too many, which never gives quota away. It is not
// tried again, because the first try may have worked.
func (l *Limiter) Release(ctx context.Context, r Reservation) {
	if r.gen == "" {
		return
	}
	if err := l.scripts.release(ctx, r.customerID, r.period, r.gen); err != nil {
		l.log.Warn("cannot release quota", "err", err, "customer_id", r.customerID)
	}
}

// rebuild restores a customer's quota from the usage record. Concurrent
// requests for the same customer share one attempt.
func (l *Limiter) rebuild(ctx context.Context, customerID string, p Period) error {
	k := rebuildKey{customerID, p.Name}
	l.mu.Lock()
	rb := l.rebuilds[k]
	if rb == nil || !rb.failed.IsZero() && l.clk.Since(rb.failed) >= rebuildRetry {
		rb = &rebuild{done: make(chan struct{})}
		l.rebuilds[k] = rb
		// Shared, so one client leaving must not cancel it for the others.
		go l.runRebuild(context.WithoutCancel(ctx), k, p, rb)
	}
	l.mu.Unlock()

	select {
	case <-rb.done:
		return rb.err
	case <-ctx.Done():
		return fmt.Errorf("wait for quota rebuild: %w", ctx.Err())
	}
}

func (l *Limiter) runRebuild(ctx context.Context, k rebuildKey, p Period, rb *rebuild) {
	used, err := l.restore(ctx, k.customer, p)
	l.mu.Lock()
	defer l.mu.Unlock()
	defer close(rb.done)
	if err != nil {
		rb.err = fmt.Errorf("%w: rebuild quota: %w", ErrUnavailable, err)
		rb.failed = l.clk.Now()
		l.log.Warn("cannot rebuild quota", "err", err, "customer_id", k.customer)
		return
	}
	delete(l.rebuilds, k)
	l.log.Info("quota rebuilt from the usage record", "customer_id", k.customer, "period", p.Name, "used", used)
}

// restore makes Redis count at least the recorded total, which it returns.
func (l *Limiter) restore(ctx context.Context, customerID string, p Period) (int64, error) {
	used, err := l.total(ctx, customerID, p.Name)
	if err != nil {
		return 0, fmt.Errorf("read recorded usage: %w", err)
	}
	return used, l.scripts.restore(ctx, customerID, p, used)
}

func (l *Limiter) noteDown(err error) {
	if !l.down.Swap(true) {
		l.log.Error("Redis unreachable; quota cannot be checked", "err", err)
	}
}

func (l *Limiter) noteUp() {
	if l.down.Load() && l.down.Swap(false) {
		l.log.Info("Redis reachable again")
	}
}

// Run does the limiter's periodic work until ctx ends.
func (l *Limiter) Run(ctx context.Context) {
	t := l.clk.NewTicker(rebuildRetry)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C():
			l.sweep()
		}
	}
}

// sweep forgets failed rebuilds that nobody has asked for again.
func (l *Limiter) sweep() {
	l.mu.Lock()
	defer l.mu.Unlock()
	for k, rb := range l.rebuilds {
		if !rb.failed.IsZero() && l.clk.Since(rb.failed) >= rebuildRetry {
			delete(l.rebuilds, k)
		}
	}
}
