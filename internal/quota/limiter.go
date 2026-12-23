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

// Options are the limiter's settings.
type Options struct {
	Timeout time.Duration // for each Redis call
	// Open allows requests when quota cannot be checked, instead of refusing
	// them. They are still counted for billing, and limited per minute within
	// this gateway.
	Open bool
	// Batch serves requests from leases held in memory. If nil, every request
	// asks Redis.
	Batch *BatchOptions

	// For metrics; each may be nil. They must not block.
	OnCall     func(script string, err error)
	OnDecision func(decision string)
	OnLease    func(event string, leases int64)
}

// Unknown is Reservation.Remaining when quota could not be checked.
const Unknown = -1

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
	Remaining  int64         // left this month, or Unknown
	RetryAfter time.Duration // when a refused request could succeed

	customerID string
	period     Period
	gen        string // empty if nothing was reserved in Redis
	lease      *lease // set if the request was taken from a lease
}

// Period is the month this request counts toward, fixed when it was reserved.
func (r Reservation) Period() string { return r.period.Name }

// Limiter enforces plans, either with one Redis script per request or from
// leases that it holds in memory.
type Limiter struct {
	scripts scripts
	leases  *leases // nil: ask Redis for every request
	open    bool
	decided func(decision string)
	onLease func(event string, leases int64)
	total   Total
	clk     clock.Clock
	log     *slog.Logger

	period atomic.Pointer[Period] // Redis's current month, as last seen
	down   atomic.Bool            // so an outage is logged once, not per request
	// Live gateways that share the per-minute limits; 1 without leases.
	gateways    atomic.Int64
	gatewaysKey string
	local       *buckets // rate limits of leased requests, and while Redis is unreachable

	mu       sync.Mutex
	rebuilds map[rebuildKey]*rebuild
	behind   map[rebuildKey]behind // requests were sent that Redis may not count
}

