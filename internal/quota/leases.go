package quota

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"sync"
	"time"

	"api-gateway/internal/store"
)

// lease is quota that this gateway took from Redis at once, to serve requests
// without asking again. Its fields are guarded by leases.mu.
type lease struct {
	id       string
	customer string
	period   Period
	granted  int64
	reserved int64 // requests that hold a unit, sent or not
	sent     int64 // the reserved requests that went to a backend; this is reported
	taken    int64 // the customer's used and leased requests, as Redis last said

	deadline time.Time // not used from here on, well before Redis can expire it
	monthEnd time.Time
	lastUsed time.Time

	busy bool // a call about it is running, so no other may start
	gone bool // Redis no longer counts it
}

func (le *lease) usable(now time.Time) bool {
	return le.reserved < le.granted && now.Before(le.deadline) && now.Before(le.monthEnd)
}

// unsent is how many requests hold a unit but have not gone to a backend. While
// there are any, the lease must not be released: Redis would give their units
// to someone else, and they could still be sent.
func (le *lease) unsent() int64 { return le.reserved - le.sent }

func (le *lease) remaining(perMonth int64) int64 {
	return max(0, perMonth-le.taken) + le.granted - le.reserved
}

// leases holds what this gateway has leased.
type leases struct {
	opts BatchOptions

	round     sync.Mutex // held for a whole round of reports; taken before mu
	mu        sync.Mutex
	current   map[string]*lease   // by customer; requests are served from these
	finishing map[*lease]struct{} // no longer used, but not yet released
	refills   map[string]*refill  // by customer
	closed    bool
}

// refill is one attempt to get a customer a new lease, shared by every request
// that needs it.
type refill struct {
	done    chan struct{}
	refused *Reservation // set if there is no quota
	err     error
}

func newLeases(opts BatchOptions) *leases {
	return &leases{
		opts:      opts,
		current:   map[string]*lease{},
		finishing: map[*lease]struct{}{},
		refills:   map[string]*refill{},
	}
}

func (ls *leases) isClosed() bool {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	return ls.closed
}

var errClosed = errors.New("the gateway is stopping")

// reserveLeased takes one request from the customer's lease and from the local
// rate limit, or from neither.
func (l *Limiter) reserveLeased(ctx context.Context, c store.Customer) (Reservation, error) {
	// Each round either takes a unit or waits for a refill. There is no limit on
	// rounds: near the monthly limit a lease holds one request, so many waiting
	// requests need many refills. It ends when the quota does.
	for {
		res, rf := l.takeUnit(ctx, c)
		if rf == nil {
			if wait := l.local.take(c.ID, l.share(c.Plan.PerMinute)); wait > 0 {
				l.leases.giveBack(res.lease)
				return Reservation{Decision: RateLimited, Limit: res.Limit, Remaining: res.Remaining + 1, RetryAfter: wait}, nil
			}
			return res, nil
		}
		select {
		case <-rf.done:
		case <-ctx.Done():
			return Reservation{}, fmt.Errorf("wait for a lease: %w", ctx.Err())
		}
		if rf.err != nil {
			return Reservation{}, rf.err
		}
		if rf.refused != nil {
			res := *rf.refused
			res.Limit = c.Plan.PerMonth
			return res, nil
		}
	}
}

// takeUnit reserves a unit of the customer's lease. If the lease cannot be used
// it returns the refill to wait for instead, which it starts if none is running.
func (l *Limiter) takeUnit(ctx context.Context, c store.Customer) (Reservation, *refill) {
	ls := l.leases
	ls.mu.Lock()
	defer ls.mu.Unlock()
	// Read under the lock, so waiting for it cannot carry a request past the deadline.
	now := l.clk.Now()
	if le := ls.current[c.ID]; le != nil && le.usable(now) {
		le.reserved++
		le.lastUsed = now
		return Reservation{
			Decision: Allowed, Limit: c.Plan.PerMonth, Remaining: le.remaining(c.Plan.PerMonth),
			customerID: c.ID, period: le.period, lease: le,
		}, nil
	}
	rf := ls.refills[c.ID]
	if rf == nil {
		rf = &refill{done: make(chan struct{})}
		if ls.closed {
			rf.err = fmt.Errorf("%w: %w", ErrUnavailable, errClosed)
			close(rf.done)
			return Reservation{}, rf
		}
		ls.refills[c.ID] = rf
		// Shared, so one client leaving must not cancel it for the others.
		go l.runRefill(context.WithoutCancel(ctx), c, rf)
	}
	return Reservation{}, rf
}

// giveBack returns the unit of a request that was not sent.
func (ls *leases) giveBack(le *lease) {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	le.reserved--
}

// noteSent counts a request sent under le. It returns false if Redis no longer
// counts the lease, so it will not learn of the request from a report.
func (ls *leases) noteSent(le *lease) bool {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	le.sent++
	return !le.gone
}

