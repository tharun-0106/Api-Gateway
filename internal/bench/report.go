package bench

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"

	"api-gateway/internal/load"
	"api-gateway/internal/stack"
)

// Report is everything that goes into the results file.
type Report struct {
	Command  string
	Commit   string
	Machine  string
	Date     time.Time
	Took     time.Duration
	Config   Config
	Measured Measured
	Crashes  Crashes
	Repeated []string
}

var section = stack.Section{
	Begin: "<!-- benchmarks: written by make bench, do not edit -->",
	End:   "<!-- end of benchmarks -->",
}

// WriteFile replaces the benchmark section of the results file, or adds it.
func (r *Report) WriteFile(path string) error { return section.WriteFile(path, r.Markdown()) }

// column is one number of a table.
type column struct {
	title  string
	kind   Kind
	value  func(load.Result) float64
	digits int
}

var (
	busyRate  = column{"Requests/s, busy", Busy, perSecond, 0}
	p50       = column{"p50, ms", Fixed, func(r load.Result) float64 { return millis(r.P50) }, 2}
	p99       = column{"p99, ms", Fixed, func(r load.Result) float64 { return millis(r.P99) }, 2}
	calls     = column{"Redis calls per request", Fixed, callsEach, 3}
	callsBusy = column{"The same, busy", Busy, callsEach, 3}

	gatewayCPU = column{"Gateway CPU per request, busy, µs", Busy, func(r load.Result) float64 {
		return each(r, r.Used.GatewayCPU*1e6)
	}, 0}
	redisCPU = column{"Redis CPU per request, busy, µs", Busy, func(r load.Result) float64 {
		return each(r, r.Used.RedisCPU*1e6)
	}, 1}

	allColumns = []column{busyRate, p50, p99, calls, callsBusy, gatewayCPU, redisCPU}
)

// gatewayCPUs is how many CPUs all gateways used together.
func gatewayCPUs(r load.Result) float64 {
	if r.Seconds == 0 {
		return 0
	}
	return r.Used.GatewayCPU / r.Seconds
}

func millis(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }

func perSecond(r load.Result) float64 {
	if r.Seconds == 0 {
		return 0
	}
	return float64(r.Completed) / r.Seconds
}

func callsEach(r load.Result) float64 { return each(r, float64(r.Used.RedisCalls)) }

func each(r load.Result, total float64) float64 {
	if r.Completed == 0 {
		return 0
	}
	return total / float64(r.Completed)
}

// cell is a column's value for one setup: the median, and the range if there is one.
func (c column) cell(m Measured, setup string) string {
	var values []float64
	for _, r := range m[key{setup, c.kind}] {
		values = append(values, c.value(r))
	}
	if len(values) == 0 {
		return "-"
	}
	slices.Sort(values)
	if c.title == gatewayCPU.title && values[len(values)-1] == 0 {
		return "-" // there was no gateway
	}
	text := fmt.Sprintf("%.*f", c.digits, median(values))
	if len(values) > 1 {
		text += fmt.Sprintf(" (%.*f to %.*f)", c.digits, values[0], c.digits, values[len(values)-1])
	}
	return text
}

// median is the middle of sorted values.
func median(sorted []float64) float64 {
	n := len(sorted)
	return (sorted[(n-1)/2] + sorted[n/2]) / 2
}

// overAll returns the extreme of a value over every measurement of a kind. With no
// kind it looks at all of them.
func (m Measured) overAll(kind Kind, value func(load.Result) float64, pick func(a, b float64) float64) float64 {
	out, first := 0.0, true
	for k, results := range m {
		if kind != "" && k.kind != kind {
			continue
		}
		for _, r := range results {
			if first {
				out, first = value(r), false
			}
			out = pick(out, value(r))
		}
	}
	return out
}

// near is what was measured without added delay.
func (m Measured) near() Measured {
	return m.only(func(s setup) bool { return s.settings.RedisDelay == 0 })
}

// throughGateways is what was measured with gateways.
func (m Measured) throughGateways() Measured {
	return m.only(func(s setup) bool { return !s.direct })
}

func (m Measured) only(want func(setup) bool) Measured {
	out := Measured{}
	for _, s := range setups {
		for _, kind := range s.loads {
			if k := (key{s.name, kind}); m[k] != nil && want(s) {
				out[k] = m[k]
			}
		}
	}
	return out
}

