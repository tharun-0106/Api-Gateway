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
	"os/exec"
	"os/signal"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"api-gateway/internal/chaos"
)

const (
	// tries is how many runs a broken gateway gets to be noticed.
	tries = 3
	// attempts is how often a job is begun if it breaks off, for example because
	// Docker does not answer. A job that ends with a failed check has not broken off.
	attempts = 2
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
		Commit:  commit(ctx), Machine: machine(ctx), Date: began,
	}
	if only != "" {
		report.Command = fmt.Sprintf("go run ./cmd/chaos -runs %d -seed %d -only %q", runs, seed, only)
	}
	fmt.Println("building images")
	if err := chaos.BuildImages(ctx, "."); err != nil {
		return false, err
	}

	todo := slices.DeleteFunc(jobs(runs, seed), func(j *job) bool { return !strings.Contains(j.name(), only) })
	if len(todo) == 0 {
		return false, fmt.Errorf("no run is called %q", only)
	}
	if err := runAll(ctx, stacks, todo); err != nil {
		return false, err
	}
	for _, j := range todo {
		switch {
		case j.caught != nil:
			report.Broken = append(report.Broken, *j.caught)
		case j.result != nil:
			report.Results = append(report.Results, j.result)
		}
		if n := len(j.broke); n > 0 && n < attempts {
			report.Repeated = append(report.Repeated, j.broke[0].Error())
		} else if n > 0 {
			report.Incomplete = append(report.Incomplete, errors.Join(j.broke...).Error())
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

// job is work for one stack: a run, or a broken gateway to be noticed.
type job struct {
	mode   string
	kind   chaos.Kind
	seed   uint64
	broken *chaos.Broken

	result *chaos.Result // set if it was finished
	caught *chaos.Caught // the same, for a broken gateway
	broke  []error       // why it broke off, for each time that it did
}

func (j *job) name() string {
	if j.broken != nil {
		return "broken:" + j.broken.Name + " " + string(j.kind)
	}
	return j.mode + " " + string(j.kind)
}

func jobs(runs int, seed uint64) []*job {
	var all []*job
	for _, mode := range []string{"simple", "batch"} {
		for i := range runs {
			all = append(all, &job{mode: mode, kind: chaos.Crash, seed: seed + uint64(i)})
		}
		for i := range max(1, runs/4) {
			all = append(all, &job{mode: mode, kind: chaos.Clean, seed: seed + uint64(i)})
		}
	}
	for _, b := range chaos.BrokenGateways {
		all = append(all, &job{mode: b.Mode, kind: b.Kind, seed: seed, broken: &b})
	}
	return all
}

// runAll shares the jobs between several stacks. Nothing here measures speed, so
// running side by side does not spoil the numbers.
func runAll(ctx context.Context, stacks int, all []*job) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	queue := make(chan *job, len(all))
	for _, j := range all {
		queue <- j
	}
	close(queue)
	errs := make([]error, stacks)
	var wg sync.WaitGroup
	for i := range stacks {
		wg.Go(func() {
			if errs[i] = work(ctx, fmt.Sprint(i+1), queue); errs[i] != nil {
				cancel() // the results would be incomplete anyway
			}
		})
	}
	wg.Wait()
	return errors.Join(errs...)
}

// work does jobs on a stack of its own until there are none left.
func work(ctx context.Context, name string, queue <-chan *job) (err error) {
	stack, err := chaos.StartStack(ctx, ".", name)
	if err != nil {
		return err
	}
	defer func() {
		if stack != nil {
			err = errors.Join(err, stack.Remove(context.WithoutCancel(ctx)))
		}
	}()
	for j := range queue {
		for range attempts {
			err := j.do(ctx, stack)
			if err == nil {
				break
			}
			if ctx.Err() != nil {
				return err
			}
			fmt.Println("broke off:", err)
			j.broke = append(j.broke, err)
			// Something may still be paused or running, so begin with a new stack.
			if err := stack.Remove(ctx); err != nil {
				return err
			}
			stack = nil
			if stack, err = chaos.StartStack(ctx, ".", name); err != nil {
				return err
			}
		}
	}
	return nil
}

func (j *job) do(ctx context.Context, stack *chaos.Stack) error {
	image := chaos.NormalImage
	if j.broken != nil {
		var err error
		if image, err = j.broken.BuildImage(ctx, "."); err != nil {
			return err
		}
	}
	// New containers for every job, which also keeps their logs short.
	if err := stack.UseGateways(ctx, image, j.mode); err != nil {
		return err
	}
	one := func(seed uint64) (*chaos.Result, error) {
		r, err := stack.Run(ctx, j.kind, seed)
		if err != nil {
			return nil, fmt.Errorf("%s, seed %d: %w", j.name(), seed, err)
		}
		fmt.Printf("%-23s seed %-3d served %5d  recorded %5d  error %3d of %3d  over %3d of %3d  ran out %d  leases left %d  %s\n",
			j.name(), seed, r.Served, r.Recorded, r.BillingError, r.BillingBound, r.Over, r.OverBound, r.RanOut, r.LeftOver, verdict(r))
		return r, nil
	}
	if j.broken == nil {
		var err error
		j.result, err = one(j.seed)
		return err
	}
	caught := &chaos.Caught{Broken: *j.broken}
	for i := 0; i < tries && !caught.Noticed(); i++ {
		r, err := one(j.seed + uint64(i))
		if err != nil {
			return err
		}
		caught.Runs = append(caught.Runs, r)
	}
	j.caught = caught
	return nil
}

func verdict(r *chaos.Result) string {
	if !r.Failed() {
		return "ok"
	}
	var s []string
	for _, c := range chaos.Checks {
		if n := r.Violations.Count[c]; n > 0 {
			s = append(s, fmt.Sprintf("FAILED %s (%d): %.600s", c, n, r.Violations.First[c]))
		}
	}
	return strings.Join(s, "; ")
}

func output(ctx context.Context, name string, args ...string) string {
	b, err := exec.CommandContext(ctx, name, args...).Output() //nolint:gosec // fixed commands
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func commit(ctx context.Context) string {
	c := output(ctx, "git", "rev-parse", "--short", "HEAD")
	if c == "" {
		return "unknown"
	}
	if output(ctx, "git", "status", "--porcelain", "--", ".", ":!docs/RESULTS.md") != "" {
		c += " with uncommitted changes"
	}
	return c
}

func machine(ctx context.Context) string {
	docker := output(ctx, "docker", "info", "--format", "Docker {{.ServerVersion}} with {{.NCPU}} CPUs and {{.MemTotal}} bytes of memory")
	return fmt.Sprintf("%s/%s, %d CPU threads, %s; %s", runtime.GOOS, runtime.GOARCH, runtime.NumCPU(), docker, runtime.Version())
}