func (l *Limiter) runRefill(ctx context.Context, c store.Customer, rf *refill) {
	le, err := l.newLease(ctx, c, rf)
	ls := l.leases
	ls.mu.Lock()
	defer ls.mu.Unlock()
	if le != nil {
		ls.current[c.ID] = le
	}
	rf.err = err
	delete(ls.refills, c.ID)
	close(rf.done)
}

// newLease replaces the customer's lease. Without quota it sets rf.refused and
// returns no lease.
func (l *Limiter) newLease(ctx context.Context, c store.Customer, rf *refill) (*lease, error) {
	// The old lease goes first. Its count is then complete in Redis, so a
	// refusal can tell whether other gateways still hold some quota.
	if err := l.retire(ctx, c.ID); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	opts := l.leases.opts
	// As in reserve: a new month and a missing quota each add a round.
	for range 4 {
		p := *l.period.Load()
		id := rand.Text()
		before := l.clk.Now()
		r, err := l.scripts.acquire(ctx, c.ID, p, id, c.Plan.PerMonth, opts)
		if err != nil {
			l.noteDown(err)
			return nil, fmt.Errorf("%w: %w", ErrUnavailable, err)
		}
		l.noteUp()
		if r.reclaimed > 0 {
			// The gateway that lost the lease may have recorded requests in
			// Postgres that it never reported here.
			l.noteBehind(c.ID, p)
			l.leaseEvent("reclaimed", r.reclaimed)
		}
		untilMonthEnds := time.Unix(p.end, 0).Sub(r.now)
		switch r.status {
		case statusOK:
			l.leaseEvent("granted", 1)
			now := l.clk.Now()
			return &lease{
				id: id, customer: c.ID, period: p, granted: r.granted, taken: r.taken,
				// Counted from before the call, so a slow network only makes it earlier.
				deadline: before.Add(opts.LeaseTime - opts.Margin),
				monthEnd: now.Add(untilMonthEnds),
				lastUsed: now,
			}, nil
		case statusQuota:
			rf.refused = &Reservation{Decision: QuotaExceeded, RetryAfter: untilMonthEnds}
			if r.leased > 0 {
				// Some of it may come back when those leases end.
				rf.refused.RetryAfter = min(untilMonthEnds, opts.LeaseTime)
			}
			return nil, nil
		case statusPeriod:
			current := PeriodAt(r.now)
			l.period.Store(&current)
		case statusMissing:
			if err := l.rebuild(ctx, c.ID, p); err != nil {
				return nil, err
			}
		default:
			return nil, fmt.Errorf("%w: unknown status %q", ErrUnavailable, r.status)
		}
	}
	return nil, fmt.Errorf("%w: quota state kept changing", ErrUnavailable)
}

func (l *Limiter) leaseEvent(event string, n int64) {
	if l.onLease != nil {
		l.onLease(event, n)
	}
}

// retire stops using the customer's lease and releases it, unless some of its
// requests are still to be sent. The next round of reports then deals with it.
func (l *Limiter) retire(ctx context.Context, customerID string) error {
	ls := l.leases
	ls.mu.Lock()
	le := ls.current[customerID]
	if le == nil {
		ls.mu.Unlock()
		return nil
	}
	ls.finishLocked(le)
	if le.busy || le.unsent() > 0 {
		ls.mu.Unlock()
		return nil
	}
	le.busy = true
	ls.mu.Unlock()
	return l.release(ctx, le, le.sent) // sent cannot change any more
}

// finishLocked takes le out of use.
func (ls *leases) finishLocked(le *lease) {
	delete(ls.current, le.customer)
	ls.finishing[le] = struct{}{}
}

// release sends a finishing lease's final count and gives back the rest. After an
// error the lease stays in finishing, to be tried again: counts are cumulative,
// so it does not matter whether the first try worked. The caller has set busy.
func (l *Limiter) release(ctx context.Context, le *lease, total int64) error {
	_, held, err := l.scripts.releaseLease(ctx, le.customer, le.period, le.id, total, l.leases.opts)
	ls := l.leases
	ls.mu.Lock()
	defer ls.mu.Unlock()
	le.busy = false
	if err != nil {
		l.noteDown(err)
		return err
	}
	l.noteUp()
	if !held {
		l.dropLocked(le)
		return nil
	}
	delete(ls.finishing, le)
	return nil
}

// dropLocked forgets a lease that Redis no longer accepts. What was sent under it
// since the last report is only in the usage record, so Redis has to catch up.
func (l *Limiter) dropLocked(le *lease) {
	ls := l.leases
	le.gone = true
	delete(ls.finishing, le)
	if ls.current[le.customer] == le {
		delete(ls.current, le.customer)
	}
	l.noteBehind(le.customer, le.period)
	l.leaseEvent("rejected", 1)
	l.log.Warn("lease lost", "customer_id", le.customer, "period", le.period.Name, "granted", le.granted, "sent", le.sent)
}