func (m Measured) cpuModel() string {
	for _, results := range m {
		for _, r := range results {
			if r.CPUModel != "" {
				return r.CPUModel
			}
		}
	}
	return "unknown processor"
}

func larger(a, b float64) float64  { return max(a, b) }
func smaller(a, b float64) float64 { return min(a, b) }

// Markdown returns the section's text.
func (r *Report) Markdown() string {
	var b strings.Builder
	p := func(format string, args ...any) { fmt.Fprintf(&b, format+"\n", args...) }
	m := r.Measured
	p("## Benchmarks\n")
	p("```sh\n%s\n```\n", r.Command)
	p("- %s, commit %s, took %s", r.Date.UTC().Format("2006-01-02 15:04 UTC"), r.Commit, r.Took.Round(time.Second))
	p("- %s, %s", m.cpuModel(), r.Machine)
	p("- Everything runs on that one machine, the load generator included. It is a container beside")
	p("  the gateways, so Docker's port forwarding is not measured.")
	p("- Three gateways with the default settings from `.env.example`, except that each may only run")
	p("  Go code on one CPU at a time (`GOMAXPROCS=1`). %d customers share the traffic, unless a table", customers)
	p("  says otherwise.")
	p("- The gateways write their access log, but Docker throws it away. Storing a line per request takes")
	p("  Docker so much CPU time that it would disturb what is measured.")
	p("- *Busy*: %d clients that each send their next request once the last is answered. This shows the", clients)
	p("  most that the setup can do. The gateways then used %.2f to %.2f CPUs together.",
		m.throughGateways().overAll(Busy, gatewayCPUs, smaller), m.overAll(Busy, gatewayCPUs, larger))
	p("- p50 and p99 are from a *fixed rate* of %.0f requests/s, at random moments that are the same for", r.Config.Rate)
	p("  every setup. They count from when a request was due, so waiting behind a stall is included, and")
	p("  so is the generator's own delay (99%% of the requests were sent within %.2f ms, in the worst run).",
		m.overAll(Fixed, func(r load.Result) float64 { return millis(r.Late99) }, larger))
	p("- %s of warm-up, then %s measured. Each number is the median of %d, with the lowest and highest.", r.Config.WarmUp, r.Config.Measure, r.Config.Repeats)
	p("  The setups took turns, with new gateways and an empty Redis each time.")
	p("- In every measurement all requests were answered with 200, reached a backend exactly once, and")
	p("  were billed exactly (if there was a gateway).")
	p("- A Redis call is one script. It is counted by Redis, and includes reports and heartbeats. Without")
	p("  added delay, a round trip from the generator to Redis took %.2f ms at most (median of 101).",
		m.near().overAll("", func(r load.Result) float64 { return millis(r.RoundTrip) }, larger))
	for _, s := range r.Repeated {
		p("- Measured again, because the runner could not finish it the first time: %.500s", s)
	}
	for _, t := range tables {
		t.write(p, m)
	}
	r.Crashes.write(p, r.Config.CrashRuns)
	return b.String()
}

func (t table) write(p func(format string, args ...any), m Measured) {
	p("\n### %s\n", t.title)
	about := t.about
	if t.delayed {
		var trips []float64
		for _, row := range t.rows {
			for _, c := range t.cols {
				for _, r := range m[key{row.setup, c.kind}] {
					trips = append(trips, millis(r.RoundTrip))
				}
			}
		}
		shown := "-"
		if len(trips) > 0 {
			shown = fmt.Sprintf("%.2f to %.2f", slices.Min(trips), slices.Max(trips))
		}
		about = fmt.Sprintf(about, shown)
	}
	p("%s\n", about)
	head, line := "| Setup |", "| --- |"
	for _, c := range t.cols {
		head += " " + c.title + " |"
		line += " ---: |"
	}
	p("%s\n%s", head, line)
	for _, row := range t.rows {
		cells := []string{cmp.Or(row.label, row.setup)}
		for _, c := range t.cols {
			cells = append(cells, c.cell(m, row.setup))
		}
		p("| %s |", strings.Join(cells, " | "))
	}
}
