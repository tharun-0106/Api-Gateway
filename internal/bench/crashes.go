package bench

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"api-gateway/internal/chaos"
	"api-gateway/internal/stack"
)

// crashStacks is how many stacks do crash runs side by side. They do not measure
// speed.
const crashStacks = 2

// crashRows are the setups whose accuracy is compared.
var crashRows = append([]row{{"simple mode", "simple"}}, batchLabels...)

// Crashes has the crash runs of each setup.
type Crashes map[string][]*chaos.Result

// RunCrashes does the crash tests with each batch setting, with the same seeds for all.
func RunCrashes(ctx context.Context, root string, runs int) (c Crashes, repeated []string, err error) {
	settings := map[string]stack.Settings{}
	for _, s := range setups {
		settings[s.name] = s.settings
	}
	var jobs []*chaos.Job
	var names []string
	for i := range runs {
		for _, r := range crashRows {
			jobs = append(jobs, &chaos.Job{Settings: settings[r.setup], Kind: chaos.Crash, Seed: uint64(i + 1)})
			names = append(names, r.setup)
		}
	}
	if err := chaos.RunJobs(ctx, root, crashStacks, jobs); err != nil {
		return nil, nil, err
	}
	c = Crashes{}
	for i, j := range jobs {
		why, again := j.Interrupted()
		switch {
		case again:
			repeated = append(repeated, why)
		case why != "":
			return nil, nil, fmt.Errorf("a crash run did not finish: %s", why)
		}
		c[names[i]] = append(c[names[i]], j.Result)
	}
	return c, repeated, nil
}

// Failed lists the checks that failed, if any.
func (c Crashes) Failed() []string {
	var out []string
	for _, r := range crashRows {
		for _, res := range c[r.setup] {
			for _, check := range chaos.Checks {
				if n := res.Violations.Count[check]; n > 0 {
					out = append(out, fmt.Sprintf("%s, seed %d: \"%s\" failed (%d): %.300s", r.label, res.Seed, check, n, res.Violations.First[check]))
				}
			}
		}
	}
	return out
}

func (c Crashes) write(p func(format string, args ...any), runs int) {
	if runs == 0 {
		return
	}
	p("\n### Accuracy after crashes\n")
	p("The crash runs of `make chaos` with other batch settings, seeds 1 to %d for each. The gateways", runs)
	p("have all their other settings at the defaults and may use every CPU. *Over the limit* adds up what")
	p("customers got on top of their monthly limit, and shows the lowest and highest run.\n")
	p("| Setup | Requests served | Billing error | Over the limit, per run | Most, one customer | Failed checks |")
	p("| --- | ---: | ---: | ---: | ---: | ---: |")
	for _, r := range crashRows {
		var served, wrong, most int64
		var over []float64
		failed := 0
		for _, res := range c[r.setup] {
			served += res.Served
			wrong += res.BillingError
			most = max(most, res.Over)
			over = append(over, float64(res.OverAll))
			failed += len(res.Violations.Count)
		}
		share, perRun := 0.0, "-"
		if served > 0 {
			share = 100 * float64(wrong) / float64(served)
		}
		if len(over) > 0 {
			slices.Sort(over)
			perRun = fmt.Sprintf("median %.1f (%.0f to %.0f)", median(over), over[0], over[len(over)-1])
		}
		p("| %s | %d | %d (%.3f%%) | %s | %d | %d |", r.label, served, wrong, share, perRun, most, failed)
	}
	if failed := c.Failed(); len(failed) > 0 {
		p("\n**Failed:**\n\n- %s", strings.Join(failed, "\n- "))
	}
}
