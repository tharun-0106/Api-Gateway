package chaos

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"api-gateway/internal/stack"
)

const (
	// tries is how many runs a broken gateway gets to be noticed.
	tries = 3
	// attempts is how often a job is begun if it breaks off, for example because
	// Docker does not answer. A job that ends with a failed check has not broken off.
	attempts = 2
)

// Job is work for one stack: a run, or a broken gateway to be noticed.
type Job struct {
	Settings stack.Settings
	Kind     Kind
	Seed     uint64
	Broken   *Broken // nil for the gateway as it is

	Result *Result // set if it was finished
	Caught *Caught // the same, for a broken gateway
	broke  []error // why it broke off, for each time that it did
}

// Name says what kind of job it is.
func (j *Job) Name() string {
	if j.Broken != nil {
		return "broken:" + j.Broken.Name + " " + string(j.Kind)
	}
	name := j.Settings.Mode
	if j.Settings.BatchSize > 0 {
		name += fmt.Sprintf(" of %d", j.Settings.BatchSize)
	}
	if j.Settings.ReportInterval > 0 {
		name += fmt.Sprintf(" every %s", j.Settings.ReportInterval)
	}
	return name + " " + string(j.Kind)
}

// Interrupted says why the job broke off, or returns an empty string. If it was
// finished on the second try, repeated is true.
func (j *Job) Interrupted() (why string, repeated bool) {
	if len(j.broke) == 0 {
		return "", false
	}
	return errors.Join(j.broke...).Error(), len(j.broke) < attempts
}

// RunJobs shares the jobs between several stacks. Nothing here measures speed, so
// running side by side does not spoil the numbers.
func RunJobs(ctx context.Context, root string, stacks int, all []*Job) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	queue := make(chan *Job, len(all))
	for _, j := range all {
		queue <- j
	}
	close(queue)
	errs := make([]error, stacks)
	var wg sync.WaitGroup
	for i := range stacks {
		wg.Go(func() {
			if errs[i] = work(ctx, root, fmt.Sprint(i+1), queue); errs[i] != nil {
				cancel() // the results would be incomplete anyway
			}
		})
	}
	wg.Wait()
	return errors.Join(errs...)
}

// work does jobs on a stack of its own until there are none left.
func work(ctx context.Context, root, name string, queue <-chan *Job) (err error) {
	st, err := stack.Start(ctx, root, "chaos-"+name)
	if err != nil {
		return err
	}
	defer func() {
		if st != nil {
			err = errors.Join(err, st.Remove(context.WithoutCancel(ctx)))
		}
	}()
	for j := range queue {
		for range attempts {
			err := j.do(ctx, root, st)
			if err == nil {
				break
			}
			if ctx.Err() != nil {
				return err
			}
			fmt.Println("broke off:", err)
			j.broke = append(j.broke, err)
			// Something may still be paused or running, so begin with a new stack.
			if err := st.Remove(ctx); err != nil {
				return err
			}
			st = nil
			if st, err = stack.Start(ctx, root, "chaos-"+name); err != nil {
				return err
			}
		}
	}
	return nil
}

func (j *Job) do(ctx context.Context, root string, st *stack.Stack) error {
	settings := j.Settings
	if j.Broken != nil {
		var err error
		if settings.Image, err = j.Broken.BuildImage(ctx, root); err != nil {
			return err
		}
	}
	// New containers for every job, which also keeps their logs short.
	if err := st.UseGateways(ctx, settings); err != nil {
		return err
	}
	one := func(seed uint64) (*Result, error) {
		r, err := Run(ctx, st, j.Kind, seed)
		if err != nil {
			return nil, fmt.Errorf("%s, seed %d: %w", j.Name(), seed, err)
		}
		fmt.Printf("%-23s seed %-3d served %5d  recorded %5d  error %3d of %3d  over %3d of %3d  ran out %d  leases left %d  %s\n",
			j.Name(), seed, r.Served, r.Recorded, r.BillingError, r.BillingBound, r.Over, r.OverBound, r.RanOut, r.LeftOver, verdict(r))
		return r, nil
	}
	if j.Broken == nil {
		var err error
		j.Result, err = one(j.Seed)
		return err
	}
	caught := &Caught{Broken: *j.Broken}
	for i := 0; i < tries && !caught.Noticed(); i++ {
		r, err := one(j.Seed + uint64(i))
		if err != nil {
			return err
		}
		caught.Runs = append(caught.Runs, r)
	}
	j.Caught = caught
	return nil
}

func verdict(r *Result) string {
	if !r.Failed() {
		return "ok"
	}
	var s []string
	for _, c := range Checks {
		if n := r.Violations.Count[c]; n > 0 {
			s = append(s, fmt.Sprintf("FAILED %s (%d): %.600s", c, n, r.Violations.First[c]))
		}
	}
	return strings.Join(s, "; ")
}
