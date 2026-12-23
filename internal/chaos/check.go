package chaos

import (
	"cmp"
	"fmt"
	"net/http"
	"slices"
	"time"

	"api-gateway/internal/stack"
)

// Session is one life of a gateway process.
type Session struct {
	Gateway int
	Source  string // its ID in the usage record and in its leases
	Started time.Duration
	Killed  bool
	Ended   Span // when the command that ended it ran
}

// Span is the time during which something happened.
type Span struct{ From, To time.Duration }

// Event is a fault as it really happened. Commands take a while, so each end has
// a span.
type Event struct {
	Fault
	Applied Span
	Undone  Span // zero if the fault was final
}

// Customer is one of the runner's customers.
type Customer struct {
	ID    string
	Limit int64 // requests per month
}

// Observed is all that is known about a run once it is over.
type Observed struct {
	Mode      string // quota mode
	Customers []Customer
	Requests  []Request
	HandledBy map[string]string           // session that logged each request ID
	Delivered map[string]int              // times a backend received each request ID
	Recorded  map[string]map[string]int64 // usage by source and customer ID
	Sessions  []Session
	Events    []Event
	Redis     []*Replayed // one for each time Redis was up, in order
	LoadEnded time.Duration
	LeftOver  int // leases still in Redis at the end
}

// Judged is the outcome of a run's checks.
type Judged struct {
	Sent, Served, Recorded int64

	BillingError int64         // served and not recorded, or the other way round
	BillingBound int64         // the most that BillingError may be
	OldestLost   time.Duration // how long before a killed gateway's last answer the oldest lost request was sent

	Over      int64 // most requests over the limit that a customer got
	OverBound int64 // the bound for that customer
	OverAll   int64 // requests over the limit of all customers together
	RanOut    int   // customers who were refused; without any, Over says nothing

	StaleLease int64 // requests served from leases that were lost
	LeftOver   int
	Granted    int // leases seen being granted
	Unwatched  int // leases granted while the runner was not connected to Redis

	Violations Violations
}

// judge runs every check.
func judge(o Observed) (Judged, error) {
	j := Judged{LeftOver: o.LeftOver}
	slices.SortFunc(o.Requests, func(a, b Request) int { return cmp.Compare(a.Sent, b.Sent) })
	for _, r := range o.Redis {
		j.Granted += r.Granted
		j.Unwatched += r.Unwatched
		j.Violations.merge(r.Violations)
	}
	if o.LeftOver > 0 {
		j.Violations.add(CheckLeftOver, "%d leases left", o.LeftOver)
	}

	known := 0
	for _, r := range o.Requests {
		if n := o.Delivered[r.ID]; n > 0 {
			known++
			if n > 1 {
				j.Violations.add(CheckDelivery, "request %s arrived %d times", r.ID, n)
			}
		}
	}
	if known != len(o.Delivered) {
		return j, fmt.Errorf("backends received %d requests that the runner does not know", len(o.Delivered)-known)
	}

	bySession, err := o.split()
	if err != nil {
		return j, err
	}
	j.Sent = int64(len(o.Requests))
	lost := o.checkBilling(&j, bySession)
	o.checkLimits(&j, bySession, lost)
	o.checkStaleLeases(&j, bySession)
	return j, nil
}

// split sorts the requests that had a connection by the session they went to.
func (o *Observed) split() ([][]Request, error) {
	out := make([][]Request, len(o.Sessions))
	for _, r := range o.Requests {
		if r.Sent == 0 {
			continue
		}
		in := -1
		var previousEnded time.Duration
		for i, s := range o.Sessions { // sessions of one gateway are in order
			if s.Gateway != r.Gateway {
				continue
			}
			// Docker accepts connections for a gateway that is down, and may pass
			// them on once it is back. So a request belongs to the later session if
			// it was sent after the earlier one was dead, or answered after the
			// later one was started.
			if in < 0 || r.Sent > previousEnded || r.Status != 0 && r.Done > s.Started {
				in = i
			}
			previousEnded = s.Ended.To
		}
		// The gateways' logs know better. Docker may also pass on a connection whose
		// client has gone, and then nothing else shows that the later session had it.
		if source := o.HandledBy[r.ID]; source != "" {
			in = slices.IndexFunc(o.Sessions, func(s Session) bool { return s.Source == source })
		}
		if in < 0 {
			return nil, fmt.Errorf("request %s went to gateway%d, which never ran", r.ID, r.Gateway+1)
		}
		out[in] = append(out[in], r)
	}
	return out, nil
}

