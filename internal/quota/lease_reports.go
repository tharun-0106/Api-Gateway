package quota

import (
	"context"
	"sync"
	"sync/atomic"
)

// maxReports is how many leases are reported at once. One at a time, a gateway
// with thousands of customers could not renew every lease before its deadline.
const maxReports = 16

// reportLeases tells Redis how many requests were sent under each lease, which
// also renews it, and releases the leases that are finished with.
func (l *Limiter) reportLeases(ctx context.Context) {
	ls := l.leases
	ls.round.Lock()
	defer ls.round.Unlock()

	now := l.clk.Now()
	var work []*lease
	ls.mu.Lock()
	if ls.closed {
		ls.mu.Unlock()
		return
	}
	for _, le := range ls.current {
		idle := le.unsent() == 0 && now.Sub(le.lastUsed) >= ls.opts.IdleRelease
		if idle || le.reserved == le.granted || !now.Before(le.monthEnd) {
			ls.finishLocked(le)
		} else if !le.busy {
			le.busy = true
			work = append(work, le)
		}
	}
	for le := range ls.finishing {
		if !le.busy {
			le.busy = true
			work = append(work, le)
		}
	}
	ls.mu.Unlock()

	l.forEach(ctx, work, l.reportLease)
}

// forEach calls fn for every lease, some at the same time. After an error it
// starts no more: Redis is unreachable, and each call would wait for a timeout.
func (l *Limiter) forEach(ctx context.Context, work []*lease, fn func(context.Context, *lease) error) {
	var failed atomic.Bool
	var next atomic.Int64
	var wg sync.WaitGroup
	for range min(maxReports, len(work)) {
		wg.Go(func() {
			for {
				i := int(next.Add(1)) - 1
				if i >= len(work) {
					return
				}
				if failed.Load() || ctx.Err() != nil {
					l.leases.unmark(work[i])
				} else if fn(ctx, work[i]) != nil {
					failed.Store(true)
				}
			}
		})
	}
	wg.Wait()
}

func (ls *leases) unmark(le *lease) {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	le.busy = false
}

// reportLease reports or releases one lease that the caller has marked busy.
func (l *Limiter) reportLease(ctx context.Context, le *lease) error {
	ls := l.leases
	ls.mu.Lock()
	total := le.sent
	_, finishing := ls.finishing[le]
	done := finishing && le.unsent() == 0
	ls.mu.Unlock()
	if done {
		return l.release(ctx, le, total)
	}

	before := l.clk.Now()
	taken, held, err := l.scripts.report(ctx, le.customer, le.period, le.id, total, ls.opts)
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
	le.taken = taken
	le.deadline = before.Add(ls.opts.LeaseTime - ls.opts.Margin)
	return nil
}

// Close leaves the group of live gateways and gives back all leases, so that other gateways need not wait for them to
// expire. Call it once no more requests arrive. If one was cut off and could
// still be sent, it counts as used.
func (l *Limiter) Close(ctx context.Context) {
	if l.leases == nil {
		return
	}
	ls := l.leases
	ls.mu.Lock()
	ls.closed = true // no refill starts from here on
	var refills []*refill
	for _, rf := range ls.refills {
		refills = append(refills, rf)
	}
	ls.mu.Unlock()
	for _, rf := range refills {
		select {
		case <-rf.done:
		case <-ctx.Done():
		}
	}
	ls.round.Lock() // wait for a running round of reports
	defer ls.round.Unlock()

	var work []*lease
	ls.mu.Lock()
	for _, le := range ls.current {
		ls.finishLocked(le)
	}
	for le := range ls.finishing {
		if !le.busy {
			le.busy = true
			work = append(work, le)
		}
	}
	ls.mu.Unlock()
	l.forEach(ctx, work, func(ctx context.Context, le *lease) error {
		ls.mu.Lock()
		total := le.reserved
		ls.mu.Unlock()
		return l.release(ctx, le, total)
	})
	l.leave(ctx)
	l.mu.Lock()
	for k, b := range l.behind {
		l.behind[k] = behind{period: b.period} // the last chance to compare is now
	}
	l.mu.Unlock()

	ls.mu.Lock()
	defer ls.mu.Unlock()
	if n := len(ls.finishing); n > 0 {
		l.log.Warn("some leases were not released; they will expire", "leases", n)
	}
}
