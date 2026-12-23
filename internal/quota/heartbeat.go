package quota

import (
	"context"
	_ "embed" // for the Lua script
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
)

const (
	heartbeatInterval = time.Second
	// heartbeatLasts is how long the others go on counting a gateway that has
	// crashed. A few beats may be lost before a live one is no longer counted.
	heartbeatLasts = 5 * time.Second
	gatewaysKey    = "gateways"
)

var (
	//go:embed heartbeat.lua
	heartbeatSource string
	heartbeatScript = redis.NewScript(heartbeatSource)
)

// heartbeat notes in Redis that a gateway is alive for the given time, and
// returns how many are. A time of 0 removes it.
func (s scripts) heartbeat(ctx context.Context, key, gateway string, lasts time.Duration) (int64, error) {
	ctx, cancel := s.callContext(ctx)
	defer cancel()
	n, err := heartbeatScript.Run(ctx, s.rdb, []string{key}, gateway, lasts.Milliseconds()).Int64()
	s.observe("heartbeat", err)
	if err != nil {
		return 0, fmt.Errorf("send heartbeat: %w", err)
	}
	return n, nil
}

// beat tells the other gateways that this one is alive, and counts them. If
// Redis cannot be reached the last count stays: the others are most likely
// still there, and assuming fewer would let more requests through.
func (l *Limiter) beat(ctx context.Context) {
	if l.leases.isClosed() {
		return
	}
	n, err := l.scripts.heartbeat(ctx, l.gatewaysKey, l.leases.opts.Gateway, heartbeatLasts)
	if err != nil {
		l.noteDown(err)
		return
	}
	l.noteUp()
	l.gateways.Store(max(1, n))
}

// leave stops the others from counting this gateway.
func (l *Limiter) leave(ctx context.Context) {
	if _, err := l.scripts.heartbeat(ctx, l.gatewaysKey, l.leases.opts.Gateway, 0); err != nil {
		l.noteDown(err)
	}
}

// Gateways returns how many live gateways this one last counted, itself included.
func (l *Limiter) Gateways() int64 { return l.gateways.Load() }

// share is this gateway's part of a per-minute limit when it decides alone. It is
// rounded up, so that no customer's share is zero. Without leases there is no
// heartbeat, and it is the whole limit.
func (l *Limiter) share(perMinute int64) int64 {
	n := l.gateways.Load()
	return (perMinute + n - 1) / n
}