// lastSafe returns a time by which everything a gateway had counted was surely in
// Postgres, for a gateway or Redis that died at t.
func (o *Observed) lastSafe(t time.Duration) time.Duration {
	safe := t - flushInterval - slack
	for _, e := range o.Events {
		// While Postgres is paused writes time out. The first one after that may
		// have to wait for the timeout of the one before it.
		if e.Target == stack.Postgres && e.Applied.From < t && t < e.Undone.To+postgresTimeout+flushInterval+slack {
			safe = min(safe, e.Applied.From-flushInterval-slack)
		}
	}
	return safe
}

// lastAlive returns when a session last showed that it was alive: when the command
// to end it was given, or its last answer after that. Docker can take seconds to
// kill a container.
func (s Session) lastAlive(requests []Request) time.Duration {
	t := s.Ended.From
	for _, r := range requests {
		if r.Status != 0 && r.Done < s.Ended.To {
			t = max(t, r.Done)
		}
	}
	return t
}

// checkBilling compares what each session served with what it recorded, for each
// customer: a total over all sessions could hide errors that cancel out. It
// returns the lost requests by session and customer.
func (o *Observed) checkBilling(j *Judged, bySession [][]Request) [][]int64 {
	lost := make([][]int64, len(o.Sessions))
	for i, s := range o.Sessions {
		alive := s.lastAlive(bySession[i])
		safe := o.lastSafe(alive)
		paused := slices.ContainsFunc(o.Events, func(e Event) bool {
			return e.Action == Pause && e.Target == stack.GatewayName(s.Gateway) && s.Started < e.Applied.From && e.Applied.From < s.Ended.From
		})
		lost[i] = make([]int64, len(o.Customers))
		for c, customer := range o.Customers {
			var served, atRisk, undelivered int64
			var sent []time.Duration // when each served request was sent
			var odd []string         // requests that no backend received, for no known reason
			for _, r := range bySession[i] {
				if r.Customer != c {
					continue
				}
				n := int64(o.Delivered[r.ID])
				served += n
				for range n {
					sent = append(sent, r.Sent)
				}
				switch {
				case s.Killed && n > 0 && r.Done > safe:
					atRisk += n
				case s.Killed && n == 0 && r.Status == 0:
					// It may have been counted, and the gateway killed before
					// sending it.
					undelivered++
				case paused && n == 0 && r.Status == http.StatusBadGateway:
					// The gateway froze between opening the connection to the
					// backend and using it, and the backend gave up meanwhile. As
					// the request might have arrived, it counts.
					undelivered++
				case n == 0 && r.Status == 0 && o.HandledBy[r.ID] == s.Source:
					// The client had gone. If that showed between opening the connection
					// to the backend and using it, the request counts all the same.
					undelivered++
				case n == 0 && r.Status != http.StatusTooManyRequests && r.Status != http.StatusServiceUnavailable:
					odd = append(odd, fmt.Sprintf("%s (status %d, sent at %s, done at %s)", r.ID, r.Status, r.Sent, r.Done))
				}
			}
			recorded := o.Recorded[s.Source][customer.ID]
			lost[i][c] = served - recorded
			j.Served += served
			j.Recorded += recorded
			j.BillingError += max(lost[i][c], -lost[i][c])
			if lost[i][c] < 0 {
				j.BillingBound += undelivered
			} else {
				j.BillingBound += atRisk
			}
			if lost[i][c] > 0 && s.Killed && recorded < int64(len(sent)) {
				j.OldestLost = max(j.OldestLost, alive-sent[recorded])
			}
			if lost[i][c] > atRisk || lost[i][c] < -undelivered {
				how := "stopped cleanly"
				if s.Killed {
					how = "killed"
				}
				j.Violations.add(CheckBilling, "gateway%d (%s) served customer %d %d requests and recorded %d; %d may be missing and %d too many; not received by a backend: %v",
					s.Gateway+1, how, c+1, served, recorded, atRisk, undelivered, odd)
			}
		}
	}
	return lost
}

