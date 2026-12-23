package quota

import (
	"crypto/rand"
	"strconv"
	"sync"
	"testing"
	"time"
)

func batch(size int) BatchOptions {
	return BatchOptions{Gateway: "gw1", Size: size, LeaseTime: 10 * time.Second}
}

// lease asks for a lease and returns its ID too.
func (f *fixture) lease(limit int64, o BatchOptions) (string, acquireReply) {
	f.t.Helper()
	id := rand.Text()
	r, err := f.acquire(f.t.Context(), f.id, f.period, id, limit, o)
	if err != nil {
		f.t.Fatal(err)
	}
	return id, r
}

// granted is lease for when it must succeed.
func (f *fixture) granted(limit int64, o BatchOptions) (string, int64) {
	f.t.Helper()
	id, r := f.lease(limit, o)
	if r.status != statusOK {
		f.t.Fatalf("got %+v, want a lease", r)
	}
	return id, r.granted
}

func (f *fixture) reportTotal(id string, total int64, o BatchOptions) bool {
	f.t.Helper()
	_, held, err := f.report(f.t.Context(), f.id, f.period, id, total, o)
	if err != nil {
		f.t.Fatal(err)
	}
	return held
}

func (f *fixture) releaseWith(id string, total int64, o BatchOptions) bool {
	f.t.Helper()
	_, held, err := f.releaseLease(f.t.Context(), f.id, f.period, id, total, o)
	if err != nil {
		f.t.Fatal(err)
	}
	return held
}

func (f *fixture) reclaimed() int64 {
	f.t.Helper()
	n, err := f.reclaim(f.t.Context(), f.id, f.period)
	if err != nil {
		f.t.Fatal(err)
	}
	return n
}

// expire makes a lease look as if its time had passed in Redis.
func (f *fixture) expire(id string) {
	f.t.Helper()
	past := time.Now().Add(-time.Hour).UnixMilli()
	if err := f.rdb.HSet(f.t.Context(), leasePrefix(f.id)+id, "expires_at", past).Err(); err != nil {
		f.t.Fatal(err)
	}
	if err := f.rdb.ZIncrBy(f.t.Context(), leasesKey(f.id, f.period), -2*float64(time.Hour.Milliseconds()), id).Err(); err != nil {
		f.t.Fatal(err)
	}
}

// want checks the customer's counts and number of leases.
func (f *fixture) want(when string, used, leased, leases int64) {
	f.t.Helper()
	v, err := f.rdb.HMGet(f.t.Context(), quotaKey(f.id, f.period), "used", "leased").Result()
	if err != nil {
		f.t.Fatal(err)
	}
	number := func(v any) int64 {
		s, _ := v.(string)
		n, _ := strconv.ParseInt(s, 10, 64)
		return n
	}
	n := f.rdb.ZCard(f.t.Context(), leasesKey(f.id, f.period)).Val()
	if number(v[0]) != used || number(v[1]) != leased || n != leases {
		f.t.Fatalf("%s: used %d, leased %d, %d leases; want %d, %d and %d", when, number(v[0]), number(v[1]), n, used, leased, leases)
	}
}

func TestLeasesShrinkNearTheLimit(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ limit, used, want int64 }{
		{1000, 0, 50},
		{1000, 800, 50},
		{1000, 804, 49},
		{1000, 992, 2},
		{1000, 997, 1},
		{1000, 999, 1},
	} {
		f := newFixture(t)
		f.restoreTo(tc.used)
		_, r := f.lease(tc.limit, batch(50))
		if r.status != statusOK || r.granted != tc.want || r.taken != tc.used+tc.want || r.leased != tc.want {
			t.Errorf("limit %d, used %d: %+v, want a lease of %d", tc.limit, tc.used, r, tc.want)
		}
	}
}

