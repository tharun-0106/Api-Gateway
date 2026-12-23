package quota

import (
	"context"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"api-gateway/internal/quota/redistest"
)

func TestRateLimitIsDividedBetweenLiveGateways(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	key := "gateways:{" + f.id + "}" // apart from other tests and a running stack
	relay := redistest.NewRelay(t)
	join := func(name, url string) *Limiter {
		o := batch(50)
		o.Gateway = name
		l, _ := newLimiterWith(t, url, &record{}, Options{Timeout: 5 * time.Second, Batch: &o})
		l.gatewaysKey = key
		l.beat(t.Context())
		return l
	}
	a := join("a", relay.URL)
	expect := func(when string, gateways, share int64) {
		t.Helper()
		a.beat(t.Context())
		if n, s := a.Gateways(), a.share(10); n != gateways || s != share {
			t.Fatalf("%s: %d gateways with %d of 10 each, want %d with %d", when, n, s, gateways, share)
		}
	}
	expect("alone", 1, 10)
	b := join("b", redistest.URL(t))
	join("c", redistest.URL(t))
	expect("two more joined", 3, 4)

	c := f.customer(plan(10, 1000))
	for i := range 5 {
		r, err := a.Reserve(t.Context(), c)
		want := Allowed
		if i == 4 {
			want = RateLimited
		}
		if err != nil || r.Decision != want {
			t.Fatalf("request %d: %+v, %v; want %s", i+1, r, err, want)
		}
	}

	b.Close(t.Context())
	expect("one stopped", 2, 5)
	f.rdb.ZIncrBy(t.Context(), key, -float64(heartbeatLasts.Milliseconds()), "c")
	expect("one crashed and its heartbeat ran out", 1, 10)

	join("d", redistest.URL(t))
	expect("one joined", 2, 5)
	relay.Cut()
	expect("Redis is unreachable", 2, 5)
}

func TestRunSendsAHeartbeatAtOnce(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	o := batch(50)
	l, _ := newLimiterWith(t, redistest.URL(t), &record{}, Options{Timeout: 5 * time.Second, Batch: &o})
	l.gatewaysKey = "gateways:{" + f.id + "}"
	f.rdb.ZAdd(t.Context(), l.gatewaysKey, redis.Z{Member: "other", Score: float64(time.Now().Add(time.Hour).UnixMilli())})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); l.Run(ctx) }()
	defer func() { cancel(); <-done }()
	// The clock does not move, so this is not a tick.
	eventually(t, "a count of 2", func() bool { return l.Gateways() == 2 })
}
