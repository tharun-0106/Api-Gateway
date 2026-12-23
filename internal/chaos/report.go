package chaos

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"time"
)

// Caught is how the checks did on a broken gateway.
type Caught struct {
	Broken
	Runs []*Result // until one was noticed
}

// Noticed tells whether the check that was meant to notice did.
func (c Caught) Noticed() bool {
	return len(c.Runs) > 0 && c.Runs[len(c.Runs)-1].Violations.Count[c.By] > 0
}

// Report is everything that goes into the results file.
type Report struct {
	Command string
	Commit  string
	Machine string
	Date    time.Time
	Took    time.Duration
	Results []*Result
	Broken  []Caught
	// Repeated lists runs that broke off and were done again, and why. Incomplete
	// lists those that broke off again. A failed check is never a reason for either.
	Repeated   []string
	Incomplete []string
}

// Failed tells whether a check failed on the real gateway, or passed on a broken one.
func (r *Report) Failed() bool {
	if len(r.Incomplete) > 0 {
		return true
	}
	for _, res := range r.Results {
		if res.Failed() {
			return true
		}
	}
	for _, c := range r.Broken {
		if !c.Noticed() {
			return true
		}
	}
	return false
}

const (
	sectionBegin = "<!-- crash tests: written by make chaos, do not edit -->"
	sectionEnd   = "<!-- end of crash tests -->"
)

// WriteFile replaces the crash test section of the results file, or adds it.
func (r *Report) WriteFile(path string) error {
	old, err := os.ReadFile(path) //nolint:gosec // the path is a command-line flag
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("read results: %w", err)
	}
	if err := os.WriteFile(path, []byte(replaceSection(string(old), r.Markdown())), 0o644); err != nil { //nolint:gosec // meant to be read by everyone
		return fmt.Errorf("write results: %w", err)
	}
	return nil
}

func replaceSection(file, section string) string {
	section = sectionBegin + "\n" + section + sectionEnd
	before, rest, ok := strings.Cut(file, sectionBegin)
	_, after, ok2 := strings.Cut(rest, sectionEnd)
	switch {
	case ok && ok2:
		return before + section + after
	case strings.TrimSpace(file) == "":
		return "# Results\n\n" + section + "\n"
	default:
		return strings.TrimRight(file, "\n") + "\n\n" + section + "\n"
	}
}