func TestNoLeaseWithoutQuota(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	if _, r := f.lease(10, batch(50)); r.status != statusMissing {
		t.Fatalf("before any quota exists: %+v, want missing", r)
	}
	f.restoreTo(9)
	f.granted(10, batch(50))
	if _, r := f.lease(10, batch(50)); r.status != statusQuota || r.leased != 1 || r.taken != 10 {
		t.Fatalf("with the last request leased: %+v, want quota with 1 leased", r)
	}
	// After a downgrade the customer is above the limit, not at it.
	if _, r := f.lease(5, batch(50)); r.status != statusQuota {
		t.Fatalf("after a downgrade: %+v, want quota", r)
	}
	f.want("after the refusals", 9, 1, 1)
	for name, p := range map[string]Period{
		"last month": PeriodAt(time.Unix(f.period.start-1, 0)),
		"next month": PeriodAt(time.Unix(f.period.end, 0)),
	} {
		r, err := f.acquire(t.Context(), f.id, p, rand.Text(), 100, batch(50))
		if err != nil || r.status != statusPeriod || PeriodAt(r.now) != f.period {
			t.Errorf("%s: %+v, %v; want period with a time in %s", name, r, err, f.period.Name)
		}
	}
}

func TestReportsAreCumulative(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.restoreTo(100)
	o := batch(50)
	id, _ := f.granted(1000, o)
	f.want("granted", 100, 50, 1)
	for _, tc := range []struct {
		when              string
		total, used, left int64
	}{
		{"first report", 20, 120, 30},
		{"the same report again", 20, 120, 30},
		{"a newer report", 35, 135, 15},
		{"an older report arriving late", 20, 135, 15},
		{"more than was granted", 80, 150, 0},
	} {
		if !f.reportTotal(id, tc.total, o) {
			t.Fatalf("%s: rejected", tc.when)
		}
		f.want(tc.when, tc.used, tc.left, 1)
	}
}

func TestReportRenewsTheLease(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.restoreTo(0)
	o := batch(50)
	o.LeaseTime = time.Minute
	id, _ := f.granted(1000, o)
	expiry := func() float64 { return f.rdb.ZScore(t.Context(), leasesKey(f.id, f.period), id).Val() }
	before := expiry()
	o.LeaseTime = time.Hour
	f.reportTotal(id, 0, o)
	if d := time.Duration(expiry()-before) * time.Millisecond; d < 59*time.Minute {
		t.Fatalf("expiry moved by %v, want about 59 minutes", d)
	}
	if h := f.rdb.HGet(t.Context(), leasePrefix(f.id)+id, "expires_at").Val(); h != strconv.FormatFloat(expiry(), 'f', 0, 64) {
		t.Fatalf("the lease says it expires at %s, the set at %.0f", h, expiry())
	}
}

func TestReleaseReturnsTheRest(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.restoreTo(100)
	o := batch(50)
	id, _ := f.granted(1000, o)
	f.reportTotal(id, 10, o)
	if !f.releaseWith(id, 15, o) {
		t.Fatal("release rejected")
	}
	f.want("released", 115, 0, 0)
	if f.releaseWith(id, 15, o) || f.reportTotal(id, 20, o) {
		t.Fatal("a released lease was accepted")
	}
	f.want("after using it again", 115, 0, 0)
}

func TestExpiredLeaseIsReclaimedOnce(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.restoreTo(0)
	o := batch(50)
	id, _ := f.granted(1000, o)
	f.reportTotal(id, 15, o)
	if n := f.reclaimed(); n != 0 {
		t.Fatalf("%d live leases reclaimed", n)
	}
	f.expire(id)

	// Rejected even before anyone has reclaimed it.
	if f.reportTotal(id, 20, o) || f.releaseWith(id, 20, o) {
		t.Fatal("an expired lease was accepted")
	}
	f.want("expired", 15, 35, 1)
	if n := f.reclaimed(); n != 1 {
		t.Fatalf("%d reclaimed, want 1", n)
	}
	f.want("reclaimed", 15, 0, 0)
	if n := f.reclaimed(); n != 0 {
		t.Fatalf("reclaimed %d again", n)
	}
	if f.reportTotal(id, 20, o) || f.releaseWith(id, 20, o) {
		t.Fatal("a reclaimed lease was accepted")
	}
	f.want("after late reports", 15, 0, 0)
}

