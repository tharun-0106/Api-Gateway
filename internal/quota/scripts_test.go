package quota

import (
	"context"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"api-gateway/internal/quota/redistest"
	"api-gateway/internal/store"
)

// fixture is one customer's quota in the test server.
type fixture struct {
	scripts
	t      *testing.T
	id     string
	period Period
}

// newFixture returns a customer with no state in Redis yet, in the server's
// current month.
func newFixture(t *testing.T) *fixture {
	t.Helper()
	rdb := open(t, redistest.URL(t), 5*time.Second)
	now, err := rdb.Time(t.Context()).Result()
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{scripts{rdb: rdb, timeout: 5 * time.Second}, t, redistest.CustomerID(), PeriodAt(now)}
	t.Cleanup(func() {
		ctx := context.WithoutCancel(t.Context())
		if keys := rdb.Keys(ctx, "*{"+f.id+"}*").Val(); len(keys) > 0 {
			rdb.Del(ctx, keys...)
		}
	})
	return f
}

func plan(perMinute, perMonth int64) store.Plan {
	return store.Plan{ID: "test", PerMinute: perMinute, PerMonth: perMonth}
}

func (f *fixture) take(p store.Plan) reserveReply {
	f.t.Helper()
	r, err := f.reserve(f.t.Context(), f.id, f.period, p)
	if err != nil {
		f.t.Fatal(err)
	}
	return r
}

func (f *fixture) restoreTo(used int64) {
	f.t.Helper()
	if _, err := f.restore(f.t.Context(), f.id, f.period, used); err != nil {
		f.t.Fatal(err)
	}
}

// used returns what is no longer available: used requests and leased ones.
func (f *fixture) used() int64 {
	f.t.Helper()
	used, leased := f.counts()
	return used + leased
}

func (f *fixture) counts() (used, leased int64) {
	f.t.Helper()
	q := struct {
		Used   int64 `redis:"used"`
		Leased int64 `redis:"leased"`
	}{}
	if err := f.rdb.HMGet(f.t.Context(), quotaKey(f.id, f.period), "used", "leased").Scan(&q); err != nil {
		f.t.Fatal(err)
	}
	return q.Used, q.Leased
}

// elapse makes the rate limit look d older, instead of waiting for d.
func (f *fixture) elapse(d time.Duration) {
	f.t.Helper()
	full, err := f.rdb.Get(f.t.Context(), rateKey(f.id)).Int64()
	if err != nil {
		f.t.Fatal(err)
	}
	if err := f.rdb.Set(f.t.Context(), rateKey(f.id), full-d.Microseconds(), time.Minute).Err(); err != nil {
		f.t.Fatal(err)
	}
}

func TestPeriodAt(t *testing.T) {
	t.Parallel()
	est := time.FixedZone("EST", -5*3600)
	for _, tc := range []struct {
		at         time.Time
		name       string
		start, end time.Time
	}{
		{time.Date(2027, 12, 31, 23, 59, 59, 0, time.UTC), "2027-12", time.Date(2027, 12, 1, 0, 0, 0, 0, time.UTC), time.Date(2028, 1, 1, 0, 0, 0, 0, time.UTC)},
		{time.Date(2028, 2, 1, 0, 0, 0, 0, time.UTC), "2028-02", time.Date(2028, 2, 1, 0, 0, 0, 0, time.UTC), time.Date(2028, 3, 1, 0, 0, 0, 0, time.UTC)},
		{time.Date(2027, 1, 31, 23, 0, 0, 0, est), "2027-02", time.Date(2027, 2, 1, 0, 0, 0, 0, time.UTC), time.Date(2027, 3, 1, 0, 0, 0, 0, time.UTC)},
	} {
		if got, want := PeriodAt(tc.at), (Period{tc.name, tc.start.Unix(), tc.end.Unix()}); got != want {
			t.Errorf("PeriodAt(%v) = %+v, want %+v", tc.at, got, want)
		}
	}
}

func TestReserveUntilTheMonthIsUsedUp(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	p := plan(1000, 3)
	if r := f.take(p); r.status != statusMissing {
		t.Fatalf("before any quota exists: %+v, want missing", r)
	}
	f.restoreTo(0)
	for want := int64(2); want >= 0; want-- {
		if r := f.take(p); r.status != statusOK || r.remaining != want || r.gen == "" {
			t.Fatalf("got %+v, want ok with %d remaining and a generation", r, want)
		}
	}
	if r := f.take(p); r.status != statusQuota || r.remaining != 0 {
		t.Fatalf("over the limit: %+v, want quota", r)
	}
	if n := f.used(); n != 3 {
		t.Fatalf("used = %d, want 3: a refusal must take nothing", n)
	}
	ttl, err := f.rdb.ExpireTime(t.Context(), quotaKey(f.id, f.period)).Result()
	if err != nil || int64(ttl/time.Second) != f.period.end+7*24*3600 {
		t.Fatalf("quota expires at %d, %v; want 7 days after the month ends", int64(ttl/time.Second), err)
	}
}

func TestConcurrentReservationsNeverPassTheLimit(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.restoreTo(900)
	var ok atomic.Int64
	var wg sync.WaitGroup
	for range 300 {
		wg.Go(func() {
			r, err := f.reserve(t.Context(), f.id, f.period, plan(1_000_000, 1000))
			if err != nil {
				t.Error(err)
			} else if r.status == statusOK {
				ok.Add(1)
			}
		})
	}
	wg.Wait()
	if ok.Load() != 100 || f.used() != 1000 {
		t.Fatalf("%d reserved, used %d; want 100 and 1000", ok.Load(), f.used())
	}
}

