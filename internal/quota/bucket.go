package quota

import (
	"sync"
	"time"

	"api-gateway/internal/clock"
)

// buckets limits requests per minute within this gateway alone, for requests
// served from a lease and for when Redis is unreachable. Each bucket is stored as
// in reserve.lua: the time at which it will be full again. A customer without an
// entry has a full bucket.
type buckets struct {
	clk  clock.Clock
	mu   sync.Mutex
	full map[string]time.Time
}

func newBuckets(clk clock.Clock) *buckets {
	return &buckets{clk: clk, full: map[string]time.Time{}}
}

// take removes one token. If there is none it takes nothing and returns how
// long until there is.
func (b *buckets) take(customerID string, perMinute int64) time.Duration {
	interval := max(1, time.Minute/time.Duration(perMinute))
	now := b.clk.Now()
	b.mu.Lock()
	defer b.mu.Unlock()
	full := b.full[customerID]
	if full.Before(now) {
		full = now
	}
	full = full.Add(interval)
	if wait := full.Sub(now) - time.Minute; wait > 0 {
		return wait
	}
	b.full[customerID] = full
	return 0
}

// sweep forgets buckets that are full again.
func (b *buckets) sweep() {
	now := b.clk.Now()
	b.mu.Lock()
	defer b.mu.Unlock()
	for id, full := range b.full {
		if !full.After(now) {
			delete(b.full, id)
		}
	}
}
