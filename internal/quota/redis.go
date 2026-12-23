// Package quota enforces each customer's monthly quota and per-minute rate
// limit. The live state is in Redis, shared by every gateway; Postgres holds
// the lasting record, from which Redis can be rebuilt.
package quota

import (
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/redis/go-redis/v9/maintnotifications"
)

// Open prepares a Redis client. It does not connect: the gateway must start
// while Redis is down. No call takes longer than timeout.
func Open(redisURL string, timeout time.Duration) (*redis.Client, error) {
	opt, err := redis.ParseURL(redisURL)
	if err != nil {
		// The parse error can quote the URL, password included.
		return nil, fmt.Errorf("parse Redis URL: invalid format")
	}
	// By default go-redis sends a command again, up to three times, when the
	// connection breaks before the reply. The script may have run by then, so a
	// second try could take quota twice.
	opt.MaxRetries = -1
	opt.DialerRetries = 1 // attempts in total, not extra ones
	opt.DialTimeout = timeout
	opt.ReadTimeout = timeout
	opt.WriteTimeout = timeout
	opt.PoolTimeout = timeout
	opt.ContextTimeoutEnabled = true
	// Not needed with one plain Redis server, and they cost round trips on
	// every new connection.
	opt.DisableIdentity = true
	opt.MaintNotificationsConfig = &maintnotifications.Config{Mode: maintnotifications.ModeDisabled}
	return redis.NewClient(opt), nil
}
