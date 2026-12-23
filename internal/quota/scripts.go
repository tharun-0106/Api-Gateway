package quota

import (
	"context"
	"crypto/rand"
	_ "embed" // for the Lua scripts
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"

	"api-gateway/internal/store"
)

var (
	//go:embed reserve.lua
	reserveSource string
	//go:embed restore.lua
	restoreSource string
	//go:embed release.lua
	releaseSource string

	reserveScript = redis.NewScript(reserveSource)
	restoreScript = redis.NewScript(restoreSource)
	releaseScript = redis.NewScript(releaseSource)
)

// keepAfterPeriod is how long a month's quota stays in Redis once it is over.
const keepAfterPeriod = 7 * 24 * time.Hour

// Period is a UTC calendar month. The scripts get its bounds and compare them
// with Redis's own clock, so gateways with different clocks agree on the month.
type Period struct {
	Name       string // such as "2027-01"
	start, end int64  // Unix seconds; end is the first second of the next month
}

// PeriodAt returns the month that t falls in.
func PeriodAt(t time.Time) Period {
	t = t.UTC()
	start := time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
	return Period{Name: store.PeriodOf(t), start: start.Unix(), end: start.AddDate(0, 1, 0).Unix()}
}

// status is reserve.lua's answer.
type status string

const (
	statusOK      status = "ok"
	statusRate    status = "rate"    // the per-minute limit is reached
	statusQuota   status = "quota"   // the monthly limit is reached
	statusMissing status = "missing" // Redis has no quota for this customer and month
	statusPeriod  status = "period"  // the month passed in is not Redis's current month
)

type reserveReply struct {
	status    status
	now       int64 // Redis time, Unix seconds
	remaining int64
	gen       string        // identifies the quota this was taken from; only with statusOK
	wait      time.Duration // until the next request fits; only with statusRate
}

// scripts runs the Lua scripts, each bounded by timeout.
type scripts struct {
	rdb     *redis.Client
	timeout time.Duration
	onCall  func(script string, err error) // may be nil
}

func (s scripts) observe(script string, err error) {
	if s.onCall != nil {
		s.onCall(script, err)
	}
}

// The braces are a Redis hash tag: they keep one customer's keys together.
func quotaKey(customerID string, p Period) string { return "quota:{" + customerID + "}:" + p.Name }
func rateKey(customerID string) string            { return "rate:{" + customerID + "}" }

func (s scripts) reserve(ctx context.Context, customerID string, p Period, plan store.Plan) (reserveReply, error) {
	ctx, cancel := s.callContext(ctx)
	defer cancel()
	v, err := reserveScript.Run(ctx, s.rdb,
		[]string{quotaKey(customerID, p), rateKey(customerID)},
		p.start, p.end, plan.PerMonth, plan.PerMinute).Slice()
	s.observe("reserve", err)
	if err != nil {
		return reserveReply{}, fmt.Errorf("reserve quota: %w", err)
	}
	if len(v) == 5 {
		st, ok1 := v[0].(string)
		now, ok2 := v[1].(int64)
		remaining, ok3 := v[2].(int64)
		gen, ok4 := v[3].(string)
		wait, ok5 := v[4].(int64)
		if ok1 && ok2 && ok3 && ok4 && ok5 {
			return reserveReply{status(st), now, remaining, gen, time.Duration(wait) * time.Microsecond}, nil
		}
	}
	return reserveReply{}, fmt.Errorf("reserve quota: unexpected reply %v", v)
}

// restore makes Redis count at least used, the recorded total. It returns how
// much is leased.
func (s scripts) restore(ctx context.Context, customerID string, p Period, used int64) (int64, error) {
	ctx, cancel := s.callContext(ctx)
	defer cancel()
	leased, err := restoreScript.Run(ctx, s.rdb, []string{quotaKey(customerID, p)},
		used, rand.Text(), p.end+int64(keepAfterPeriod/time.Second)).Int64()
	s.observe("restore", err)
	if err != nil {
		return 0, fmt.Errorf("restore quota: %w", err)
	}
	return leased, nil
}

// release gives back one request reserved under generation gen.
func (s scripts) release(ctx context.Context, customerID string, p Period, gen string) error {
	ctx, cancel := s.callContext(ctx)
	defer cancel()
	err := releaseScript.Run(ctx, s.rdb, []string{quotaKey(customerID, p)}, gen).Err()
	s.observe("release", err)
	if err != nil {
		return fmt.Errorf("release quota: %w", err)
	}
	return nil
}

func (s scripts) ping(ctx context.Context) error {
	ctx, cancel := s.callContext(ctx)
	defer cancel()
	return s.rdb.Ping(ctx).Err()
}

// callContext bounds one call. It is detached from the client's request: if the
// client left halfway through, the gateway could not tell whether the script
// had run.
func (s scripts) callContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), s.timeout)
}
