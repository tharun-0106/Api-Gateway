package clock

import (
	"testing"
	"time"
)

var start = time.Date(2027, 1, 31, 23, 59, 50, 0, time.UTC)

// received returns the value waiting on ch, if any, without blocking.
func received(ch <-chan time.Time) (time.Time, bool) {
	select {
	case t := <-ch:
		return t, true
	default:
		return time.Time{}, false
	}
}

func TestFakeNowAndSince(t *testing.T) {
	c := NewFake(start)
	if got := c.Now(); !got.Equal(start) {
		t.Fatalf("Now() = %v, want %v", got, start)
	}
	c.Advance(15 * time.Second)
	if got := c.Since(start); got != 15*time.Second {
		t.Fatalf("Since(start) = %v, want 15s", got)
	}
	if got := c.Now().UTC().Format("2006-01"); got != "2027-02" {
		t.Fatalf("period after advance = %s, want 2027-02", got)
	}
}

func TestFakeTimer(t *testing.T) {
	tests := []struct {
		name     string
		after    time.Duration
		advance  time.Duration
		wantFire bool
	}{
		{"before due", 10 * time.Second, 9 * time.Second, false},
		{"exactly due", 10 * time.Second, 10 * time.Second, true},
		{"past due", 10 * time.Second, time.Minute, true},
		{"zero duration fires at once", 0, 0, true},
		{"negative duration fires at once", -time.Second, 0, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := NewFake(start)
			tm := c.NewTimer(tt.after)
			c.Advance(tt.advance)
			got, fired := received(tm.C())
			if fired != tt.wantFire {
				t.Fatalf("fired = %v, want %v", fired, tt.wantFire)
			}
			if fired && tt.after > 0 && !got.Equal(start.Add(tt.after)) {
				t.Fatalf("fired with %v, want the due time %v", got, start.Add(tt.after))
			}
		})
	}
}

func TestFakeTimerFiresOnce(t *testing.T) {
	c := NewFake(start)
	tm := c.NewTimer(time.Second)
	c.Advance(time.Second)
	if _, ok := received(tm.C()); !ok {
		t.Fatal("timer did not fire")
	}
	c.Advance(time.Hour)
	if _, ok := received(tm.C()); ok {
		t.Fatal("timer fired twice")
	}
	if n := c.Waiters(); n != 0 {
		t.Fatalf("Waiters() = %d after firing, want 0", n)
	}
}

func TestFakeTimerStop(t *testing.T) {
	c := NewFake(start)
	tm := c.NewTimer(time.Second)
	if !tm.Stop() {
		t.Fatal("Stop() on an active timer = false, want true")
	}
	if tm.Stop() {
		t.Fatal("second Stop() = true, want false")
	}
	c.Advance(time.Minute)
	if _, ok := received(tm.C()); ok {
		t.Fatal("stopped timer fired")
	}
}

func TestFakeTimerStopDropsUnreadValue(t *testing.T) {
	c := NewFake(start)
	tm := c.NewTimer(time.Second)
	c.Advance(time.Second)
	if tm.Stop() {
		t.Fatal("Stop() after firing = true, want false")
	}
	if _, ok := received(tm.C()); ok {
		t.Fatal("value from before Stop() was still delivered")
	}
}

func TestFakeTimerReset(t *testing.T) {
	c := NewFake(start)
	tm := c.NewTimer(time.Second)
	c.Advance(500 * time.Millisecond)
	if !tm.Reset(2 * time.Second) {
		t.Fatal("Reset() on an active timer = false, want true")
	}
	c.Advance(time.Second) // the original deadline has passed
	if _, ok := received(tm.C()); ok {
		t.Fatal("timer fired at its old deadline after Reset")
	}
	c.Advance(time.Second)
	if _, ok := received(tm.C()); !ok {
		t.Fatal("timer did not fire at its new deadline")
	}
	if tm.Reset(time.Second) {
		t.Fatal("Reset() after firing = true, want false")
	}
	c.Advance(time.Second)
	if _, ok := received(tm.C()); !ok {
		t.Fatal("timer reset after firing did not fire again")
	}
}