func TestRateLimit(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.restoreTo(0)
	p := plan(10, 1000) // one token every 6 s
	for i := range 10 {
		if r := f.take(p); r.status != statusOK {
			t.Fatalf("request %d of a full bucket: %+v", i+1, r)
		}
	}
	r := f.take(p)
	if r.status != statusRate || r.wait <= 0 || r.wait > 6*time.Second || r.remaining != 990 {
		t.Fatalf("empty bucket: %+v, want rate, a wait up to 6 s and 990 remaining", r)
	}
	if n := f.used(); n != 10 {
		t.Fatalf("used = %d, want 10: a rate limited request must not take quota", n)
	}

	f.elapse(6 * time.Second)
	if r := f.take(p); r.status != statusOK {
		t.Fatalf("6 s later: %+v, want one new token", r)
	}
	if r := f.take(p); r.status != statusRate {
		t.Fatalf("second request after 6 s: %+v, want rate", r)
	}

	// However long the pause, the bucket holds no more than one minute's worth.
	f.elapse(time.Hour)
	for i := range 10 {
		if r := f.take(p); r.status != statusOK {
			t.Fatalf("request %d after an hour: %+v", i+1, r)
		}
	}
	if r := f.take(p); r.status != statusRate {
		t.Fatalf("eleventh request after an hour: %+v, want rate", r)
	}
}

// The whole burst must fit for limits that do not divide a minute evenly too.
func TestRateLimitBurstIsExact(t *testing.T) {
	t.Parallel()
	for _, perMinute := range []int64{1, 7, 13} {
		t.Run(strconv.FormatInt(perMinute, 10), func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.restoreTo(0)
			ok := int64(0)
			for range perMinute + 3 {
				if f.take(plan(perMinute, 1000)).status == statusOK {
					ok++
				}
			}
			if ok != perMinute {
				t.Fatalf("%d allowed at once, want %d", ok, perMinute)
			}
		})
	}
}

func TestMonthlyRefusalKeepsRateTokens(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.restoreTo(5)
	for range 3 {
		if r := f.take(plan(1, 5)); r.status != statusQuota {
			t.Fatalf("got %+v, want quota", r)
		}
	}
	// An upgrade gives room again. The one token of this minute is still there.
	if r := f.take(plan(1, 6)); r.status != statusOK {
		t.Fatalf("after an upgrade: %+v, want ok", r)
	}
}

func TestPlanChangeAppliesToTheNextReservation(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.restoreTo(50)
	if r := f.take(plan(100, 1000)); r.status != statusOK || r.remaining != 949 {
		t.Fatalf("got %+v, want 949 remaining", r)
	}
	if r := f.take(plan(100, 20)); r.status != statusQuota || r.remaining != 0 {
		t.Fatalf("after a downgrade below usage: %+v, want quota with 0 remaining", r)
	}
	if r := f.take(plan(100, 100)); r.status != statusOK || r.remaining != 48 {
		t.Fatalf("after an upgrade: %+v, want 48 remaining", r)
	}
}

func TestReserveRefusesTheWrongMonth(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.restoreTo(0)
	current := f.period
	for name, p := range map[string]Period{
		"last month": PeriodAt(time.Unix(current.start-1, 0)),
		"next month": PeriodAt(time.Unix(current.end, 0)),
	} {
		r, err := f.reserve(t.Context(), f.id, p, plan(10, 10))
		if err != nil || r.status != statusPeriod || PeriodAt(time.Unix(r.now, 0)) != current {
			t.Errorf("%s: %+v, %v; want period with a time in %s", name, r, err, current.Name)
		}
	}
}

func TestRelease(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.restoreTo(10)
	r := f.take(plan(10, 100))
	if err := f.release(t.Context(), f.id, f.period, r.gen); err != nil {
		t.Fatal(err)
	}
	if n := f.used(); n != 10 {
		t.Fatalf("used = %d after a release, want 10", n)
	}

	// Redis loses its data between the reservation and the release.
	r = f.take(plan(10, 100))
	f.rdb.Del(t.Context(), quotaKey(f.id, f.period))
	if err := f.release(t.Context(), f.id, f.period, r.gen); err != nil {
		t.Fatal(err)
	}
	if n := f.rdb.Exists(t.Context(), quotaKey(f.id, f.period)).Val(); n != 0 {
		t.Fatal("a release created the missing quota")
	}
	f.restoreTo(10)
	if err := f.release(t.Context(), f.id, f.period, r.gen); err != nil {
		t.Fatal(err)
	}
	if n := f.used(); n != 10 {
		t.Fatalf("used = %d, want 10: the rebuilt total never held that request", n)
	}
}

func TestRestoreOnlyRaises(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.restoreTo(40)
	gen := f.take(plan(1000, 1000)).gen // used is now 41
	for _, tc := range []struct{ total, want int64 }{
		{40, 41}, // a stale total must not undo a reservation
		{41, 41},
		{60, 60}, // requests served while Redis was unreachable
		{60, 60},
	} {
		f.restoreTo(tc.total)
		if n := f.used(); n != tc.want {
			t.Fatalf("used = %d after restoring %d, want %d", n, tc.total, tc.want)
		}
	}
	if g := f.take(plan(1000, 1000)).gen; g != gen {
		t.Fatal("restoring an existing quota changed its generation")
	}
}

func TestConcurrentRestoresCountOnce(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			if _, err := f.restore(t.Context(), f.id, f.period, 70); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if n := f.used(); n != 70 {
		t.Fatalf("used = %d after 20 restores of 70, want 70", n)
	}
}
