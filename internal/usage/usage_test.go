package usage

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"testing"
	"time"

	"api-gateway/internal/clock"
	"api-gateway/internal/store"
)

// fakeDB keeps the largest total per row, as the real table does.
type fakeDB struct {
	mu     sync.Mutex
	rows   map[string]int64 // "customer period"
	source string
	calls  int
	sizes  []int
	err    error
	during func() // runs inside each write
}

func (f *fakeDB) write(_ context.Context, source string, totals []store.UsageTotal) error {
	f.mu.Lock()
	during := f.during
	f.mu.Unlock()
	if during != nil {
		during()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.sizes = append(f.sizes, len(totals))
	f.source = source
	if f.err != nil {
		return f.err
	}
	if f.rows == nil {
		f.rows = map[string]int64{}
	}
	for _, t := range totals {
		k := t.CustomerID + " " + t.Period
		f.rows[k] = max(f.rows[k], t.Used)
	}
	return nil
}

func (f *fakeDB) set(err error, during func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err, f.during = err, during
}

func (f *fakeDB) stored(k string) int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.rows[k]
}

func (f *fakeDB) writes() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func newRecorder(db *fakeDB) (*Recorder, *clock.Fake) {
	clk := clock.NewFake(time.Date(2027, 1, 31, 12, 0, 0, 0, time.UTC))
	return New(db.write, clk, slog.New(slog.DiscardHandler)), clk
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestFlushWritesCumulativeTotalsOnce(t *testing.T) {
	t.Parallel()
	db := &fakeDB{}
	r, _ := newRecorder(db)
	r.Add("a", "2027-01")
	r.Add("a", "2027-01")
	r.Add("b", "2027-01")
	if err := r.Flush(t.Context()); err != nil {
		t.Fatal(err)
	}
	r.Add("a", "2027-01")
	if err := r.Flush(t.Context()); err != nil {
		t.Fatal(err)
	}
	if a, b := db.stored("a 2027-01"), db.stored("b 2027-01"); a != 3 || b != 1 {
		t.Fatalf("stored a=%d b=%d, want 3 and 1: totals, not increments", a, b)
	}
	if err := r.Flush(t.Context()); err != nil || db.writes() != 2 {
		t.Fatalf("%d writes, %v; want 2: nothing changed since the last", db.writes(), err)
	}
	if db.source != r.Source() || r.Source() == "" {
		t.Fatalf("written under %q, want %q", db.source, r.Source())
	}
	if other, _ := newRecorder(db); other.Source() == r.Source() {
		t.Fatal("two recorders share a source ID")
	}
}

func TestFailedWriteStaysPending(t *testing.T) {
	t.Parallel()
	db := &fakeDB{err: errors.New("down")}
	r, _ := newRecorder(db)
	r.Add("a", "2027-01")
	if err := r.Flush(t.Context()); err == nil {
		t.Fatal("want the write error")
	}
	r.Add("a", "2027-01")
	if n := r.Unwritten(); n != 2 {
		t.Fatalf("unwritten = %d, want 2", n)
	}
	db.set(nil, nil)
	if err := r.Flush(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n := db.stored("a 2027-01"); n != 2 || r.Unwritten() != 0 {
		t.Fatalf("stored %d, unwritten %d after recovery; want 2 and 0", n, r.Unwritten())
	}
}

// Requests counted while a write is in progress belong to the next one.
func TestAddDuringAWriteIsNotLost(t *testing.T) {
	t.Parallel()
	db := &fakeDB{}
	r, _ := newRecorder(db)
	r.Add("a", "2027-01")
	db.set(nil, func() { r.Add("a", "2027-01") })
	if err := r.Flush(t.Context()); err != nil {
		t.Fatal(err)
	}
	db.set(nil, nil)
	if n := r.Unwritten(); n != 1 {
		t.Fatalf("unwritten = %d, want the 1 added during the write", n)
	}
	if err := r.Flush(t.Context()); err != nil || db.stored("a 2027-01") != 2 {
		t.Fatalf("stored %d, %v; want 2", db.stored("a 2027-01"), err)
	}
}

func TestConcurrentAddsAndWrites(t *testing.T) {
	t.Parallel()
	db := &fakeDB{}
	r, _ := newRecorder(db)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for i := range 500 {
				r.Add("a", "2027-01")
				if i%50 == 0 {
					_ = r.Flush(t.Context())
					_ = r.FlushCustomer(t.Context(), "a", "2027-01")
				}
			}
		})
	}
	wg.Wait()
	if err := r.Flush(t.Context()); err != nil || db.stored("a 2027-01") != 4000 {
		t.Fatalf("stored %d, %v; want 4000", db.stored("a 2027-01"), err)
	}
}

