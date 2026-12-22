// Package health checks each backend's /healthz on a schedule and marks it
// healthy or unhealthy in the pool.
package health

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"api-gateway/internal/balancer"
	"api-gateway/internal/clock"
)

// Options are the checker's settings.
type Options struct {
	Interval  time.Duration // time between rounds of checks
	Timeout   time.Duration // per check; a slow answer counts as a failure
	Failures  int           // failures in a row that remove a healthy backend
	Successes int           // successes in a row that restore an unhealthy one
}

// Checker runs health checks. Start it with Run, or call CheckAll directly.
type Checker struct {
	pool   *balancer.Pool
	clock  clock.Clock
	opts   Options
	log    *slog.Logger
	client *http.Client

	mu    sync.Mutex // guards state; held only while applying results
	state map[*balancer.Backend]*record

	rounds atomic.Int64 // completed rounds
}

// record is the run of results for one backend.
type record struct {
	checked   bool // false until the first check, which is treated specially
	failures  int
	successes int
}

// New returns a checker for every backend in pool.
func New(pool *balancer.Pool, clk clock.Clock, opts Options, log *slog.Logger) *Checker {
	c := &Checker{
		pool:  pool,
		clock: clk,
		opts:  opts,
		log:   log,
		// A new connection per check, so a check proves the backend still accepts
		// connections, not just that an old idle one is open.
		client: &http.Client{Transport: &http.Transport{
			DisableKeepAlives: true,
			DialContext:       (&net.Dialer{Timeout: opts.Timeout}).DialContext,
		}},
		state: map[*balancer.Backend]*record{},
	}
	for _, b := range pool.Backends() {
		c.state[b] = &record{}
	}
	return c
}

// Run checks every backend at once, then once per interval until ctx ends.
func (c *Checker) Run(ctx context.Context) {
	c.CheckAll(ctx)
	t := c.clock.NewTicker(c.opts.Interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C():
			c.CheckAll(ctx)
		}
	}
}

// CheckAll checks every backend in parallel, waits for all of them, and
// updates the pool.
func (c *Checker) CheckAll(ctx context.Context) {
	backends := c.pool.Backends()
	results := make([]bool, len(backends))
	var wg sync.WaitGroup
	for i, b := range backends {
		wg.Go(func() { results[i] = c.check(ctx, b) })
	}
	wg.Wait()

	if ctx.Err() != nil {
		// Shutting down: a cancelled check says nothing about the backend.
		return
	}
	c.mu.Lock()
	for i, b := range backends {
		c.apply(b, results[i])
	}
	c.mu.Unlock()
	c.rounds.Add(1)
}

// Rounds returns how many rounds of checks have completed. Callers use it to
// wait for a round after moving a fake clock.
func (c *Checker) Rounds() int64 { return c.rounds.Load() }

// apply updates one backend's record with a result. Caller holds c.mu.
func (c *Checker) apply(b *balancer.Backend, ok bool) {
	r := c.state[b]
	first := !r.checked
	r.checked = true
	if ok {
		r.successes++
		r.failures = 0
	} else {
		r.failures++
		r.successes = 0
	}

	healthy := c.pool.Healthy(b)
	switch {
	case !healthy && ok && (first || r.successes >= c.opts.Successes):
		// At startup one success is enough, so a gateway is ready at once
		// instead of waiting Successes intervals.
		c.pool.SetHealthy(b, true)
		c.log.Info("backend healthy", "backend", b.Name(), "first_check", first)
	case healthy && !ok && r.failures >= c.opts.Failures:
		c.pool.SetHealthy(b, false)
		c.log.Warn("backend unhealthy", "backend", b.Name(), "failures", r.failures)
	}
}

// check reports whether b answered /healthz with 200 within the timeout.
func (c *Checker) check(ctx context.Context, b *balancer.Backend) bool {
	ctx, cancel := context.WithTimeout(ctx, c.opts.Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, b.URL.JoinPath("/healthz").String(), nil)
	if err != nil {
		return false
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return false
	}
	defer func() { _ = resp.Body.Close() }()
	// Drain a little so the server sees a complete exchange; the body is not used.
	_, _ = io.CopyN(io.Discard, resp.Body, 1024)
	return resp.StatusCode == http.StatusOK
}
