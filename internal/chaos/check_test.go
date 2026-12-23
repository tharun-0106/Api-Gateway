package chaos

import (
	"fmt"
	"testing"
	"time"

	"api-gateway/internal/stack"
)

const ms = time.Millisecond

// observed is a run of 20 s with one gateway, one customer and a request every
// 100 ms, all served and recorded. Tests then break something.
func observed() Observed {
	o := Observed{
		Mode:      "batch",
		Customers: []Customer{{ID: "acme", Limit: 1000}},
		Delivered: map[string]int{},
		Sessions:  []Session{{Source: "S1", Started: -time.Second, Ended: Span{20 * time.Second, 20*time.Second + 200*ms}}},
		Redis:     []*Replayed{{End: newState(), Leases: map[string]*LeaseHistory{}}},
		LoadEnded: 20 * time.Second,
	}
	for i := range 199 {
		id := fmt.Sprintf("r%d", i)
		at := time.Duration(i+1) * 100 * ms
		o.Requests = append(o.Requests, Request{ID: id, Sent: at, Done: at + 5*ms, Status: 200})
		o.Delivered[id] = 1
	}
	o.Recorded = map[string]map[string]int64{"S1": {"acme": 199}}
	return o
}

func (o *Observed) kill() { o.Sessions[0].Killed = true }

func (o *Observed) record(n int64) { o.Recorded["S1"]["acme"] = n }

// lose makes a request one that was refused.
func (o *Observed) lose(i int) {
	o.Requests[i].Status = 503
	delete(o.Delivered, o.Requests[i].ID)
}

func (o *Observed) lease(l LeaseHistory) {
	r := o.Redis[len(o.Redis)-1]
	l.Customer = "acme"
	r.Leases[fmt.Sprintf("lease:{acme}:%d", len(r.Leases))] = &l
}

func (o *Observed) pause(target string, from, d time.Duration) {
	o.Events = append(o.Events, Event{Fault{Pause, target, from, d}, Span{from, from + 100*ms}, Span{from + d, from + d + 100*ms}})
}

// restartRedis ends the current stream with n requests leased.
func (o *Observed) restartRedis(at time.Duration, n int64) {
	o.Redis[len(o.Redis)-1].End.Leases["lease:{acme}:Z"] = Lease{Granted: n + 1, Reported: 1}
	o.Events = append(o.Events, Event{Fault{Kill, stack.Redis, at, time.Second}, Span{at, at + 100*ms}, Span{at + time.Second, at + 1100*ms}})
	o.Redis = append(o.Redis, &Replayed{End: newState(), Leases: map[string]*LeaseHistory{}})
}

