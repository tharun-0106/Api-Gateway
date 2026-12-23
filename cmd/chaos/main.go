// Command chaos runs the crash tests: three gateways under load while gateways,
// Redis and Postgres are killed or paused. It writes what it finds to the results
// file, and exits with 1 if anything is further off than the design allows.
//
// Run it from the root of the repository; it needs Docker. It starts stacks of its
// own and removes them afterwards.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"slices"
	"strings"
	"time"

	"api-gateway/internal/chaos"
	"api-gateway/internal/stack"
)

func main() {
	runs := flag.Int("runs", 20, "crash runs in each quota mode; clean runs are a quarter of that")
	seed := flag.Uint64("seed", 1, "seed of the first run; each further run adds 1")
	stacks := flag.Int("stacks", 2, "stacks to run side by side")
	out := flag.String("out", "docs/RESULTS.md", "results file; empty to only print")
	only := flag.String("only", "", `do only the runs whose name contains this, such as "batch crash" or "broken:deadline"`)
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	failed, err := run(ctx, *runs, *seed, *stacks, *only, *out)
	if err != nil {
		fmt.Fprintln(os.Stderr, "crash tests did not finish:", err)
	}
	if err != nil || failed {
		os.Exit(1)
	}
}

func run(ctx context.Context, runs int, seed uint64, stacks int, only, out string) (failed bool, err error) {
	if runs < 1 || stacks < 1 {
		return false, errors.New("-runs and -stacks must be at least 1")
	}
	began := time.Now()
	report := chaos.Report{
		Command: fmt.Sprintf("make chaos RUNS=%d SEED=%d", runs, seed),
		Commit:  stack.Commit(ctx), Machine: stack.Machine(ctx), Date: began,
	}
	if only != "" {
		report.Command = fmt.Sprintf("go run ./cmd/chaos -runs %d -seed %d -only %q", runs, seed, only)
	}
	fmt.Println("building images")
	if err := stack.BuildImages(ctx, "."); err != nil {
		return false, err
	}

	todo := slices.DeleteFunc(jobs(runs, seed), func(j *chaos.Job) bool { return !strings.Contains(j.Name(), only) })
	if len(todo) == 0 {
		return false, fmt.Errorf("no run is called %q", only)
	}
	if err := chaos.RunJobs(ctx, ".", stacks, todo); err != nil {
		return false, err
	}
	for _, j := range todo {
		switch {
		case j.Caught != nil:
			report.Broken = append(report.Broken, *j.Caught)
		case j.Result != nil:
			report.Results = append(report.Results, j.Result)
		}
		if why, repeated := j.Interrupted(); repeated {
			report.Repeated = append(report.Repeated, why)
		} else if why != "" {
			report.Incomplete = append(report.Incomplete, why)
		}
	}

	report.Took = time.Since(began)
	if out == "" {
		fmt.Println(report.Markdown())
	} else {
		if err := report.WriteFile(out); err != nil {
			return false, err
		}
		fmt.Println("wrote", out)
	}
	if report.Failed() {
		fmt.Println("FAILED: see the results")
		return true, nil
	}
	fmt.Printf("every check passed in %d runs, and %d of %d broken gateways were noticed\n",
		len(report.Results), len(report.Broken), len(report.Broken))
	return false, nil
}

func jobs(runs int, seed uint64) []*chaos.Job {
	var all []*chaos.Job
	for _, mode := range []string{"simple", "batch"} {
		for i := range runs {
			all = append(all, &chaos.Job{Settings: stack.Settings{Mode: mode}, Kind: chaos.Crash, Seed: seed + uint64(i)})
		}
		for i := range max(1, runs/4) {
			all = append(all, &chaos.Job{Settings: stack.Settings{Mode: mode}, Kind: chaos.Clean, Seed: seed + uint64(i)})
		}
	}
	for _, b := range chaos.BrokenGateways {
		all = append(all, &chaos.Job{Settings: stack.Settings{Mode: b.Mode}, Kind: b.Kind, Seed: seed, Broken: &b})
	}
	return all
}
