package quota

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"api-gateway/internal/quota/redistest"
)

// open returns a client for redisURL, closed when the test ends.
func open(t *testing.T, redisURL string, timeout time.Duration) *redis.Client {
	t.Helper()
	c, err := Open(redisURL, timeout)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func TestOpenHidesThePassword(t *testing.T) {
	t.Parallel()
	_, err := Open("redis://user:s3cret@host:6379/not-a-number", time.Second)
	if err == nil {
		t.Fatal("a bad database number was accepted")
	}
	if strings.Contains(err.Error(), "s3cret") {
		t.Fatalf("the error shows the password: %v", err)
	}
}

// A command whose reply is lost has still run. Sending it again would run it
// twice, which for a reservation means taking quota twice.
func TestLostReplyIsNotRetried(t *testing.T) {
	t.Parallel()
	for name, lose := range map[string]func(*redistest.Relay){
		"the connection breaks": (*redistest.Relay).LoseNextReply,
		"the call times out":    (*redistest.Relay).Mute,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			relay := redistest.NewRelay(t)
			c := open(t, relay.URL, 500*time.Millisecond)
			direct := open(t, redistest.URL(t), 5*time.Second)
			key := "test:{" + redistest.CustomerID() + "}"
			t.Cleanup(func() { direct.Del(context.WithoutCancel(t.Context()), key) })

			if err := c.Incr(t.Context(), key).Err(); err != nil {
				t.Fatal(err)
			}
			lose(relay)
			if err := c.Incr(t.Context(), key).Err(); err == nil {
				t.Error("no error although the reply was lost")
			}
			if n, err := direct.Get(t.Context(), key).Int(); err != nil || n != 2 {
				t.Fatalf("counter = %d, %v; want 2: the lost command must run exactly once", n, err)
			}
		})
	}
}