func TestAcquireReclaimsFirst(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.restoreTo(0)
	id, _ := f.granted(1, batch(50))
	if _, r := f.lease(1, batch(50)); r.status != statusQuota {
		t.Fatalf("got %+v, want quota", r)
	}
	f.expire(id)
	if _, r := f.lease(1, batch(50)); r.status != statusOK || r.reclaimed != 1 {
		t.Fatalf("got %+v, want a lease on what the expired one held", r)
	}
	f.want("leased again", 0, 1, 1)
}

func TestLeaseBelongsToOneGateway(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.restoreTo(0)
	mine, other := batch(50), batch(50)
	other.Gateway = "gw2"
	id, _ := f.granted(1000, mine)
	if f.reportTotal(id, 10, other) || f.releaseWith(id, 10, other) {
		t.Fatal("another gateway's report was accepted")
	}
	f.want("after another gateway tried", 0, 50, 1)
}

// Redis lost the quota but kept the lease. That cannot happen in a restart, but
// must not corrupt the count of a rebuilt quota either.
func TestLeaseFromBeforeARebuildIsWorthless(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.restoreTo(0)
	o := batch(50)
	reported, _ := f.granted(1000, o)
	expired, _ := f.granted(1000, o)
	f.rdb.Del(t.Context(), quotaKey(f.id, f.period))
	if f.reportTotal(reported, 10, o) {
		t.Fatal("accepted while the quota was missing")
	}
	f.restoreTo(60)
	if f.reportTotal(reported, 10, o) || f.releaseWith(reported, 10, o) {
		t.Fatal("accepted after the rebuild")
	}
	f.expire(expired)
	if n := f.reclaimed(); n != 1 {
		t.Fatalf("%d reclaimed, want 1", n)
	}
	f.want("after the reclaim", 60, 0, 1)
}

// Many gateways take, report and drop leases at once. However the calls
// interleave, no more than the limit is ever granted or lost.
func TestConcurrentLeasesNeverPassTheLimit(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.restoreTo(300)
	const limit = 1000
	var mu sync.Mutex
	served := int64(0)
	var wg sync.WaitGroup
	for g := range 8 {
		o := batch(20)
		o.Gateway = strconv.Itoa(g)
		wg.Go(func() {
			for {
				id := rand.Text()
				r, err := f.acquire(t.Context(), f.id, f.period, id, limit, o)
				if err != nil {
					t.Error(err)
					return
				}
				if r.taken > limit {
					t.Errorf("%d taken of %d", r.taken, limit)
				}
				if r.status != statusOK {
					return
				}
				use := (r.granted + 1) / 2 // the rest goes back
				if _, held, err := f.report(t.Context(), f.id, f.period, id, use/2, o); err != nil || !held {
					t.Errorf("report: held %v, %v", held, err)
				}
				if _, held, err := f.releaseLease(t.Context(), f.id, f.period, id, use, o); err != nil || !held {
					t.Errorf("release: held %v, %v", held, err)
				}
				mu.Lock()
				served += use
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	f.want("at the end", limit, 0, 0)
	if served != limit-300 {
		t.Fatalf("%d served, want %d", served, limit-300)
	}
}

// Recorded requests may still be inside a live lease. Restoring must add only
// those that Redis has no trace of.
func TestRestoreDoesNotCountLeasedQuotaTwice(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.restoreTo(100)
	o := batch(50)
	id, _ := f.granted(1000, o)

	f.restoreTo(130) // 30 sent under the lease and recorded, but not reported
	f.want("covered by the lease", 100, 50, 1)
	f.reportTotal(id, 30, o)
	f.want("reported", 130, 20, 1)

	f.restoreTo(160) // 10 more than Redis can account for
	f.want("beyond the lease", 140, 20, 1)
	f.restoreTo(160)
	f.want("restored again", 140, 20, 1)
	f.releaseWith(id, 30, o)
	f.want("released", 140, 0, 0)
}
