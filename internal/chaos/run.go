package chaos

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/redis/go-redis/v9"

	"api-gateway/internal/apikey"
	"api-gateway/internal/demobackend"
	"api-gateway/internal/quota"
	"api-gateway/internal/store"
)

const (
	callTimeout = 5 * time.Second
	// cleanTail is how long traffic goes on after the last fault of a clean run.
	cleanTail = 3 * time.Second
	// plenty is a limit that no run reaches.
	plenty = 10_000_000
)

// How the traffic is divided between the customers, in percent. The first and the
// last never run out of quota. The last one sends so little that a lease lasts for
// much longer than it is valid.
var shares = []int{38, 20, 20, 20, 2}

// limited is how many customers can run out of quota.
var limited = len(shares) - 2

// Result is one run and what came of it.
type Result struct {
	Mode   string
	Kind   Kind
	Seed   uint64
	Faults []Fault
	Judged
	ClockGain time.Duration // see clockGain
}

// Failed tells whether any check did.
func (r *Result) Failed() bool { return len(r.Violations.Count) > 0 }

// run is the state of a run in progress.
type run struct {
	stack *Stack
	began time.Time

	mu       sync.Mutex
	sessions []Session
	seen     map[string]bool // session IDs
	events   []Event
}

func (r *run) since() time.Duration { return time.Since(r.began) }

// Run does one run. The gateways must be stopped, and are again afterwards.
func (s *Stack) Run(ctx context.Context, kind Kind, seed uint64) (*Result, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	res := &Result{Mode: s.mode, Kind: kind, Seed: seed, Faults: Schedule(kind, seed)}
	r := &run{stack: s, began: time.Now(), seen: map[string]bool{}}

	rdb, err := quota.Open("redis://"+s.redis+"/0", callTimeout)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rdb.Close() }()
	if err := rdb.FlushAll(ctx).Err(); err != nil {
		return nil, fmt.Errorf("empty Redis: %w", err)
	}
	for _, b := range s.backends {
		if err := s.call(ctx, "DELETE", b+"/received", nil); err != nil {
			return nil, err
		}
	}
	loadTime := res.Faults[len(res.Faults)-1].At
	if kind == Clean {
		for _, f := range res.Faults {
			loadTime = max(loadTime, f.At+f.For+cleanTail)
		}
	}
	customers, keys, err := s.createCustomers(ctx, seed, loadTime)
	if err != nil {
		return nil, err
	}

	mon := &monitor{addr: s.redis, rdb: rdb, since: r.since}
	monCtx, stopMonitor := context.WithCancel(ctx)
	defer stopMonitor()
	ready, monitorDone := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(monitorDone)
		mon.run(monCtx, ready)
	}()
	select {
	case <-ready:
	case <-time.After(startTimeout):
		return nil, errors.New("cannot watch Redis")
	}

	if err := r.startAll(ctx); err != nil {
		return nil, err
	}
	loadBegan := r.since()
	loadCtx, stopLoad := context.WithCancel(ctx)
	defer stopLoad()
	l := &load{urls: s.clients[:], keys: keys, shares: shares, seed: seed, since: r.since}
	requests := make(chan []Request, 1)
	go func() { requests <- l.run(loadCtx) }()

	faultErr := r.breakThings(ctx, loadBegan, res.Faults)
	if err := sleep(ctx, loadBegan+loadTime-r.since()); err != nil {
		return nil, err
	}
	stopLoad()
	o := Observed{Mode: s.mode, Customers: customers, LoadEnded: r.since()}
	o.Requests = <-requests
	if err := errors.Join(faultErr, r.stopAll(ctx)); err != nil {
		return nil, err
	}

	if o.LeftOver, err = r.leftOver(ctx, rdb, customers); err != nil {
		return nil, err
	}
	stopMonitor()
	<-monitorDone
	streams, clock := mon.result()
	for _, st := range streams {
		replayed, err := Replay(*st)
		if err != nil {
			return nil, err
		}
		o.Redis = append(o.Redis, replayed)
	}
	restarts := 0
	for _, f := range res.Faults {
		if f.Target == Redis && f.Action == Kill {
			restarts++
		}
	}
	if len(o.Redis) != restarts+1 {
		return nil, fmt.Errorf("watched Redis %d times, but it started %d times", len(o.Redis), restarts+1)
	}
	if o.Delivered, err = s.delivered(ctx); err != nil {
		return nil, err
	}
	if o.Recorded, err = s.recorded(ctx, customers); err != nil {
		return nil, err
	}
	o.Sessions, o.Events = r.sessions, r.events
	res.ClockGain = clockGain(clock)
	res.Judged, err = judge(o)
	return res, err
}

