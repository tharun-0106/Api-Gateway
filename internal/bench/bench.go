// Package bench measures how fast the gateways are in each quota mode.
package bench

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"api-gateway/internal/demobackend"
	"api-gateway/internal/load"
	"api-gateway/internal/quota"
	"api-gateway/internal/stack"
)

const (
	clients = 96 // busy ones, for all gateways together
	// customers is how many share the traffic, unless a setup has manyCustomers.
	customers     = 30
	manyCustomers = 1000
	// manyWarmUp is the warm-up for so many. The first request of each customer costs
	// extra Redis calls, and with little traffic it takes a while until all have come.
	manyWarmUp = 15 * time.Second
	// plenty is a monthly limit that no benchmark reaches.
	plenty = 1_000_000_000
	// billedWithin is how long the last usage may take to reach Postgres.
	billedWithin = 10 * time.Second
)

// Config is how much to measure.
type Config struct {
	Repeats int
	Rate    float64 // requests per second, for the loads at a fixed rate
	WarmUp  time.Duration
	Measure time.Duration
	// CrashRuns is how many crash runs each batch setting gets; 0 leaves them out.
	CrashRuns int
}

// Kind is a kind of load.
type Kind string

const (
	Busy  Kind = "busy"  // each client sends again as soon as it is answered
	Fixed Kind = "fixed" // requests are sent when they are due
)

// setup is one configuration to measure.
type setup struct {
	name     string
	settings stack.Settings
	loads    []Kind
	many     bool // manyCustomers share the traffic
	// byAddress gives the gateways the backends' IP addresses instead of their names.
	byAddress bool
	change    *stack.Variant // a gateway with changed source, or nil
	direct    bool           // send the load straight to the backends
}

// Tools are the images that the benchmark needs beside those of the stack.
var Tools = []string{"loadgen", "delay"}

// CheckError means that a gateway did something wrong. Such a run is never repeated.
type CheckError struct{ What string }

func (e *CheckError) Error() string { return e.What }

// key names a measurement.
type key struct {
	setup string
	kind  Kind
}

// Measured has the results of every repeat, by what was measured.
type Measured map[key][]load.Result

// runner measures on one stack at a time.
type runner struct {
	root  string
	cfg   Config
	log   func(format string, args ...any)
	stack *stack.Stack
	made  []stack.Customer // customers, made once for each stack

	images map[string]string // of changed gateways, by setup
}

// Run measures every setup. Setups take turns, so that a machine that slows down
// slows all of them. repeated tells what broke off and was measured again.
func Run(ctx context.Context, root string, cfg Config, log func(format string, args ...any)) (m Measured, repeated []string, err error) {
	r := &runner{root: root, cfg: cfg, log: log, images: map[string]string{}}
	defer func() { err = errors.Join(err, r.remove(context.WithoutCancel(ctx))) }()
	m = Measured{}
	for i := range cfg.Repeats {
		order := slices.Clone(setups)
		if i%2 == 1 {
			slices.Reverse(order) // so that none always comes after the same one
		}
		for _, s := range order {
			results, err := r.measure(ctx, s, uint64(i+1))
			if wrong := (*CheckError)(nil); err != nil && !errors.As(err, &wrong) && ctx.Err() == nil {
				log("broke off: %v", err)
				repeated = append(repeated, err.Error())
				// Whatever is still running may disturb the rest.
				if err := r.remove(ctx); err != nil {
					return nil, nil, err
				}
				results, err = r.measure(ctx, s, uint64(i+1))
				if err != nil {
					return nil, nil, err
				}
			} else if err != nil {
				return nil, nil, err
			}
			for j, kind := range s.loads {
				k := key{s.name, kind}
				m[k] = append(m[k], results[j])
			}
		}
	}
	return m, repeated, nil
}

func (r *runner) remove(ctx context.Context) error {
	if r.stack == nil {
		return nil
	}
	s := r.stack
	r.stack = nil
	return s.Remove(ctx)
}

func (r *runner) start(ctx context.Context) error {
	if r.stack != nil {
		return nil
	}
	s, err := stack.Start(ctx, r.root, "bench")
	if err != nil {
		return err
	}
	r.stack = s
	r.made, err = s.CreateCustomers(ctx, slices.Repeat([]int64{plenty}, manyCustomers))
	return err
}

// measure puts every load of a setup on new gateways with an empty Redis.
func (r *runner) measure(ctx context.Context, s setup, seed uint64) ([]load.Result, error) {
	if err := r.start(ctx); err != nil {
		return nil, err
	}
	if err := r.gateways(ctx, s); err != nil {
		return nil, fmt.Errorf("%s: %w", s.name, err)
	}
	var results []load.Result
	for _, kind := range s.loads {
		res, err := r.load(ctx, s, kind, seed)
		if err != nil {
			return nil, fmt.Errorf("%s, %s load: %w", s.name, kind, err)
		}
		r.log("%-28s %-5s  %6.0f/s  p50 %6.2f ms  p99 %6.2f ms  %.3f Redis calls each  gateways on %.2f CPUs, Redis on %.2f  late %.2f ms",
			s.name, kind, perSecond(res), millis(res.P50), millis(res.P99), callsEach(res),
			res.Used.GatewayCPU/res.Seconds, res.Used.RedisCPU/res.Seconds, millis(res.Late99))
		results = append(results, res)
	}
	return results, nil
}

