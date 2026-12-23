package chaos

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"api-gateway/internal/stack"
)

func TestScheduleDependsOnlyOnTheSeed(t *testing.T) {
	for _, kind := range []Kind{Crash, Clean} {
		if a, b := Schedule(kind, 7), Schedule(kind, 7); !reflect.DeepEqual(a, b) {
			t.Fatalf("%s: seed 7 gave two schedules:\n%v\n%v", kind, a, b)
		}
		if a, b := Schedule(kind, 7), Schedule(kind, 8); reflect.DeepEqual(a, b) {
			t.Fatalf("%s: seeds 7 and 8 gave the same schedule: %v", kind, a)
		}
	}
}

// The checks rely on these properties, whatever the seed.
func TestScheduleRules(t *testing.T) {
	for seed := range uint64(2000) {
		for _, kind := range []Kind{Crash, Clean} {
			faults := Schedule(kind, seed)
			until := map[string]time.Duration{}
			var redisBack, longPauseAt time.Duration
			sleeper := ""
			for _, f := range faults {
				if busy, hit := until[f.Target]; hit && f.At < busy+recovery {
					t.Fatalf("%s %d: %v starts before %v", kind, seed, f, busy+recovery)
				}
				until[f.Target] = f.At + f.For
				isGateway := strings.HasPrefix(f.Target, "gateway")
				switch {
				case f.For == longPause:
					sleeper, longPauseAt = f.Target, f.At
				case f.Target == stack.Redis:
					redisBack = max(redisBack, f.At+f.For)
				case isGateway && f.Target == sleeper:
					t.Fatalf("%s %d: %v hits the gateway that was paused", kind, seed, f)
				case isGateway && kind == Clean && f.Action != Stop:
					t.Fatalf("%s %d: %v in a clean run", kind, seed, f)
				}
			}
			if kind == Crash && (sleeper == stack.Redis) != (seed%2 == 1) {
				t.Fatalf("crash %d: the long pause hits %s", seed, sleeper)
			}
			if kind == Crash && (sleeper == "" || longPauseAt < redisBack+recovery) {
				t.Fatalf("%s %d: long pause at %v, but Redis is back at %v", kind, seed, longPauseAt, redisBack)
			}
		}
	}
}