// Markdown returns the section's text.
func (r *Report) Markdown() string {
	var b strings.Builder
	p := func(format string, args ...any) { fmt.Fprintf(&b, format+"\n", args...) }
	p("## Crash tests\n")
	p("```sh\n%s\n```\n", r.Command)
	p("- %s, commit %s, took %s", r.Date.UTC().Format("2006-01-02 15:04 UTC"), r.Commit, r.Took.Round(time.Second))
	p("- %s", r.Machine)
	p("- Three gateways with the default settings from `.env.example`, and `QUOTA_ON_REDIS_DOWN=closed`.")
	p("  Up to %d requests/s per gateway, from %d clients each.", perGateway, workers)
	p("- *Crash* runs kill two gateways and Redis, and pause Redis and Postgres for a few seconds. Then")
	p("  they pause Redis (odd seeds) or one gateway (even seeds) for %.0f s, longer than a lease lasts,", longPause.Seconds())
	p("  and kill a gateway at the end.")
	p("- *Clean* runs only stop gateways properly, while Redis is killed and paused and Postgres is")
	p("  paused twice.")
	p("- A seed fixes the faults, their times and the traffic. It does not fix how processes")
	p("  interleave, so a repeated run gives slightly different numbers.\n")

	p("### Totals\n")
	p("| Mode | Runs | Requests served | Not recorded, or recorded wrongly | Most in one run | Oldest lost request, before the kill | Customers who ran out | Most over a limit | Failed runs |")
	p("| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |")
	for _, mode := range []string{"simple", "batch"} {
		for _, kind := range []Kind{Crash, Clean} {
			var runs, failed, ranOut int
			var served, wrong, most, over int64
			var oldest time.Duration
			for _, x := range r.Results {
				if x.Mode != mode || x.Kind != kind {
					continue
				}
				runs++
				ranOut += x.RanOut
				served += x.Served
				wrong += x.BillingError
				most, over, oldest = max(most, x.BillingError), max(over, x.Over), max(oldest, x.OldestLost)
				if x.Failed() {
					failed++
				}
			}
			if runs == 0 {
				continue
			}
			share := 0.0
			if served > 0 {
				share = 100 * float64(wrong) / float64(served)
			}
			age := "-"
			if oldest > 0 {
				age = fmt.Sprintf("%.2f s", oldest.Seconds())
			}
			p("| %s, %s | %d | %d | %d (%.3f%%) | %d | %s | %d of %d | %d | %d |", mode, kind, runs, served, wrong, share, most, age, ranOut, runs*limited, over, failed)
		}
	}

	p("\n### Checks\n")
	p("| Check | Failed in |")
	p("| --- | --- |")
	for _, c := range Checks {
		var failed []string
		for _, x := range r.Results {
			if x.Violations.Count[c] > 0 {
				failed = append(failed, fmt.Sprintf("%s %s %d", x.Mode, x.Kind, x.Seed))
			}
		}
		where := "no run"
		if len(failed) > 0 {
			where = strings.Join(failed, ", ")
		}
		p("| %s | %s |", sentence(string(c)), where)
	}
	granted, unwatched, beyond := 0, 0, 0
	var gain time.Duration
	for _, x := range r.Results {
		granted += x.Granted
		unwatched += x.Unwatched
		gain = max(gain, x.ClockGain)
		if x.ClockGain > leaseMargin {
			beyond++
		}
	}
	p("\n%d leases were seen being granted. %d more were granted just after Redis restarted, before", granted, unwatched)
	p("the runner was connected again, so whether there was quota left for those was not checked.\n")
	p("Leases assume that Redis's clock gains less than %.0f s in %.0f s. The most seen was %.2f s, and %d runs", leaseMargin.Seconds(), leaseTime.Seconds(), gain.Seconds(), beyond)
	p("were beyond the assumption.")

	for _, x := range r.Results {
		for _, c := range Checks {
			if n := x.Violations.Count[c]; n > 0 {
				p("\n**%s, %s, seed %d** failed \"%s\" (%d): %.500s", x.Mode, x.Kind, x.Seed, c, n, x.Violations.First[c])
			}
		}
	}

	for _, s := range r.Incomplete {
		p("\n**Not finished:** %.500s", s)
	}
	for _, s := range r.Repeated {
		p("\nRepeated, because the runner could not finish it the first time: %.500s", s)
	}

	p("\n### Broken on purpose\n")
	p("The same checks on gateways with a mistake in them. Each has up to three runs to be noticed.\n")
	p("| Mistake | Runs | Noticed by the check meant for it | Also failed |")
	p("| --- | --- | --- | --- |")
	for _, c := range r.Broken {
		last := c.Runs[len(c.Runs)-1]
		noticed := "**not noticed** (" + string(c.By) + ")"
		if c.Noticed() {
			noticed = fmt.Sprintf("yes: %s (%d)", c.By, last.Violations.Count[c.By])
		}
		var also []string
		for _, other := range Checks {
			if n := last.Violations.Count[other]; other != c.By && n > 0 {
				also = append(also, fmt.Sprintf("%s (%d)", other, n))
			}
		}
		if also == nil {
			also = []string{"-"}
		}
		p("| %s | %d (%s, %s) | %s | %s |", c.What, len(c.Runs), c.Mode, c.Kind, noticed, strings.Join(also, ", "))
	}

	p("\n### Every run\n")
	p("*Bound* is the most that the design allows, given what happened in that run. *Over* is for the")
	p("customer who got the most above the monthly limit. *Ran out* counts the customers who were")
	p("refused because their quota was used up, of the %d whose limit is low enough.\n", limited)
	p("| Mode | Kind | Seed | Sent | Served | Recorded | Billing error | Bound | Ran out | Over | Bound | Leases left | Faults |")
	p("| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | --- |")
	for _, x := range r.Results {
		p("| %s | %s | %d | %d | %d | %d | %d | %d | %d | %d | %d | %d | %s |", x.Mode, x.Kind, x.Seed, x.Sent, x.Served,
			x.Recorded, x.BillingError, x.BillingBound, x.RanOut, x.Over, x.OverBound, x.LeftOver, summary(x.Faults))
	}
	return b.String()
}

func sentence(s string) string { return strings.ToUpper(s[:1]) + s[1:] }
