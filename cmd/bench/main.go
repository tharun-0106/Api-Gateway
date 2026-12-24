// Command bench measures how fast the gateways are in each quota mode, and how
// accurate each batch setting is after crashes. It writes the numbers to the results
// file.
//
// Run it from the root of the repository, on a machine that does nothing else; it
// needs Docker. It starts stacks of its own and removes them afterwards.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"time"

	"api-gateway/internal/bench"
	"api-gateway/internal/stack"
)

func main() {
	var cfg bench.Config
	flag.IntVar(&cfg.Repeats, "repeats", 5, "how often to measure every setup")
	flag.Float64Var(&cfg.Rate, "rate", 1300, "requests per second for the loads at a fixed rate")
	flag.DurationVar(&cfg.WarmUp, "warm-up", 3*time.Second, "load before each measurement")
	flag.DurationVar(&cfg.Measure, "measure", 10*time.Second, "length of each measurement")
	flag.IntVar(&cfg.CrashRuns, "crash-runs", 10, "crash runs with every batch setting; 0 for none")
	out := flag.String("out", "docs/RESULTS.md", "results file; empty to only print")
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := run(ctx, cfg, *out); err != nil {
		fmt.Fprintln(os.Stderr, "benchmark failed:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, cfg bench.Config, out string) error {
	if cfg.Repeats < 1 || cfg.Rate <= 0 || cfg.WarmUp < 0 || cfg.Measure <= 0 || cfg.CrashRuns < 0 {
		return errors.New("-repeats, -rate and -measure must be positive, and -warm-up and -crash-runs not negative")
	}
	began := time.Now()
	report := bench.Report{
		Command: fmt.Sprintf("make bench REPEATS=%d RATE=%.0f WARM_UP=%s MEASURE=%s CRASH_RUNS=%d",
			cfg.Repeats, cfg.Rate, cfg.WarmUp, cfg.Measure, cfg.CrashRuns),
		Commit: stack.Commit(ctx), Machine: stack.Machine(ctx), Date: began, Config: cfg,
	}
	fmt.Println("building images")
	if err := stack.BuildImages(ctx, ".", bench.Tools...); err != nil {
		return err
	}
	log := func(format string, args ...any) { fmt.Printf(format+"\n", args...) }
	var err error
	if report.Measured, report.Repeated, err = bench.Run(ctx, ".", cfg, log); err != nil {
		return err
	}
	if cfg.CrashRuns > 0 {
		var repeated []string
		if report.Crashes, repeated, err = bench.RunCrashes(ctx, ".", cfg.CrashRuns); err != nil {
			return err
		}
		report.Repeated = append(report.Repeated, repeated...)
	}
	report.Took = time.Since(began)
	if out == "" {
		fmt.Println(report.Markdown())
	} else {
		if err := report.WriteFile(out); err != nil {
			return err
		}
		fmt.Println("wrote", out)
	}
	if failed := report.Crashes.Failed(); len(failed) > 0 {
		return fmt.Errorf("a check failed in the crash runs: %s", strings.Join(failed, "; "))
	}
	return nil
}