// gateways starts new gateways for a setup and waits until they are ready.
func (r *runner) gateways(ctx context.Context, s setup) error {
	rdb, err := quota.Open("redis://"+r.stack.Redis+"/0", stack.CallTimeout)
	if err != nil {
		return err
	}
	defer func() { _ = rdb.Close() }()
	settings := s.settings
	settings.Procs, settings.DropLogs = 1, true
	if s.change != nil {
		if r.images[s.name] == "" {
			if r.images[s.name], err = s.change.BuildImage(ctx, r.root); err != nil {
				return err
			}
		}
		settings.Image = r.images[s.name]
	}
	if s.byAddress {
		if settings.Backends, err = r.stack.BackendAddresses(ctx); err != nil {
			return err
		}
	}
	if err := r.stack.UseGateways(ctx, settings); err != nil { // stops the old ones
		return err
	}
	if err := rdb.FlushAll(ctx).Err(); err != nil {
		return fmt.Errorf("empty Redis: %w", err)
	}
	var wg sync.WaitGroup
	errs := make([]error, stack.Gateways)
	for i := range stack.Gateways {
		wg.Go(func() {
			if errs[i] = r.stack.Control(ctx, "start", stack.GatewayName(i)); errs[i] == nil {
				errs[i] = r.stack.AwaitReady(ctx, i)
			}
		})
	}
	wg.Wait()
	return errors.Join(errs...)
}

// load runs one load and checks what came of it.
func (r *runner) load(ctx context.Context, s setup, kind Kind, seed uint64) (load.Result, error) {
	for _, b := range r.stack.Backends {
		if err := r.stack.Call(ctx, http.MethodDelete, b+"/received", nil); err != nil {
			return load.Result{}, err
		}
	}
	before, err := r.billed(ctx)
	if err != nil {
		return load.Result{}, err
	}

	opts := options(s, kind, seed, r.cfg, r.made)
	in, err := json.Marshal(opts)
	if err != nil {
		return load.Result{}, fmt.Errorf("load options: %w", err)
	}
	runCtx, cancel := context.WithTimeout(ctx, opts.WarmUp+opts.Measure+time.Minute)
	defer cancel()
	out, err := r.stack.RunTool(runCtx, "loadgen", bytes.NewReader(in))
	if err != nil {
		return load.Result{}, err
	}
	var res load.Result
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		return load.Result{}, fmt.Errorf("read the load's result: %w", err)
	}
	return res, r.check(ctx, s, res, before)
}

// options says what the load generator, which runs inside the stack, has to do.
func options(s setup, kind Kind, seed uint64, cfg Config, made []stack.Customer) load.Options {
	opts := load.Options{
		Seed: seed, WarmUp: cfg.WarmUp, Measure: cfg.Measure,
		Redis: "redis:6379", GatewayRedis: s.settings.RedisHost() + ":6379",
	}
	sharing := customers
	if s.many {
		sharing = manyCustomers
		opts.WarmUp = max(opts.WarmUp, manyWarmUp)
	}
	for _, c := range made[:sharing] {
		opts.Keys = append(opts.Keys, c.Key)
	}
	if s.direct {
		opts.Keys = nil
		for i := range 3 {
			opts.Targets = append(opts.Targets, fmt.Sprintf("http://backend%d:8081", i+1))
		}
	}
	for i := range stack.Gateways {
		if s.direct {
			break
		}
		opts.Targets = append(opts.Targets, "http://"+stack.GatewayName(i)+":8080")
		opts.Metrics = append(opts.Metrics, "http://"+stack.GatewayName(i)+":9090/metrics")
	}
	if kind == Busy {
		opts.Clients = clients
	} else {
		opts.Rate = cfg.Rate
	}
	return opts
}

// check makes sure that the gateways did their job while they were measured: every
// request was answered, reached a backend once, and was billed.
func (r *runner) check(ctx context.Context, s setup, res load.Result, before int64) error {
	if res.Failed > 0 {
		return &CheckError{fmt.Sprintf("%d of %d requests failed, the first with: %s", res.Failed, res.Sent, res.FirstFailure)}
	}
	received := map[string]int{}
	for _, b := range r.stack.Backends {
		var got demobackend.Received
		if err := r.stack.Get(ctx, b+"/received", &got); err != nil {
			return err
		}
		for id, n := range got.Requests {
			received[id] += n
		}
	}
	if err := checkReceived(received, res.Sent); err != nil {
		return err
	}
	if s.direct {
		return nil // no gateway, so no bill
	}
	deadline := time.Now().Add(billedWithin)
	for {
		now, err := r.billed(ctx)
		if err != nil {
			return err
		}
		if now-before == res.Sent {
			return nil
		}
		if now-before > res.Sent || time.Now().After(deadline) {
			return &CheckError{fmt.Sprintf("%d requests were sent and %d billed", res.Sent, now-before)}
		}
		if err := stack.Sleep(ctx, 200*time.Millisecond); err != nil {
			return err
		}
	}
}

func checkReceived(received map[string]int, sent int64) error {
	for id, n := range received {
		if n != 1 {
			return &CheckError{fmt.Sprintf("request %s reached the backends %d times", id, n)}
		}
	}
	if int64(len(received)) != sent {
		return &CheckError{fmt.Sprintf("%d requests were sent and %d reached a backend", sent, len(received))}
	}
	return nil
}

// billed is the usage record's total for all customers.
func (r *runner) billed(ctx context.Context) (int64, error) {
	db, err := r.stack.Connect(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = db.Close(context.WithoutCancel(ctx)) }()
	ctx, cancel := context.WithTimeout(ctx, stack.CallTimeout)
	defer cancel()
	rows, err := db.Query(ctx, "SELECT COALESCE(SUM(used), 0)::bigint FROM usage_counters")
	if err != nil {
		return 0, fmt.Errorf("read the usage record: %w", err)
	}
	total, err := pgx.CollectExactlyOneRow(rows, pgx.RowTo[int64])
	if err != nil {
		return 0, fmt.Errorf("read the usage record: %w", err)
	}
	return total, nil
}
