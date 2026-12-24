// Package load sends requests to the gateways and measures how fast they are
// answered. It runs in a container beside them, so that nothing else is measured.
package load

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"net"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"api-gateway/internal/auth"
	"api-gateway/internal/clock"
	"api-gateway/internal/demobackend"
)

// requestTimeout is longer than any answer should take. A request that reaches it
// counts as failed.
const requestTimeout = 10 * time.Second

// Options says what to send. They are passed to the container as JSON.
type Options struct {
	Targets []string // base URLs, which get equal shares
	Keys    []string // API keys, used at random; none if empty
	Seed    uint64

	// Either Rate requests per second, sent when they are due whether or not earlier
	// ones were answered. Or, if Rate is 0, Clients that each send their next request
	// once the last one is answered.
	Rate    float64
	Clients int

	WarmUp  time.Duration // sent, but not measured
	Measure time.Duration

	Redis        string   // host:port, to count its calls; not read if empty
	GatewayRedis string   // host:port as the gateways use it, to time a round trip
	Metrics      []string // the gateways' metrics URLs, to read their CPU time
}

// Result is what was measured. Everything but Sent, Failed and FirstFailure is
// about the measured time only.
type Result struct {
	Sent         int64 // warm-up included
	Failed       int64 // no answer, or one other than 200
	FirstFailure string

	Seconds   float64 // how long was measured
	Completed int64   // requests answered in that time
	P50, P99  time.Duration
	// Late99 is how late the generator itself was with requests that were due, at the
	// 99th percentile. It is part of P50 and P99. 0 without a rate.
	Late99 time.Duration

	Used      Counters      // by the gateways and Redis
	RoundTrip time.Duration // median, to Redis as the gateways reach it
	CPUModel  string
}

// sample is one answered request.
type sample struct {
	done    time.Duration // since the start
	latency time.Duration
	late    time.Duration
}

// sender sends request n and waits for the answer.
type sender func(ctx context.Context, n int64) error

// generator runs one load. Only send touches the network.
type generator struct {
	opts Options
	clk  clock.Clock
	send sender

	next    atomic.Int64
	mu      sync.Mutex
	samples []sample
	failed  int64
	first   error
}

// Run sends the load and measures it.
func Run(ctx context.Context, opts Options) (Result, error) {
	if len(opts.Targets) == 0 || opts.Measure <= 0 || opts.Rate <= 0 && opts.Clients <= 0 {
		return Result{}, errors.New("a load needs targets, a time to measure, and a rate or clients")
	}
	client := &http.Client{
		Timeout: requestTimeout,
		Transport: &http.Transport{
			DialContext:         (&net.Dialer{Timeout: requestTimeout}).DialContext,
			MaxIdleConnsPerHost: 4096, // no new connections because of a burst
		},
	}
	defer client.CloseIdleConnections()
	c, err := newCounterReader(opts)
	if err != nil {
		return Result{}, err
	}
	defer c.close()

	var trip time.Duration
	if opts.GatewayRedis != "" {
		if trip, err = roundTrip(ctx, opts.GatewayRedis); err != nil {
			return Result{}, err
		}
	}
	g := &generator{opts: opts, clk: clock.Real{}, send: httpSender(client, opts)}
	r, err := g.run(ctx, c.read)
	r.RoundTrip, r.CPUModel = trip, cpuModel()
	return r, err
}

// run sends the load, and reads the counters when the measured time begins and ends.
func (g *generator) run(ctx context.Context, read func(context.Context) (Counters, error)) (Result, error) {
	began := g.clk.Now()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	var wg sync.WaitGroup
	if g.opts.Rate > 0 {
		wg.Go(func() { g.atRate(ctx, began) })
	} else {
		g.busy(ctx, &wg, began)
	}

	from, before, err := g.readAt(ctx, began, g.opts.WarmUp, read)
	to, after := from, before
	if err == nil {
		to, after, err = g.readAt(ctx, began, g.opts.WarmUp+g.opts.Measure, read)
	}
	if err != nil {
		cancel()
		wg.Wait()
		return Result{}, err
	}
	wg.Wait()
	return g.result(from, to, after.minus(before)), nil
}

func (g *generator) readAt(ctx context.Context, began time.Time, at time.Duration, read func(context.Context) (Counters, error)) (time.Duration, Counters, error) {
	if err := wait(ctx, g.clk, at-g.clk.Since(began)); err != nil {
		return 0, Counters{}, err
	}
	now := g.clk.Since(began)
	c, err := read(ctx)
	return now, c, err
}