// createCustomers makes a customer for each of the shares. Those in the middle run
// out of quota after part of the traffic they will send.
func (s *Stack) createCustomers(ctx context.Context, seed uint64, loadTime time.Duration) ([]Customer, []string, error) {
	db, err := s.connect(ctx)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = db.Close(context.WithoutCancel(ctx)) }()
	st, err := store.Open(s.database, callTimeout)
	if err != nil {
		return nil, nil, err
	}
	defer st.Close()

	total := 0
	for _, n := range shares {
		total += n
	}
	var customers []Customer
	var keys []string
	for i, share := range shares {
		limit := int64(plenty)
		if i > 0 && i < len(shares)-1 {
			demand := loadTime.Seconds() * perGateway * Gateways * float64(share) / float64(total)
			// Early, in the middle and late, and a little different for every seed.
			limit = int64(demand * (0.15*float64(i) + float64(seed%10)*0.01))
		}
		plan := fmt.Sprintf("chaos-%d", limit)
		// The per-minute limit is far away: these runs are about the monthly quota.
		if _, err := db.Exec(ctx, `INSERT INTO plans (id, per_minute, per_month) VALUES ($1, 1000000, $2)
			ON CONFLICT DO NOTHING`, plan, limit); err != nil {
			return nil, nil, fmt.Errorf("create plan: %w", err)
		}
		c, err := st.CreateCustomer(ctx, fmt.Sprintf("chaos %d", i+1), plan)
		if err != nil {
			return nil, nil, err
		}
		key, hash := apikey.Generate()
		if _, err := st.CreateKey(ctx, c.ID, hash); err != nil {
			return nil, nil, err
		}
		customers = append(customers, Customer{ID: c.ID, Limit: limit})
		keys = append(keys, key)
	}
	return customers, keys, nil
}

func (s *Stack) connect(ctx context.Context) (*pgx.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	db, err := pgx.Connect(ctx, s.database)
	if err != nil {
		return nil, fmt.Errorf("connect to Postgres: %w", err)
	}
	return db, nil
}

// start starts gateway i and waits until it is ready.
func (r *run) start(ctx context.Context, i int) error {
	at := r.since()
	if err := r.stack.control(ctx, "start", GatewayName(i)); err != nil {
		return err
	}
	return r.await(ctx, i, at)
}

func (r *run) await(ctx context.Context, i int, started time.Duration) error {
	r.mu.Lock()
	seen := map[string]bool{}
	for id := range r.seen {
		seen[id] = true
	}
	r.mu.Unlock()
	id, err := r.stack.awaitSession(ctx, i, seen)
	if err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seen[id] = true
	r.sessions = append(r.sessions, Session{Gateway: i, Source: id, Started: started})
	return nil
}

// each calls fn for every gateway at the same time.
func each(fn func(i int) error) error {
	errs := make([]error, Gateways)
	var wg sync.WaitGroup
	for i := range Gateways {
		wg.Go(func() { errs[i] = fn(i) })
	}
	wg.Wait()
	return errors.Join(errs...)
}

func (r *run) startAll(ctx context.Context) error {
	return each(func(i int) error { return r.start(ctx, i) })
}

// ended notes that gateway i's session is over.
func (r *run) ended(i int, killed bool, when Span) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for n := range slices.Backward(r.sessions) {
		if s := &r.sessions[n]; s.Gateway == i {
			s.Killed, s.Ended = killed, when
			return
		}
	}
}

func (r *run) running(i int) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, s := range slices.Backward(r.sessions) {
		if s.Gateway == i {
			return s.Ended == Span{}
		}
	}
	return false
}

// stopAll stops the gateways that still run, properly.
func (r *run) stopAll(ctx context.Context) error {
	return each(func(i int) error {
		if !r.running(i) {
			return nil
		}
		from := r.since()
		err := r.stack.control(ctx, "stop", GatewayName(i))
		r.ended(i, false, Span{from, r.since()})
		return err
	})
}

// breakThings carries out the faults, each at its time after begin.
func (r *run) breakThings(ctx context.Context, begin time.Duration, faults []Fault) error {
	busy := map[string]*sync.Mutex{}
	for _, f := range faults {
		busy[f.Target] = &sync.Mutex{}
	}
	errs := make([]error, len(faults))
	var wg sync.WaitGroup
	for i, f := range faults {
		wg.Go(func() {
			if errs[i] = sleep(ctx, begin+f.At-r.since()); errs[i] != nil {
				return
			}
			// If the one before took longer than planned, wait for it.
			busy[f.Target].Lock()
			defer busy[f.Target].Unlock()
			errs[i] = r.apply(ctx, f)
		})
	}
	wg.Wait()
	return errors.Join(errs...)
}