func TestFlushCustomerWritesOnlyThatCustomer(t *testing.T) {
	t.Parallel()
	db := &fakeDB{}
	r, _ := newRecorder(db)
	r.Add("a", "2027-01")
	r.Add("b", "2027-01")
	for range 2 { // the second finds nothing new to write
		if err := r.FlushCustomer(t.Context(), "a", "2027-01"); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.FlushCustomer(t.Context(), "unknown", "2027-01"); err != nil {
		t.Fatal(err)
	}
	if db.stored("a 2027-01") != 1 || db.stored("b 2027-01") != 0 || db.writes() != 1 {
		t.Fatalf("rows %v after %d writes, want only a, in one write", db.rows, db.writes())
	}
}

func TestLargeFlushIsSplit(t *testing.T) {
	t.Parallel()
	db := &fakeDB{}
	r, _ := newRecorder(db)
	for i := range maxBatch + 1 {
		r.Add(fmt.Sprint(i), "2027-01")
	}
	if err := r.Flush(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(db.sizes) != 2 || db.sizes[0] != maxBatch || db.sizes[1] != 1 || r.Unwritten() != 0 {
		t.Fatalf("batches of %v with %d unwritten, want %d and 1", db.sizes, r.Unwritten(), maxBatch)
	}
}

func TestRunWritesEveryInterval(t *testing.T) {
	t.Parallel()
	db := &fakeDB{}
	r, clk := newRecorder(db)
	go r.Run(t.Context(), time.Second)
	waitFor(t, "the ticker", func() bool { return clk.Waiters() == 1 })
	for want := int64(1); want <= 3; want++ {
		r.Add("a", "2027-01")
		clk.Advance(time.Second)
		waitFor(t, "the write", func() bool { return db.stored("a 2027-01") == want })
	}
}

func TestDrainRetriesUntilWritten(t *testing.T) {
	t.Parallel()
	db := &fakeDB{err: errors.New("down")}
	r, clk := newRecorder(db)
	r.Add("a", "2027-01")
	done := make(chan error, 1)
	go func() { done <- r.Drain(t.Context()) }()
	waitFor(t, "the first retry timer", func() bool { return clk.Waiters() == 1 })
	db.set(nil, nil)
	clk.Advance(retryDelay)
	if err := <-done; err != nil || db.stored("a 2027-01") != 1 {
		t.Fatalf("Drain = %v with %d stored, want 1", err, db.stored("a 2027-01"))
	}

	// When Postgres stays down, Drain gives up with ctx and says so.
	db.set(errors.New("down"), nil)
	r.Add("a", "2027-01")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := r.Drain(ctx); err == nil {
		t.Fatal("Drain gave up without an error")
	}
}

func TestOldMonthsAreDroppedOnlyWhenSafe(t *testing.T) {
	t.Parallel()
	db := &fakeDB{}
	r, clk := newRecorder(db)
	size := func() int {
		r.mu.Lock()
		defer r.mu.Unlock()
		return len(r.counters)
	}
	r.Add("a", "2027-01")
	clk.Advance(2 * dropAfter)
	r.dropFinished()
	if size() != 1 {
		t.Fatal("dropped a total that was never written")
	}
	if err := r.Flush(t.Context()); err != nil {
		t.Fatal(err)
	}
	r.dropFinished()
	if size() != 1 {
		t.Fatal("dropped a total of the current month")
	}
	r.Add("a", "2027-02")
	r.Add("a", "2027-01") // reserved in January, sent in February
	if err := r.Flush(t.Context()); err != nil {
		t.Fatal(err)
	}
	r.dropFinished()
	if size() != 2 {
		t.Fatal("dropped a total that grew a moment ago")
	}
	clk.Advance(dropAfter)
	r.dropFinished()
	if size() != 1 || db.stored("a 2027-01") != 2 {
		t.Fatalf("%d totals kept, January stored as %d; want 1 and 2", size(), db.stored("a 2027-01"))
	}
}