func TestChecks(t *testing.T) {
	for _, tc := range []struct {
		name string
		do   func(o *Observed)
		want map[Check]int
	}{
		{"all is well", func(*Observed) {}, nil},
		{"one request missing after a clean stop", func(o *Observed) { o.record(198) }, map[Check]int{CheckBilling: 1}},
		{"one too many after a clean stop", func(o *Observed) { o.record(200) }, map[Check]int{CheckBilling: 1}},
		// At risk after a kill at 20 s: whatever finished after 18.5 s, 15 requests.
		{"killed, within the bound", func(o *Observed) { o.kill(); o.record(184) }, nil},
		{"killed, past the bound", func(o *Observed) { o.kill(); o.record(183) }, map[Check]int{CheckBilling: 1}},
		{"killed, one too many", func(o *Observed) { o.kill(); o.record(200) }, map[Check]int{CheckBilling: 1}},
		{"killed, one counted but not sent", func(o *Observed) {
			o.kill()
			o.Requests[198].Status = 0
			delete(o.Delivered, "r198")
		}, nil},
		// Docker was slow: the command was given at 15 s, but the last answer came
		// at 19.905 s. So 15 requests may be missing, not all since 13.5 s.
		{"killed slowly", func(o *Observed) { o.kill(); o.Sessions[0].Ended.From = 15 * time.Second; o.record(184) }, nil},
		{"killed slowly, past the bound", func(o *Observed) { o.kill(); o.Sessions[0].Ended.From = 15 * time.Second; o.record(183) }, map[Check]int{CheckBilling: 1}},
		{"billed for a request that froze on its way", func(o *Observed) {
			o.pause("gateway1", 3*time.Second, 3*time.Second)
			o.lose(30)
			o.Requests[30].Status = 502
		}, nil},
		{"billed for a failed request without a pause", func(o *Observed) { o.lose(30); o.Requests[30].Status = 502 }, map[Check]int{CheckBilling: 1}},
		// Postgres was away from 15 s, so the last good write was after 13.5 s.
		{"killed with Postgres away", func(o *Observed) { o.kill(); o.pause(stack.Postgres, 15*time.Second, 4*time.Second); o.record(134) }, nil},
		{"the same, past the bound", func(o *Observed) { o.kill(); o.pause(stack.Postgres, 15*time.Second, 4*time.Second); o.record(133) }, map[Check]int{CheckBilling: 1}},
		{"an old Postgres pause explains nothing", func(o *Observed) { o.kill(); o.pause(stack.Postgres, 8*time.Second, 4*time.Second); o.record(150) }, map[Check]int{CheckBilling: 1}},

		{"exactly at the limit", func(o *Observed) { o.Customers[0].Limit = 199 }, nil},
		{"over the limit", func(o *Observed) { o.Customers[0].Limit = 198 }, map[Check]int{CheckOverLimit: 1}},
		{"over by an expired lease", func(o *Observed) {
			o.Customers[0].Limit = 189
			o.lease(LeaseHistory{Lease: Lease{Granted: 15, Reported: 5}, Reclaimed: true, ReclaimedAt: 9 * time.Second})
		}, nil},
		{"over by more than that", func(o *Observed) {
			o.Customers[0].Limit = 188
			o.lease(LeaseHistory{Lease: Lease{Granted: 15, Reported: 5}, Reclaimed: true, ReclaimedAt: 9 * time.Second})
		}, map[Check]int{CheckOverLimit: 1}},
		{"a released lease explains nothing", func(o *Observed) {
			o.Customers[0].Limit = 189
			o.lease(LeaseHistory{Lease: Lease{Granted: 15, Reported: 5}})
		}, map[Check]int{CheckOverLimit: 1}},
		// Unknown to the rebuilt Redis: 16 requests in the last 1.5 s (and up to when
		// the kill took effect), and 7 leased.
		{"over after a Redis crash", func(o *Observed) { o.Customers[0].Limit = 199 - 23; o.restartRedis(10*time.Second, 7) }, nil},
		{"over by more than that crash explains", func(o *Observed) { o.Customers[0].Limit = 199 - 24; o.restartRedis(10*time.Second, 7) }, map[Check]int{CheckOverLimit: 1}},

		{"a lease is left", func(o *Observed) { o.LeftOver = 1 }, map[Check]int{CheckLeftOver: 1}},
		{"delivered twice", func(o *Observed) { o.Delivered["r5"] = 2; o.record(200) }, map[Check]int{CheckDelivery: 1}},

		// The pause took hold at 3.1 s, and 168 requests were sent after that.
		{"new leases after a pause", func(o *Observed) {
			o.pause("gateway1", 3*time.Second, 12*time.Second)
			o.lease(LeaseHistory{Lease: Lease{Gateway: "S1", Granted: 50, Reported: 50}, GrantedAt: 2 * time.Second})
			o.lease(LeaseHistory{Lease: Lease{Gateway: "S1", Granted: 200, Reported: 168}, GrantedAt: 15*time.Second + 50*ms})
		}, nil},
		{"the old lease after a pause", func(o *Observed) {
			o.pause("gateway1", 3*time.Second, 12*time.Second)
			o.lease(LeaseHistory{Lease: Lease{Gateway: "S1", Granted: 50, Reported: 50}, GrantedAt: 2 * time.Second})
			o.lease(LeaseHistory{Lease: Lease{Gateway: "S1", Granted: 200, Reported: 160}, GrantedAt: 15*time.Second + 50*ms})
		}, map[Check]int{CheckStaleLease: 8}},

		{"served while no lease could be valid", func(o *Observed) {
			o.pause(stack.Redis, 3*time.Second, 12*time.Second) // so nothing after 11.1 s, up to 15 s
			for i := range 112 {
				o.lose(i + 40) // sent from 4.1 s to 15.2 s, but for the ones below
			}
			for _, i := range []int{105, 115, 120} { // sent at 10.6, 11.6 and 12.1 s
				o.Delivered[fmt.Sprintf("r%d", i)] = 1
			}
			o.record(199 - 112 + 3)
		}, map[Check]int{CheckStaleLease: 2}},
		{"the same in simple mode", func(o *Observed) { o.Mode = "simple"; o.pause(stack.Redis, 3*time.Second, 12*time.Second) }, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := observed()
			tc.do(&o)
			j, err := judge(o)
			if err != nil {
				t.Fatal(err)
			}
			if fmt.Sprint(j.Violations.Count) != fmt.Sprint(tc.want) {
				t.Fatalf("got %+v, want %v", j, tc.want)
			}
		})
	}
}

func TestErrorsOfTwoSessionsDoNotCancelOut(t *testing.T) {
	o := observed()
	o.Sessions[0].Ended = Span{10 * time.Second, 10*time.Second + 50*ms}
	o.Sessions = append(o.Sessions, Session{Source: "S2", Started: 10*time.Second + 50*ms, Ended: Span{20 * time.Second, 21 * time.Second}})
	o.Recorded = map[string]map[string]int64{"S1": {"acme": 98}, "S2": {"acme": 101}} // really 100 and 99
	j, err := judge(o)
	if err != nil {
		t.Fatal(err)
	}
	if j.Served != 199 || j.Recorded != 199 || j.BillingError != 4 || j.Violations.Count[CheckBilling] != 2 {
		t.Fatalf("got %+v", j)
	}
}