func (r *run) apply(ctx context.Context, f Fault) error {
	timed := func(command string) (Span, error) {
		from := r.since()
		err := r.stack.control(ctx, command, f.Target)
		return Span{from, r.since()}, err
	}
	gateway := -1
	for i := range Gateways {
		if f.Target == GatewayName(i) {
			gateway = i
		}
	}

	e := Event{Fault: f}
	var err error
	if e.Applied, err = timed(string(f.Action)); err != nil {
		return err
	}
	if gateway >= 0 && f.Action != Pause {
		r.ended(gateway, f.Action == Kill, e.Applied)
	}
	if f.For > 0 {
		if err := sleep(ctx, f.For); err != nil {
			return err
		}
		undo := "start"
		if f.Action == Pause {
			undo = "unpause"
		}
		if e.Undone, err = timed(undo); err != nil {
			return err
		}
		if gateway >= 0 && f.Action != Pause {
			if err := r.await(ctx, gateway, e.Undone.From); err != nil {
				return err
			}
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, e)
	slices.SortFunc(r.events, func(a, b Event) int { return int(a.Applied.From - b.Applied.From) })
	return nil
}

// leftOver waits until every lease in Redis has expired, reclaims them, and
// returns how many are still there.
func (r *run) leftOver(ctx context.Context, rdb *redis.Client, customers []Customer) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, 4*leaseTime)
	defer cancel()
	leases, err := rdb.Keys(ctx, "lease:*").Result()
	if err != nil {
		return 0, fmt.Errorf("list leases: %w", err)
	}
	var last int64 // when the last of them expires, on Redis's clock
	for _, key := range leases {
		at, err := rdb.HGet(ctx, key, "expires_at").Int64()
		if err != nil {
			return 0, fmt.Errorf("read a lease: %w", err)
		}
		last = max(last, at)
	}
	var now time.Time
	for {
		if now, err = rdb.Time(ctx).Result(); err != nil {
			return 0, fmt.Errorf("read Redis's clock: %w", err)
		}
		if now.UnixMilli() > last {
			break
		}
		if err := sleep(ctx, 100*time.Millisecond); err != nil {
			return 0, fmt.Errorf("wait for leases to expire: %w", err)
		}
	}
	for _, c := range customers {
		if _, err := quota.Reclaim(ctx, rdb, c.ID, quota.PeriodAt(now), callTimeout); err != nil {
			return 0, err
		}
	}
	if leases, err = rdb.Keys(ctx, "lease:*").Result(); err != nil {
		return 0, fmt.Errorf("list leases: %w", err)
	}
	return len(leases), nil
}

// delivered returns how often the backends received each request ID.
func (s *Stack) delivered(ctx context.Context) (map[string]int, error) {
	all := map[string]int{}
	for _, b := range s.backends {
		var got demobackend.Received
		if err := s.get(ctx, b+"/received", &got); err != nil {
			return nil, err
		}
		if got.WithoutID > 0 {
			return nil, fmt.Errorf("%s received %d requests without an ID", got.Backend, got.WithoutID)
		}
		for id, n := range got.Requests {
			all[id] += n
		}
	}
	return all, nil
}

// recorded returns the usage record by session and customer.
func (s *Stack) recorded(ctx context.Context, customers []Customer) (map[string]map[string]int64, error) {
	db, err := s.connect(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = db.Close(context.WithoutCancel(ctx)) }()
	var ids []string
	for _, c := range customers {
		ids = append(ids, c.ID)
	}
	rows, err := db.Query(ctx, `SELECT source_id, customer_id::text, SUM(used)::bigint FROM usage_counters
		WHERE customer_id = ANY($1::uuid[]) GROUP BY 1, 2`, ids)
	if err != nil {
		return nil, fmt.Errorf("read the usage record: %w", err)
	}
	out := map[string]map[string]int64{}
	var source, customer string
	var used int64
	if _, err := pgx.ForEachRow(rows, []any{&source, &customer, &used}, func() error {
		if out[source] == nil {
			out[source] = map[string]int64{}
		}
		out[source][customer] = used
		return nil
	}); err != nil {
		return nil, fmt.Errorf("read the usage record: %w", err)
	}
	return out, nil
}