// checkLimits compares what each customer was served with the monthly limit.
//
// What a customer may get on top is what Redis did not know at some moment. After
// each rebuild that is usage lost for good, usage not yet recorded, and quota that
// gateways still held from before. Then every lease that is taken back without a
// last report adds the part that may have been used.
func (o *Observed) checkLimits(j *Judged, bySession [][]Request, lost [][]int64) {
	var restarts []Event
	for _, e := range o.Events {
		if e.Target == stack.Redis && e.Action == Kill {
			restarts = append(restarts, e)
		}
	}
	first := true
	for c, customer := range o.Customers {
		var served int64
		for i := range o.Sessions {
			for _, r := range bySession[i] {
				if r.Customer == c {
					served += int64(o.Delivered[r.ID])
				}
			}
		}
		var bound int64
		for i, r := range o.Redis {
			var unknown int64
			if i > 0 && i <= len(restarts) {
				unknown = o.unknownAfter(restarts[i-1], o.Redis[i-1].LastLine, c, bySession, lost)
				for key, l := range o.Redis[i-1].End.Leases {
					if customerOf(key) == customer.ID {
						unknown += l.Granted - l.Reported
					}
				}
			}
			for _, l := range r.Leases {
				if l.Customer == customer.ID && l.Reclaimed && l.ReclaimedAt < o.LoadEnded {
					unknown += l.Granted - l.Reported
				}
			}
			bound = max(bound, unknown)
		}
		over := served - customer.Limit
		// The per-minute limit is out of reach, so a 429 is about the month. Being
		// served the whole quota is not the test: after a crash Redis may count
		// requests that were never sent, and refuse a customer a little early.
		if slices.ContainsFunc(o.Requests, func(r Request) bool {
			return r.Customer == c && r.Status == http.StatusTooManyRequests
		}) {
			j.RanOut++
		}
		if over > bound {
			j.Violations.add(CheckOverLimit, "customer %d was served %d of %d; at most %d more are explained", c+1, served, customer.Limit, bound)
		}
		j.OverAll += max(0, over)
		if over = max(0, over); first || over > j.Over || over == j.Over && bound < j.OverBound {
			j.Over, j.OverBound, first = over, bound, false
		}
	}
}

// unknownAfter is how many of a customer's requests Postgres may not have had when
// Redis was rebuilt after being killed. lastLine is when it last ran a command.
func (o *Observed) unknownAfter(kill Event, lastLine time.Duration, c int, bySession [][]Request, lost [][]int64) int64 {
	var n int64
	safe := o.lastSafe(max(kill.Applied.From, lastLine))
	for i, s := range o.Sessions {
		if s.Killed && s.Ended.From < kill.Undone.To {
			n += max(0, lost[i][c])
			continue
		}
		for _, r := range bySession[i] {
			// Requests in flight count too: their quota was taken before the crash.
			if r.Customer == c && r.Done > safe && r.Sent < kill.Applied.To {
				n += int64(o.Delivered[r.ID])
			}
		}
	}
	return n
}

// checkStaleLeases looks at pauses that were longer than a lease lasts.
//
// If Redis was paused, no lease could be renewed, so nothing may be served once
// they have passed their deadlines.
//
// If a gateway was paused, what it serves after waking up has to come from new
// leases, so it has to be in the reports of those.
func (o *Observed) checkStaleLeases(j *Judged, bySession [][]Request) {
	if o.Mode != "batch" {
		return
	}
	for _, e := range o.Events {
		if e.Action != Pause || e.For <= leaseTime {
			continue
		}
		if e.Target == stack.Redis {
			// The last renewal was sent before the pause took hold.
			deadline := e.Applied.To + leaseTime - leaseMargin
			served := 0
			for _, r := range o.Requests {
				if r.Sent > deadline && r.Sent < e.Undone.From && r.Done < e.Undone.From {
					served += o.Delivered[r.ID]
				}
			}
			if served > 0 {
				j.StaleLease += int64(served)
				j.Violations.addN(CheckStaleLease, served, fmt.Sprintf(
					"%d requests were served when no lease could have been renewed for %s", served, leaseTime-leaseMargin))
			}
			continue
		}
		for i, s := range o.Sessions {
			if stack.GatewayName(s.Gateway) != e.Target || s.Started > e.Applied.From || s.Ended.To < e.Undone.To {
				continue
			}
			for c, customer := range o.Customers {
				var served, reported int64
				for _, r := range bySession[i] {
					// Sent while the gateway was frozen, or after, so it cannot have
					// taken quota before.
					if r.Customer == c && r.Sent > e.Applied.To {
						served += int64(o.Delivered[r.ID])
					}
				}
				leases := 0
				for _, redis := range o.Redis {
					for _, l := range redis.Leases {
						if l.Gateway == s.Source && l.Customer == customer.ID && l.GrantedAt > e.Undone.From {
							reported += l.Reported
							leases++
						}
					}
				}
				if served > reported {
					j.StaleLease += served - reported
					j.Violations.addN(CheckStaleLease, int(served-reported), fmt.Sprintf(
						"after its pause gateway%d served customer %d %d requests, but its %d new leases account for %d",
						s.Gateway+1, c+1, served, leases, reported))
				}
			}
		}
	}
}