func TestFakeTicker(t *testing.T) {
	c := NewFake(start)
	tk := c.NewTicker(time.Second)
	defer tk.Stop()

	for i := 1; i <= 3; i++ {
		c.Advance(time.Second)
		got, ok := received(tk.C())
		if !ok {
			t.Fatalf("tick %d missing", i)
		}
		if want := start.Add(time.Duration(i) * time.Second); !got.Equal(want) {
			t.Fatalf("tick %d at %v, want %v", i, got, want)
		}
	}
}

func TestFakeTickerDropsTicksForSlowReader(t *testing.T) {
	c := NewFake(start)
	tk := c.NewTicker(time.Second)
	c.Advance(5 * time.Second)
	got, ok := received(tk.C())
	if !ok {
		t.Fatal("no tick after 5 periods")
	}
	if !got.Equal(start.Add(time.Second)) {
		t.Fatalf("kept tick %v, want the first one at %v", got, start.Add(time.Second))
	}
	if _, ok := received(tk.C()); ok {
		t.Fatal("ticks were queued, want them dropped")
	}
	// The schedule keeps its phase: the next tick is at 6 s, not 5 s + period.
	c.Advance(time.Second)
	if got, _ := received(tk.C()); !got.Equal(start.Add(6 * time.Second)) {
		t.Fatalf("next tick at %v, want %v", got, start.Add(6*time.Second))
	}
}

func TestFakeTickerStopAndReset(t *testing.T) {
	c := NewFake(start)
	tk := c.NewTicker(time.Second)
	tk.Stop()
	c.Advance(time.Minute)
	if _, ok := received(tk.C()); ok {
		t.Fatal("stopped ticker fired")
	}
	tk.Reset(3 * time.Second)
	c.Advance(2 * time.Second)
	if _, ok := received(tk.C()); ok {
		t.Fatal("reset ticker fired early")
	}
	c.Advance(time.Second)
	if _, ok := received(tk.C()); !ok {
		t.Fatal("reset ticker did not fire at its new period")
	}
}

func TestFakeTickerNonPositiveNeverFires(t *testing.T) {
	c := NewFake(start)
	tk := c.NewTicker(0)
	c.Advance(time.Hour)
	if _, ok := received(tk.C()); ok {
		t.Fatal("zero-period ticker fired")
	}
	if n := c.Waiters(); n != 0 {
		t.Fatalf("Waiters() = %d, want 0", n)
	}
}

func TestFakeFiresInTimeOrder(t *testing.T) {
	c := NewFake(start)
	late := c.NewTimer(3 * time.Second)
	early := c.NewTimer(time.Second)
	c.Advance(5 * time.Second)
	e, _ := received(early.C())
	l, _ := received(late.C())
	if !e.Before(l) {
		t.Fatalf("early fired at %v, late at %v; want early first", e, l)
	}
}

func TestFakeWaiterInGoroutine(t *testing.T) {
	c := NewFake(start)
	done := make(chan time.Time)
	go func() {
		tm := c.NewTimer(10 * time.Second)
		done <- <-tm.C()
	}()
	// Wait for the goroutine to register its timer, so Advance cannot run first.
	for c.Waiters() == 0 {
		time.Sleep(time.Millisecond)
	}
	c.Advance(10 * time.Second)
	select {
	case got := <-done:
		if !got.Equal(start.Add(10 * time.Second)) {
			t.Fatalf("goroutine woke at %v, want %v", got, start.Add(10*time.Second))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("goroutine never woke")
	}
}

func TestRealClockIsMonotonic(t *testing.T) {
	var c Clock = Real{}
	a := c.Now()
	b := c.Now()
	if c.Since(a) < 0 || b.Before(a) {
		t.Fatal("real clock went backwards")
	}
	// A real time carries a monotonic reading; Round(0) strips it, which shows
	// in the String form as "m=".
	if a.String() == a.Round(0).String() {
		t.Fatal("real clock time has no monotonic reading")
	}
}

func TestRealTimerAndTicker(t *testing.T) {
	var c Clock = Real{}
	tm := c.NewTimer(time.Millisecond)
	select {
	case <-tm.C():
	case <-time.After(5 * time.Second):
		t.Fatal("real timer never fired")
	}
	tk := c.NewTicker(time.Millisecond)
	defer tk.Stop()
	select {
	case <-tk.C():
	case <-time.After(5 * time.Second):
		t.Fatal("real ticker never fired")
	}
}

// Compile-time checks that both clocks satisfy the interface.
var (
	_ Clock = Real{}
	_ Clock = (*Fake)(nil)
)