// Docker may hold on to a connection for a gateway that is down.
func TestRequestsDuringARestart(t *testing.T) {
	o := observed()
	o.Sessions = []Session{
		{Source: "S1", Started: -time.Second, Ended: Span{10 * time.Second, 10*time.Second + 250*ms}, Killed: true},
		{Source: "S2", Started: 12 * time.Second, Ended: Span{20 * time.Second, 21 * time.Second}},
	}
	for i := 100; i < 119; i++ { // sent from 10.1 s to 11.9 s
		o.lose(i)
		o.Requests[i].Status = 0
	}
	for _, i := range []int{101, 110} { // while the first one was dying, and after
		o.Requests[i].Status, o.Requests[i].Done = 200, 12*time.Second+300*ms
		o.Delivered[o.Requests[i].ID] = 1
	}
	o.Recorded = map[string]map[string]int64{"S1": {"acme": 100}, "S2": {"acme": 80 + 2}}
	j, err := judge(o)
	if err != nil || j.BillingError != 0 || len(j.Violations.Count) != 0 {
		t.Fatalf("got %+v, %v", j, err)
	}
}

// A request can be sent to a gateway that is dying, lose its client, and still be
// handed to the next session. That one bills it.
func TestAbandonedRequestsOfTheNextSession(t *testing.T) {
	run := func(change func(o *Observed)) Judged {
		t.Helper()
		o := observed()
		o.Sessions = []Session{
			{Source: "S1", Started: -time.Second, Ended: Span{10 * time.Second, 10*time.Second + 250*ms}, Killed: true},
			{Source: "S2", Started: 12 * time.Second, Ended: Span{20 * time.Second, 21 * time.Second}},
		}
		for i := 100; i < 119; i++ { // sent from 10.1 s to 11.9 s
			o.lose(i)
			o.Requests[i].Status = 0
		}
		o.HandledBy = map[string]string{o.Requests[101].ID: "S2"}
		o.Recorded = map[string]map[string]int64{"S1": {"acme": 100}, "S2": {"acme": 80 + 1}}
		change(&o)
		j, err := judge(o)
		if err != nil {
			t.Fatal(err)
		}
		return j
	}
	if j := run(func(o *Observed) { o.Delivered[o.Requests[101].ID] = 1 }); j.BillingError != 0 || len(j.Violations.Count) != 0 {
		t.Errorf("it reached a backend: %+v", j)
	}
	if j := run(func(*Observed) {}); j.BillingError != 1 || len(j.Violations.Count) != 0 {
		t.Errorf("it was billed but never arrived: %+v", j)
	}
	if j := run(func(o *Observed) { o.Recorded["S2"]["acme"]++ }); j.Violations.Count[CheckBilling] != 1 {
		t.Errorf("one more than the log explains: %+v", j)
	}
	if j := run(func(o *Observed) { o.HandledBy = nil }); j.Violations.Count[CheckBilling] != 1 {
		t.Errorf("not in any log: %+v", j)
	}
}

func TestOldestLostRequest(t *testing.T) {
	o := observed()
	o.kill()
	o.Sessions[0].Ended.From = 19 * time.Second // but it still answered at 19.905 s
	o.Requests[198].Done = 19900 * ms
	o.record(190) // the 191st was sent at 19.1 s
	j, err := judge(o)
	if err != nil || j.BillingError != 9 || j.OldestLost != 800*ms {
		t.Fatalf("got %+v, %v", j, err)
	}
}

func TestRanOut(t *testing.T) {
	o := observed()
	o.Customers[0].Limit = 199
	if j, err := judge(o); err != nil || j.RanOut != 0 {
		t.Fatalf("nobody was refused: %+v, %v", j, err)
	}
	o.lose(198)
	o.Requests[198].Status = 429
	o.record(198) // refused one short of the limit
	if j, err := judge(o); err != nil || j.RanOut != 1 || len(j.Violations.Count) != 0 {
		t.Fatalf("got %+v, %v", j, err)
	}
}

func TestOverTheLimitAddsUpCustomers(t *testing.T) {
	o := observed()
	o.Customers[0].Limit = 195 // 199 were served
	o.Customers = append(o.Customers, Customer{ID: "zeta", Limit: 1000}, Customer{ID: "nova", Limit: 7})
	for i := range 9 {
		r := o.Requests[i]
		r.ID, r.Customer = fmt.Sprintf("nova-%d", i), 2
		o.Requests = append(o.Requests, r)
		o.Delivered[r.ID] = 1
	}
	if j, err := judge(o); err != nil || j.Over != 4 || j.OverAll != 4+2 {
		t.Fatalf("got %+v, %v", j, err)
	}
}

func TestUnknownRequestIsAnError(t *testing.T) {
	o := observed()
	o.Delivered["someone-else"] = 1
	if _, err := judge(o); err == nil {
		t.Fatal("a request that the runner never sent went unnoticed")
	}
}
