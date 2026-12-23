package quota

import (
	"testing"
	"time"

	"api-gateway/internal/clock"
)

func TestLocalBucket(t *testing.T) {
	t.Parallel()
	clk := clock.NewFake(time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC))
	b := newBuckets(clk)
	burst := func(id string, perMinute int64) (n int64) {
		for b.take(id, perMinute) == 0 {
			n++
		}
		return n
	}
	for _, perMinute := range []int64{1, 7, 10, 1000} {
		if n := burst(time.Duration(perMinute).String(), perMinute); n != perMinute {
			t.Errorf("a full bucket of %d allowed %d", perMinute, n)
		}
	}
	burst("a", 10)
	if w := b.take("a", 10); w != 6*time.Second {
		t.Fatalf("wait = %v, want 6 s", w)
	}
	clk.Advance(6 * time.Second)
	if n := burst("a", 10); n != 1 {
		t.Fatalf("%d allowed after 6 s, want 1", n)
	}
	b.sweep()
	if _, ok := b.full["a"]; !ok {
		t.Fatal("sweep forgot an empty bucket, which would fill it")
	}
	clk.Advance(time.Hour)
	b.sweep()
	if len(b.full) != 0 {
		t.Fatalf("%d buckets kept although all are full", len(b.full))
	}
	if n := burst("a", 10); n != 10 {
		t.Fatalf("%d allowed after an hour, want 10", n)
	}
}
