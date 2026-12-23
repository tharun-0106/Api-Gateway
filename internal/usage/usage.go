// Package usage counts the requests each customer used on this gateway and
// writes the totals to Postgres, the billing record.
package usage

import (
	"context"
	"crypto/rand"
	"errors"
	"log/slog"
	"sync"
	"time"

	"api-gateway/internal/clock"
	"api-gateway/internal/store"
)

const (
	// maxBatch is the most totals sent in one statement.
	maxBatch = 1000
	// retryDelay is the wait between tries of the last write before stopping.
	retryDelay = 500 * time.Millisecond
	// dropAfter is how long a finished month's total is kept after its last
	// request. A request is counted seconds after it was reserved, so a total
	// this old cannot grow any more.
	dropAfter = time.Hour
)

// Write stores a source's cumulative totals: all of them or none.
type Write func(ctx context.Context, source string, totals []store.UsageTotal) error

type key struct{ customer, period string }

type counter struct {
	total   int64     // requests since this gateway started; never goes down
	written int64     // the highest total known to be in Postgres
	last    time.Time // when it last grew
}

// Recorder holds one cumulative total per customer and month. Postgres gets the
// totals, never increments, so a write whose answer was lost can be repeated.
type Recorder struct {
	source string
	write  Write
	clk    clock.Clock
	log    *slog.Logger

	mu       sync.Mutex
	counters map[key]*counter
	newest   string // the latest period counted
}

// New returns a recorder with a new random source ID. A restarted gateway
// counts from zero again, so it must not reuse the ID of its earlier totals.
func New(write Write, clk clock.Clock, log *slog.Logger) *Recorder {
	return &Recorder{source: rand.Text(), write: write, clk: clk, log: log, counters: map[key]*counter{}}
}

// Source identifies this gateway's rows in the usage record.
func (r *Recorder) Source() string { return r.source }

// Add counts one request. It never waits for Postgres.
func (r *Recorder) Add(customerID, period string) {
	now := r.clk.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	k := key{customerID, period}
	c := r.counters[k]
	if c == nil {
		c = &counter{}
		r.counters[k] = c
	}
	c.total++
	c.last = now
	r.newest = max(r.newest, period)
}

// Unwritten returns how many counted requests are not known to be in Postgres.
// They would be lost if the gateway crashed now.
func (r *Recorder) Unwritten() int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	var n int64
	for _, c := range r.counters {
		n += c.total - c.written
	}
	return n
}

// Run writes changed totals once per interval until ctx ends.
func (r *Recorder) Run(ctx context.Context, interval time.Duration) {
	t := r.clk.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C():
			if err := r.Flush(ctx); err != nil && ctx.Err() == nil {
				r.log.Error("cannot write usage; will retry", "err", err, "unwritten", r.Unwritten())
			}
			r.dropFinished()
		}
	}
}

// Flush writes every total that changed since it was last written.
func (r *Recorder) Flush(ctx context.Context) error {
	r.mu.Lock()
	var totals []store.UsageTotal
	for k, c := range r.counters {
		if c.total > c.written {
			totals = append(totals, store.UsageTotal{CustomerID: k.customer, Period: k.period, Used: c.total})
		}
	}
	r.mu.Unlock()

	var errs []error
	for len(totals) > 0 {
		n := min(len(totals), maxBatch)
		errs = append(errs, r.send(ctx, totals[:n]))
		totals = totals[n:]
	}
	return errors.Join(errs...)
}

// FlushCustomer writes one customer's total for a period now, if it changed.
func (r *Recorder) FlushCustomer(ctx context.Context, customerID, period string) error {
	r.mu.Lock()
	var total int64
	c := r.counters[key{customerID, period}]
	changed := c != nil && c.total > c.written
	if changed {
		total = c.total
	}
	r.mu.Unlock()
	if !changed {
		return nil
	}
	return r.send(ctx, []store.UsageTotal{{CustomerID: customerID, Period: period, Used: total}})
}

// send writes totals without holding the lock, so counting goes on meanwhile.
// Two sends may overlap or finish out of order: Postgres keeps the larger total.
func (r *Recorder) send(ctx context.Context, totals []store.UsageTotal) error {
	if err := r.write(ctx, r.source, totals); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, t := range totals {
		if c := r.counters[key{t.CustomerID, t.Period}]; c != nil {
			c.written = max(c.written, t.Used)
		}
	}
	return nil
}

// Drain writes what is left before the gateway stops, trying again until it
// succeeds or ctx ends. Call it once no request can be counted any more.
func (r *Recorder) Drain(ctx context.Context) error {
	for {
		err := r.Flush(ctx)
		if err == nil {
			return nil
		}
		t := r.clk.NewTimer(retryDelay)
		select {
		case <-ctx.Done():
			t.Stop()
			return err
		case <-t.C():
		}
	}
}

// dropFinished forgets totals of past months, so memory does not grow for ever.
// Dropping one that could still grow would restart it from zero, and the
// requests counted after that would be lost under the larger stored total.
func (r *Recorder) dropFinished() {
	now := r.clk.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	for k, c := range r.counters {
		if k.period < r.newest && c.written == c.total && now.Sub(c.last) >= dropAfter {
			delete(r.counters, k)
		}
	}
}
