package health

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"api-gateway/internal/balancer"
	"api-gateway/internal/clock"
)

var opts = Options{Interval: 2 * time.Second, Timeout: time.Second, Failures: 3, Successes: 2}

// fakeBackend answers /healthz with 200 while up is true, 503 otherwise.
type fakeBackend struct {
	srv *httptest.Server
	up  atomic.Bool
}

func newFakeBackend(t *testing.T, up bool) *fakeBackend {
	t.Helper()
	f := &fakeBackend{}
	f.up.Store(up)
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if !f.up.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func setup(t *testing.T, o Options, backends ...*httptest.Server) (*Checker, *balancer.Pool, *clock.Fake) {
	t.Helper()
	var urls []*url.URL
	for _, s := range backends {
		u, err := url.Parse(s.URL)
		if err != nil {
			t.Fatal(err)
		}
		urls = append(urls, u)
	}
	pool := balancer.New(urls)
	clk := clock.NewFake(time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC))
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	return New(pool, clk, o, log), pool, clk
}

func healthy(p *balancer.Pool, i int) bool { return p.Healthy(p.Backends()[i]) }

func TestFirstSuccessMakesHealthy(t *testing.T) {
	b := newFakeBackend(t, true)
	c, pool, _ := setup(t, opts, b.srv)
	if healthy(pool, 0) {
		t.Fatal("healthy before any check")
	}
	c.CheckAll(t.Context())
	if !healthy(pool, 0) {
		t.Fatal("one success at startup did not make the backend healthy")
	}
}

func TestFailuresRemoveAfterThreshold(t *testing.T) {
	b := newFakeBackend(t, true)
	c, pool, _ := setup(t, opts, b.srv)
	c.CheckAll(t.Context())

	b.up.Store(false)
	for i := 1; i <= 2; i++ {
		c.CheckAll(t.Context())
		if !healthy(pool, 0) {
			t.Fatalf("removed after %d failures, want %d", i, opts.Failures)
		}
	}
	c.CheckAll(t.Context())
	if healthy(pool, 0) {
		t.Fatalf("still healthy after %d failures", opts.Failures)
	}
}

func TestFailuresMustBeInARow(t *testing.T) {
	b := newFakeBackend(t, true)
	c, pool, _ := setup(t, opts, b.srv)
	c.CheckAll(t.Context())
	for _, up := range []bool{false, false, true, false, false} {
		b.up.Store(up)
		c.CheckAll(t.Context())
	}
	if !healthy(pool, 0) {
		t.Fatal("removed although no 3 failures came in a row")
	}
}

func TestSuccessesRestoreAfterThreshold(t *testing.T) {
	b := newFakeBackend(t, true)
	c, pool, _ := setup(t, opts, b.srv)
	c.CheckAll(t.Context())
	b.up.Store(false)
	for range opts.Failures {
		c.CheckAll(t.Context())
	}

	b.up.Store(true)
	c.CheckAll(t.Context())
	if healthy(pool, 0) {
		t.Fatal("restored after one success; only the first check ever may do that")
	}
	c.CheckAll(t.Context())
	if !healthy(pool, 0) {
		t.Fatalf("not restored after %d successes", opts.Successes)
	}
}

func TestDownAtStartupNeedsTwoSuccesses(t *testing.T) {
	b := newFakeBackend(t, false)
	c, pool, _ := setup(t, opts, b.srv)
	c.CheckAll(t.Context()) // the first check fails
	b.up.Store(true)
	c.CheckAll(t.Context())
	if healthy(pool, 0) {
		t.Fatal("one success after a failed first check restored the backend")
	}
	c.CheckAll(t.Context())
	if !healthy(pool, 0) {
		t.Fatal("two successes did not restore the backend")
	}
}

func TestSlowAnswerCountsAsFailure(t *testing.T) {
	release := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer slow.Close()
	defer close(release)

	o := opts
	o.Timeout = 50 * time.Millisecond // a real network timeout; kept short
	c, pool, _ := setup(t, o, slow)
	c.CheckAll(t.Context())
	if healthy(pool, 0) {
		t.Fatal("a backend that never answered was marked healthy")
	}
}

func TestStoppedBackendCountsAsFailure(t *testing.T) {
	b := newFakeBackend(t, true)
	c, pool, _ := setup(t, opts, b.srv)
	c.CheckAll(t.Context())
	b.srv.Close() // nothing listens on the port any more
	for range opts.Failures {
		c.CheckAll(t.Context())
	}
	if healthy(pool, 0) {
		t.Fatal("a stopped backend stayed healthy")
	}
}

func TestEachBackendIsJudgedAlone(t *testing.T) {
	up := newFakeBackend(t, true)
	down := newFakeBackend(t, false)
	c, pool, _ := setup(t, opts, up.srv, down.srv)
	c.CheckAll(t.Context())
	if !healthy(pool, 0) || healthy(pool, 1) {
		t.Fatalf("health = %v, want only the first backend healthy", pool.Snapshot())
	}
}

func TestCancelledRoundChangesNothing(t *testing.T) {
	b := newFakeBackend(t, true)
	c, pool, _ := setup(t, opts, b.srv)
	c.CheckAll(t.Context())
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for range opts.Failures {
		c.CheckAll(ctx) // every check fails only because ctx is cancelled
	}
	if !healthy(pool, 0) {
		t.Fatal("checks cancelled by shutdown removed a healthy backend")
	}
}

// waitRounds waits until the checker has finished n rounds. It polls a counter
// that the checker goroutine updates; time itself is moved only by the fake clock.
func waitRounds(t *testing.T, c *Checker, n int64) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for c.rounds.Load() < n {
		if time.Now().After(deadline) {
			t.Fatalf("checker finished %d rounds, want %d", c.rounds.Load(), n)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestRunChecksOnTheInterval(t *testing.T) {
	b := newFakeBackend(t, true)
	c, pool, clk := setup(t, opts, b.srv)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		c.Run(ctx)
		close(done)
	}()

	waitRounds(t, c, 1) // the round at startup
	if !healthy(pool, 0) {
		t.Fatal("not healthy after the startup round")
	}
	for clk.Waiters() == 0 { // wait for the ticker to exist before advancing
		time.Sleep(time.Millisecond)
	}

	b.up.Store(false)
	clk.Advance(opts.Interval - time.Millisecond)
	if got := c.rounds.Load(); got != 1 {
		t.Fatalf("a round ran before the interval: rounds = %d", got)
	}
	for i := range int64(opts.Failures) {
		clk.Advance(opts.Interval)
		waitRounds(t, c, 2+i)
	}
	if healthy(pool, 0) {
		t.Fatal("still healthy after 3 failed rounds")
	}

	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
}
