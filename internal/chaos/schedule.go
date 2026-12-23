// Package chaos runs the gateways under load, breaks things on purpose, and
// checks that quotas and billing are off by no more than the design allows.
package chaos

import (
	"cmp"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"time"
)

// Gateways is how many gateways take traffic.
const Gateways = 3

// The gateway settings that the bounds depend on; the defaults in .env.example.
const (
	flushInterval   = time.Second // between writes of usage totals
	postgresTimeout = 2 * time.Second
	leaseTime       = 10 * time.Second
	leaseMargin     = 2 * time.Second
	// slack covers the write itself and a gateway that is slow to be scheduled.
	slack = 500 * time.Millisecond
)

// Kind is a kind of run.
type Kind string

const (
	// Crash runs kill gateways without warning.
	Crash Kind = "crash"
	// Clean runs only stop gateways properly, so no usage may be lost at all.
	Clean Kind = "clean"
)

// Action is something done to a container.
type Action string

const (
	Kill  Action = "kill"  // SIGKILL
	Stop  Action = "stop"  // SIGTERM, then wait until it has exited
	Pause Action = "pause" // frozen: connections stay open but nothing answers
)

// The services that faults can hit, apart from the gateways.
const (
	Redis    = "redis"
	Postgres = "postgres"
)

// GatewayName is the service name of gateway i, counted from 0.
func GatewayName(i int) string { return fmt.Sprintf("gateway%d", i+1) }

// Fault is one thing to break, and when to undo it.
type Fault struct {
	Action Action
	Target string
	At     time.Duration // after the load starts
	For    time.Duration // until it is undone; 0 means never
}

func (f Fault) String() string {
	s := fmt.Sprintf("%s %s at %.1f s", f.Action, f.Target, f.At.Seconds())
	if f.For > 0 {
		s += fmt.Sprintf(" for %.1f s", f.For.Seconds())
	}
	return s
}

const (
	// longPause is longer than a lease lasts (10 s). A gateway paused for that long
	// wakes up holding leases that Redis no longer counts. If Redis is paused for
	// that long, gateways cannot renew their leases and have to stop using them.
	longPause = 12 * time.Second
	// recovery is how long a service is left alone between two faults.
	recovery = time.Second
	// firstFault leaves time for the load to get going.
	firstFault = 2 * time.Second
	// faultWindow is when faults may start.
	faultWindow = 18 * time.Second
)

// Schedule returns the faults of a run in order of time. The same kind and seed
// always give the same faults.
func Schedule(kind Kind, seed uint64) []Fault {
	r := rand.New(rand.NewPCG(seed, uint64(len(kind)))) //nolint:gosec // it has to be repeatable, not secret
	between := func(from, to time.Duration) time.Duration {
		return from + time.Duration(r.Int64N((to-from).Milliseconds()))*time.Millisecond
	}
	var faults []Fault
	add := func(a Action, target string, shortest, longest time.Duration) {
		faults = append(faults, Fault{a, target, between(firstFault, faultWindow), between(shortest, longest)})
	}

	end := Kill
	if kind == Clean {
		end = Stop
	}
	for range 2 {
		add(end, GatewayName(r.IntN(Gateways)), time.Second, 3*time.Second)
	}
	add(Kill, Redis, 500*time.Millisecond, 3*time.Second)
	add(Pause, Redis, time.Second, 3*time.Second)
	// Longer than the gateways wait for a write (2 s), so that writes time out
	// although Postgres carries them out once it wakes up.
	add(Pause, Postgres, 3*time.Second, 4*time.Second)
	if kind == Clean {
		add(Pause, Postgres, 3*time.Second, 4*time.Second)
	}
	inOrder(faults)

	// Two faults of one service must not overlap: one would undo the other.
	free := map[string]time.Duration{}
	for i := range faults {
		f := &faults[i]
		f.At = max(f.At, free[f.Target])
		free[f.Target] = f.At + f.For + recovery
	}
	if kind == Crash {
		// Last, because the checks for it need Redis to keep its data and the
		// gateway to survive. Another gateway dies at the end while it holds leases.
		sleeper := r.IntN(Gateways)
		target := GatewayName(sleeper)
		if seed%2 == 1 {
			target = Redis
		}
		start := between(26*time.Second, 27*time.Second)
		faults = append(faults,
			Fault{Pause, target, start, longPause},
			Fault{Kill, GatewayName((sleeper + 1 + r.IntN(Gateways-1)) % Gateways), start + longPause + 3*time.Second, 0})
	}
	inOrder(faults)
	return faults
}

func inOrder(faults []Fault) {
	slices.SortStableFunc(faults, func(a, b Fault) int { return cmp.Compare(a.At, b.At) })
}

// summary names the faults without their times, such as "kill gateway1, pause redis".
func summary(faults []Fault) string {
	var s []string
	for _, f := range faults {
		s = append(s, string(f.Action)+" "+f.Target)
	}
	return strings.Join(s, ", ")
}
