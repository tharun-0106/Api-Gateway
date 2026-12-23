package bench

import (
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"api-gateway/internal/chaos"
	"api-gateway/internal/load"
	"api-gateway/internal/stack"
)

func TestTablesUseSetupsThatAreMeasured(t *testing.T) {
	measured := map[key]bool{}
	for _, s := range setups {
		for _, kind := range s.loads {
			k := key{s.name, kind}
			if measured[k] {
				t.Errorf("%v is measured twice", k)
			}
			measured[k] = true
		}
	}
	used := map[key]bool{}
	for _, table := range tables {
		for _, row := range table.rows {
			for _, c := range table.cols {
				k := key{row.setup, c.kind}
				if !measured[k] {
					t.Errorf("table %q needs %v, which is not measured", table.title, k)
				}
				used[k] = true
			}
		}
	}
	for k := range measured {
		if !used[k] {
			t.Errorf("%v is measured, but in no table", k)
		}
	}
}

func result(completed int64, p99 time.Duration, calls int64) load.Result {
	return load.Result{Seconds: 10, Completed: completed, P99: p99, Used: load.Counters{RedisCalls: calls, GatewayCPU: 1}}
}

func TestCells(t *testing.T) {
	ms := time.Millisecond
	m := Measured{
		{"a", Busy}:  {result(30_000, 0, 30_000), result(10_000, 0, 5_000), result(20_000, 0, 20_000)},
		{"a", Fixed}: {result(100, 4*ms, 25), result(100, 2*ms, 25)},
		{"b", Busy}:  {result(0, 0, 0)},
	}
	for _, tc := range []struct {
		c     column
		setup string
		want  string
	}{
		{busyRate, "a", "2000 (1000 to 3000)"},
		{callsBusy, "a", "1.000 (0.500 to 1.000)"},
		{p99, "a", "3.00 (2.00 to 4.00)"},
		{calls, "a", "0.250 (0.250 to 0.250)"},
		{callsBusy, "b", "0.000"},
		{p99, "b", "-"},
	} {
		if got := tc.c.cell(m, tc.setup); got != tc.want {
			t.Errorf("%s of %s: %q, want %q", tc.c.title, tc.setup, got, tc.want)
		}
	}
	if got := m.overAll(Fixed, func(r load.Result) float64 { return millis(r.P99) }, larger); got != 4 {
		t.Errorf("largest p99 is %v", got)
	}
}

func TestMarkdownHasEveryTable(t *testing.T) {
	m := Measured{}
	for _, s := range setups {
		for _, kind := range s.loads {
			r := result(100, time.Millisecond, 7)
			if s.direct {
				r.Used = load.Counters{}
			}
			m[key{s.name, kind}] = []load.Result{r}
		}
	}
	text := (&Report{Command: "make bench", Measured: m, Repeated: []string{"Docker stalled"}}).Markdown()
	for _, table := range tables {
		if !strings.Contains(text, "### "+table.title+"\n") {
			t.Errorf("no table %q", table.title)
		}
		for _, row := range table.rows {
			if !strings.Contains(text, "\n| "+row.label+" | ") {
				t.Errorf("table %q has no row %q", table.title, row.label)
			}
		}
	}
	if strings.Count(text, "| - |") != 1 || !strings.Contains(text, "Docker stalled") {
		t.Errorf("something is missing:\n%s", text)
	}
}

func TestRoundTripsAreKeptApart(t *testing.T) {
	m := Measured{
		{"simple", Fixed}:      {{RoundTrip: 300 * time.Microsecond}},
		{"simple, far", Fixed}: {{RoundTrip: 2400 * time.Microsecond}, {RoundTrip: 2600 * time.Microsecond}},
	}
	text := (&Report{Measured: m}).Markdown()
	if !strings.Contains(text, "to Redis took 0.30 ms at most") || !strings.Contains(text, "then took 2.40 to 2.60 ms") {
		t.Errorf("wrong round trips:\n%s", text)
	}
}

// The change is made when a benchmark runs, so this notices at once when the code
// that it replaces has moved on.
func TestKeepAliveGatewayStillBuilds(t *testing.T) {
	dir := t.TempDir()
	if err := keepAlives.Build(t.Context(), "../..", dir, "", filepath.Join(dir, "gateway.exe")); err != nil {
		t.Fatal(err)
	}
}

func TestCrashTable(t *testing.T) {
	bad := &chaos.Result{Seed: 2, Judged: chaos.Judged{Served: 100, BillingError: 3, Over: 5, OverAll: 8}}
	bad.Violations = chaos.Violations{
		Count: map[chaos.Check]int{chaos.CheckBilling: 1}, First: map[chaos.Check]string{chaos.CheckBilling: "lost 3"},
	}
	c := Crashes{"simple": {{Seed: 1, Judged: chaos.Judged{Served: 100, BillingError: 1, Over: 2, OverAll: 2}}, bad}}
	text := (&Report{Crashes: c, Config: Config{CrashRuns: 2}}).Markdown()
	for _, want := range []string{
		"| simple mode | 200 | 4 (2.000%) | median 5.0 (2 to 8) | 5 | 1 |",
		"- simple mode, seed 2: \"billing error within its bound\" failed (1): lost 3",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("no %q in\n%s", want, text)
		}
	}
	if len(c.Failed()) != 1 {
		t.Errorf("failed: %v", c.Failed())
	}
	if strings.Contains((&Report{}).Markdown(), "Accuracy") {
		t.Error("a table without crash runs")
	}
}

func TestCheckReceived(t *testing.T) {
	for _, tc := range []struct {
		name     string
		received map[string]int
		want     string
	}{
		{"all once", map[string]int{"0": 1, "1": 1}, ""},
		{"one twice", map[string]int{"0": 1, "1": 2}, "request 1 reached the backends 2 times"},
		{"one missing", map[string]int{"0": 1}, "2 requests were sent and 1 reached a backend"},
	} {
		err := checkReceived(tc.received, 2)
		var wrong *CheckError
		if tc.want == "" && err != nil || tc.want != "" && (!errors.As(err, &wrong) || err.Error() != tc.want) {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
}

func TestOptions(t *testing.T) {
	made := slices.Repeat([]stack.Customer{{ID: "c", Key: "k"}}, 2000)
	cfg := Config{Rate: 700, WarmUp: time.Second, Measure: time.Minute}
	busy := options(setup{}, Busy, 3, cfg, made)
	if busy.Rate != 0 || busy.Clients != clients || len(busy.Keys) != customers || len(busy.Targets) != stack.Gateways ||
		busy.GatewayRedis != "redis:6379" || busy.Seed != 3 {
		t.Errorf("busy: %+v", busy)
	}
	fixed := options(setup{settings: stack.Settings{RedisDelay: time.Second}}, Fixed, 3, cfg, made)
	if fixed.Rate != 700 || fixed.Clients != 0 || fixed.Redis != "redis:6379" || fixed.GatewayRedis != "delay:6379" {
		t.Errorf("fixed: %+v", fixed)
	}
	direct := options(setup{direct: true}, Busy, 3, cfg, made)
	if len(direct.Keys) != 0 || len(direct.Metrics) != 0 || !slices.Equal(direct.Targets, []string{"http://backend1:8081", "http://backend2:8081", "http://backend3:8081"}) {
		t.Errorf("direct: %+v", direct)
	}
	if many := options(setup{many: true}, Fixed, 3, cfg, made); len(many.Keys) != manyCustomers || many.WarmUp != manyWarmUp {
		t.Errorf("%d customers after %s, want %d after %s", len(many.Keys), many.WarmUp, manyCustomers, manyWarmUp)
	}
}