// behind is a customer whose count in Redis has to be compared with the record.
type behind struct {
	period Period
	after  time.Time // not before this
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
func NewLimiter(rdb *redis.Client, opts Options, total Total, clk clock.Clock, log *slog.Logger) *Limiter {
	l := &Limiter{
		scripts:     scripts{rdb: rdb, timeout: opts.Timeout, onCall: opts.OnCall},
		open:        opts.Open,
		decided:     opts.OnDecision,
		onLease:     opts.OnLease,
		total:       total,
		clk:         clk,
		log:         log,
		local:       newBuckets(clk),
		gatewaysKey: gatewaysKey,
		rebuilds:    map[rebuildKey]*rebuild{},
		behind:      map[rebuildKey]behind{},
	}
	l.gateways.Store(1)
	if opts.Batch != nil {
		l.leases = newLeases(*opts.Batch)
	}
	p := PeriodAt(clk.Now()) // a first guess; Redis corrects it
	l.period.Store(&p)
	return l
}

// Reserve takes one request from the customer's quota and rate limit, or says
// why not. The error is ErrUnavailable, or the context's if the client left.
// With Options.Open there is no ErrUnavailable: the request is allowed.
func (l *Limiter) Reserve(ctx context.Context, c store.Customer) (Reservation, error) {
	reserve := l.reserve
	if l.leases != nil {
		reserve = l.reserveLeased
	}
	r, err := reserve(ctx, c)
	unavailable := errors.Is(err, ErrUnavailable)
	if l.open && unavailable {
		r, err = l.unchecked(c), nil
	}
	if l.decided != nil {
		switch {
		case err == nil && r.Decision == Allowed && r.Remaining == Unknown:
			l.decided("unchecked")
		case err == nil:
			l.decided(string(r.Decision))
		case unavailable:
			l.decided("unavailable")
		}
	}
	return r, err
}

// unchecked decides without Redis: only the local rate limit applies.
func (l *Limiter) unchecked(c store.Customer) Reservation {
	r := Reservation{
		Decision: Allowed, Limit: c.Plan.PerMonth, Remaining: Unknown,
		customerID: c.ID, period: PeriodAt(l.clk.Now()),
	}
	if wait := l.local.take(c.ID, l.share(c.Plan.PerMinute)); wait > 0 {
		r.Decision, r.RetryAfter = RateLimited, wait
	}
	return r
}

func (l *Limiter) reserve(ctx context.Context, c store.Customer) (Reservation, error) {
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

// Sent notes that r's request went to a backend. Call it after the request has
// been counted. If Redis was not asked about it, Redis has to learn of it later.
func (l *Limiter) Sent(r Reservation) {
	if r.gen != "" || r.lease != nil && l.leases.noteSent(r.lease) {
		return
	}
	l.noteBehind(r.customerID, r.period)
}

// noteBehind makes CatchUp compare a customer's quota with the usage record.
func (l *Limiter) noteBehind(customerID string, p Period) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.behind[rebuildKey{customerID, p.Name}] = behind{period: p}
}

// CatchUp raises Redis's counts to the usage record for customers with requests
// that Redis may not know of: sent while it was unreachable, or under a lease
// that expired before they were reported. Nothing else would trigger a rebuild,
// and the customer would keep that much extra quota for the rest of the month.
//
// Unused quota in live leases can hide missing requests, so while there are any
// the customer is looked at again after each lease time. Leases end when traffic
// does, and shrink near the limit, so what they hide shrinks too.
func (l *Limiter) CatchUp(ctx context.Context) {
	now := l.clk.Now()
	due := map[rebuildKey]Period{}
	l.mu.Lock()
	for k, b := range l.behind {
		if !now.Before(b.after) {
			due[k] = b.period
		}
	}
	l.mu.Unlock()
	if len(due) == 0 || l.scripts.ping(ctx) != nil {
		return
	}
	for k, p := range due {
		// Cleared before the record is read: a request sent after that sets it
		// again, so it cannot be missed.
		l.mu.Lock()
		delete(l.behind, k)
		l.mu.Unlock()
		var err error
		if l.leases != nil {
			// Unused quota in an expired lease would hide missing requests.
			var n int64
			if n, err = l.scripts.reclaim(ctx, k.customer, p); n > 0 {
				l.leaseEvent("reclaimed", n)
			}
		}
		var used, leased int64
		if err == nil {
			used, leased, err = l.restore(ctx, k.customer, p)
		}
		if err != nil {
			l.noteBehind(k.customer, p)
			l.log.Warn("cannot add recorded usage to Redis; will retry", "err", err, "customer_id", k.customer)
			return
		}
		if leased > 0 && l.leases != nil {
			l.mu.Lock()
			if _, again := l.behind[k]; !again {
				l.behind[k] = behind{period: p, after: now.Add(l.leases.opts.LeaseTime)}
			}
			l.mu.Unlock()
		}
		l.log.Info("recorded usage added to Redis", "customer_id", k.customer, "period", p.Name, "used", used)
	}
}

// Release gives back a reservation whose request was never sent. If it fails,
// Redis counts one request too many, which never gives quota away. It is not
// tried again, because the first try may have worked.
func (l *Limiter) Release(ctx context.Context, r Reservation) {
	if r.lease != nil {
		l.leases.giveBack(r.lease)
		return
	}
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
	used, _, err := l.restore(ctx, k.customer, p)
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

// restore makes Redis count at least the recorded total, which it returns with
// the number of requests leased.
func (l *Limiter) restore(ctx context.Context, customerID string, p Period) (used, leased int64, err error) {
	if used, err = l.total(ctx, customerID, p.Name); err != nil {
		return 0, 0, fmt.Errorf("read recorded usage: %w", err)
	}
	leased, err = l.scripts.restore(ctx, customerID, p, used)
	return used, leased, err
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
	var wg sync.WaitGroup
	if l.leases != nil {
		// Apart from the rest, which can wait for Postgres: leases must be
		// renewed in time.
		wg.Go(func() { l.every(ctx, l.leases.opts.ReportInterval, l.reportLeases) })
		wg.Go(func() {
			l.beat(ctx)
			l.every(ctx, heartbeatInterval, l.beat)
		})
	}
	l.every(ctx, rebuildRetry, func(ctx context.Context) {
		l.sweep()
		l.CatchUp(ctx)
	})
	wg.Wait()
}

func (l *Limiter) every(ctx context.Context, interval time.Duration, fn func(context.Context)) {
	t := l.clk.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C():
			fn(ctx)
		}
	}
}

// sweep forgets failed rebuilds that nobody has asked for again, and local
// buckets that are full.
func (l *Limiter) sweep() {
	l.local.sweep()
	l.mu.Lock()
	defer l.mu.Unlock()
	for k, rb := range l.rebuilds {
		if !rb.failed.IsZero() && l.clk.Since(rb.failed) >= rebuildRetry {
			delete(l.rebuilds, k)
		}
	}
}
