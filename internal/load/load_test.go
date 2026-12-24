package load

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"api-gateway/internal/auth"
	"api-gateway/internal/clock"
	"api-gateway/internal/demobackend"
)

const ms = time.Millisecond

func noCounters(context.Context) (Counters, error) { return Counters{}, nil }

// In a synctest bubble the real clock only moves when everything waits, so these
// tests take no time and their numbers are exact.
func measure(t *testing.T, opts Options, send sender) Result {
	t.Helper()
	g := &generator{opts: opts, clk: clock.Real{}, send: send}
	r, err := g.run(t.Context(), noCounters)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestBusyClients(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := measure(t, Options{Clients: 4, WarmUp: time.Second, Measure: 2 * time.Second}, func(context.Context, int64) error {
			time.Sleep(10 * ms)
			return nil
		})
		// 4 clients, 100 requests per second each, for 2 of the 3 seconds.
		if r.Completed != 800 || r.Sent != 1200 || r.Seconds != 2 || r.P50 != 10*ms || r.P99 != 10*ms {
			t.Fatalf("got %+v", r)
		}
	})
}

// A stall must show in the latency of every request that was due during it, not only
// in that of the one request that was being answered.
func TestStallCountsForEveryRequestThatWasDue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		began := time.Now()
		r := measure(t, Options{Rate: 1000, WarmUp: time.Second, Measure: 10 * time.Second}, func(context.Context, int64) error {
			// Nothing is answered from second 2 to second 3.
			if at := time.Since(began); at >= 2*time.Second && at < 3*time.Second {
				time.Sleep(3*time.Second - at)
			}
			time.Sleep(ms)
			return nil
		})
		// A tenth of the time, so p99 is well inside the stall: 90% of the way through.
		if r.P50 != ms || r.P99 < 850*ms || r.P99 > 950*ms {
			t.Fatalf("p50 %s, p99 %s", r.P50, r.P99)
		}
		if r.Completed < 9700 || r.Completed > 10300 {
			t.Fatalf("%d requests in 10 s at 1000 per second", r.Completed)
		}
	})
}

func TestFailuresAreCounted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := measure(t, Options{Clients: 1, Measure: time.Second}, func(_ context.Context, n int64) error {
			time.Sleep(100 * ms)
			if n%2 == 1 {
				return errors.New("status 503")
			}
			return nil
		})
		if r.Sent != 10 || r.Failed != 5 || r.FirstFailure != "status 503" {
			t.Fatalf("got %+v", r)
		}
	})
}

func TestCountersCoverOnlyTheMeasuredTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		began := time.Now()
		g := &generator{opts: Options{Clients: 1, WarmUp: time.Second, Measure: 2 * time.Second}, clk: clock.Real{},
			send: func(context.Context, int64) error { time.Sleep(ms); return nil }}
		r, err := g.run(t.Context(), func(context.Context) (Counters, error) {
			return Counters{RedisCalls: time.Since(began).Milliseconds()}, nil
		})
		if err != nil || r.Used.RedisCalls != 2000 {
			t.Fatalf("got %+v, %v", r.Used, err)
		}

		broken := errors.New("no counters")
		if _, err := g.run(t.Context(), func(context.Context) (Counters, error) { return Counters{}, broken }); !errors.Is(err, broken) {
			t.Fatalf("got %v", err)
		}
	})
}

func TestArrivals(t *testing.T) {
	a, b := arrivals(1, 500, 20*time.Second), arrivals(1, 500, 20*time.Second)
	if !slices.Equal(a, b) || slices.Equal(a, arrivals(2, 500, 20*time.Second)) {
		t.Fatal("the arrivals must depend on the seed alone")
	}
	if len(a) < 9500 || len(a) > 10500 || !slices.IsSorted(a) || a[len(a)-1] >= 20*time.Second {
		t.Fatalf("%d arrivals, the last at %s", len(a), a[len(a)-1])
	}
}

func TestPercentile(t *testing.T) {
	var hundred []time.Duration
	for i := range 100 {
		hundred = append(hundred, time.Duration(100-i))
	}
	for _, tc := range []struct {
		values []time.Duration
		p      float64
		want   time.Duration
	}{
		{nil, 50, 0},
		{[]time.Duration{7}, 99, 7},
		{[]time.Duration{3, 1, 2}, 50, 2},
		{hundred, 50, 50},
		{hundred, 99, 99},
		{hundred, 100, 100},
	} {
		if got := percentile(slices.Clone(tc.values), tc.p); got != tc.want {
			t.Errorf("p%v of %d values: %d, want %d", tc.p, len(tc.values), got, tc.want)
		}
	}
}

func TestRunOverHTTP(t *testing.T) {
	backend := demobackend.New("one")
	var mu sync.Mutex
	keys := map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		keys[r.Header.Get(auth.Header)]++
		mu.Unlock()
		backend.Handler().ServeHTTP(w, r)
	}))
	defer srv.Close()
	r, err := Run(t.Context(), Options{Targets: []string{srv.URL}, Keys: []string{"a", "b"}, Clients: 2, Measure: 50 * ms})
	if err != nil || r.Failed > 0 || r.Sent == 0 {
		t.Fatalf("got %+v, %v", r, err)
	}
	got := backend.Snapshot()
	if int64(len(got.Requests)) != r.Sent || got.WithoutID > 0 {
		t.Fatalf("sent %d requests, the backend has %d IDs", r.Sent, len(got.Requests))
	}
	if keys["a"]+keys["b"] != int(r.Sent) {
		t.Fatalf("sent %d requests with the keys %v", r.Sent, keys)
	}
	if _, err := Run(t.Context(), Options{Targets: []string{srv.URL}, Clients: 1}); err == nil {
		t.Fatal("a load without a time to measure must be refused")
	}
}

func TestParseInfo(t *testing.T) {
	info := "# CPU\r\nused_cpu_sys:1.5\r\nused_cpu_user:2.25\r\nused_cpu_sys_children:9\r\n" +
		"# Commandstats\r\ncmdstat_hget:calls=70,usec=1\r\ncmdstat_evalsha:calls=40,usec=9,failed_calls=1\r\ncmdstat_eval:calls=2,usec=3\r\n"
	calls, cpu, err := parseInfo(info)
	if err != nil || calls != 42 || cpu != 3.75 {
		t.Fatalf("got %d calls, %v s, %v", calls, cpu, err)
	}
	for _, bad := range []string{"", "used_cpu_sys:x\r\n", "used_cpu_sys:1\r\nused_cpu_user:1\r\ncmdstat_eval:calls=,\r\n"} {
		if _, _, err := parseInfo(bad); err == nil {
			t.Errorf("no error for %q", bad)
		}
	}
}

func TestParseMachine(t *testing.T) {
	if s, err := parseCPU(strings.NewReader("# TYPE process_cpu_seconds_total counter\nprocess_cpu_seconds_total 12.5\n")); err != nil || s != 12.5 {
		t.Errorf("got %v s, %v", s, err)
	}
	if _, err := parseCPU(strings.NewReader("other 1\n")); err == nil {
		t.Error("no error without CPU time")
	}
	if got := parseCPUModel("processor : 0\nmodel name\t: Some CPU @ 3 GHz\n"); got != "Some CPU @ 3 GHz" {
		t.Errorf("got %q", got)
	}
}