// busy starts the clients, which stop when the measured time is over.
func (g *generator) busy(ctx context.Context, wg *sync.WaitGroup, began time.Time) {
	for range g.opts.Clients {
		wg.Go(func() {
			for ctx.Err() == nil {
				start := g.clk.Since(began)
				if start >= g.opts.WarmUp+g.opts.Measure {
					return
				}
				g.one(ctx, began, start, 0)
			}
		})
	}
}

// atRate sends each request when it is due. Every request has a goroutine of its own,
// so slow answers do not hold up later requests.
func (g *generator) atRate(ctx context.Context, began time.Time) {
	var wg sync.WaitGroup
	defer wg.Wait()
	for _, due := range arrivals(g.opts.Seed, g.opts.Rate, g.opts.WarmUp+g.opts.Measure) {
		if wait(ctx, g.clk, due-g.clk.Since(began)) != nil {
			return
		}
		wg.Go(func() { g.one(ctx, began, due, g.clk.Since(began)-due) })
	}
}

// one sends one request. Its latency counts from start, which is when it was due: if
// the gateways stall, the requests that pile up show it.
func (g *generator) one(ctx context.Context, began time.Time, start, late time.Duration) {
	err := g.send(ctx, g.next.Add(1)-1)
	done := g.clk.Since(began)
	g.mu.Lock()
	defer g.mu.Unlock()
	if err != nil {
		g.failed++
		if g.first == nil {
			g.first = err
		}
		return
	}
	g.samples = append(g.samples, sample{done, done - start, late})
}

func (g *generator) result(from, to time.Duration, used Counters) Result {
	r := Result{Sent: g.next.Load(), Failed: g.failed, Seconds: (to - from).Seconds(), Used: used}
	if g.first != nil {
		r.FirstFailure = g.first.Error()
	}
	var latency, late []time.Duration
	for _, s := range g.samples {
		if s.done < from || s.done >= to {
			continue
		}
		latency = append(latency, s.latency)
		late = append(late, s.late)
	}
	r.Completed = int64(len(latency))
	r.P50, r.P99, r.Late99 = percentile(latency, 50), percentile(latency, 99), percentile(late, 99)
	return r
}

// arrivals returns when requests are due: at random, as from many independent
// clients, but the same times for the same seed.
func arrivals(seed uint64, rate float64, length time.Duration) []time.Duration {
	r := rand.New(rand.NewPCG(seed, 0)) //nolint:gosec // it has to be repeatable, not secret
	var due []time.Duration
	at := 0.0
	for {
		at += r.ExpFloat64() / rate
		if at >= length.Seconds() {
			return due
		}
		due = append(due, time.Duration(at*float64(time.Second)))
	}
}

// percentile returns the smallest value that at least p percent of the values do not
// exceed. It sorts them.
func percentile(values []time.Duration, p float64) time.Duration {
	if len(values) == 0 {
		return 0
	}
	slices.Sort(values)
	n := int(math.Ceil(p / 100 * float64(len(values))))
	return values[max(n, 1)-1]
}

func httpSender(client *http.Client, opts Options) sender {
	return func(ctx context.Context, n int64) error {
		// A POST, because Go's client sends a GET again by itself if a kept-alive
		// connection breaks, and the backends would see it twice.
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, opts.Targets[n%int64(len(opts.Targets))], nil)
		if err != nil {
			return fmt.Errorf("request: %w", err)
		}
		req.Header.Set(demobackend.RequestIDHeader, strconv.FormatInt(n, 10))
		if len(opts.Keys) > 0 {
			// Different for each request, and the same for a given n.
			r := rand.New(rand.NewPCG(opts.Seed, uint64(n))) //nolint:gosec // as above
			req.Header.Set(auth.Header, opts.Keys[r.IntN(len(opts.Keys))])
		}
		resp, err := client.Do(req)
		if err != nil {
			return fmt.Errorf("send: %w", err)
		}
		defer func() { _ = resp.Body.Close() }()
		if _, err := io.Copy(io.Discard, resp.Body); err != nil {
			return fmt.Errorf("read the answer: %w", err)
		}
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("status %d", resp.StatusCode)
		}
		return nil
	}
}

func wait(ctx context.Context, clk clock.Clock, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := clk.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C():
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
