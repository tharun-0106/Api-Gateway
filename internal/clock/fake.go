package clock

import (
	"sync"
	"time"
)

// Fake is a clock that only moves when Advance is called. It is safe for
// concurrent use.
type Fake struct {
	mu      sync.Mutex
	now     time.Time
	waiters []*waiter
}

// NewFake returns a fake clock set to start.
func NewFake(start time.Time) *Fake {
	return &Fake{now: start}
}

func (f *Fake) Now() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.now
}

func (f *Fake) Since(t time.Time) time.Duration {
	return f.Now().Sub(t)
}

func (f *Fake) NewTimer(d time.Duration) Timer {
	w := &waiter{clock: f, ch: make(chan time.Time, 1)}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.scheduleLocked(w, d)
	return fakeTimer{w}
}

// NewTicker with a non-positive period returns a ticker that never fires.
// time.NewTicker would panic instead; settings are validated at startup, so
// that case is not expected to reach here.
func (f *Fake) NewTicker(d time.Duration) Ticker {
	w := &waiter{clock: f, ch: make(chan time.Time, 1), period: d}
	f.mu.Lock()
	defer f.mu.Unlock()
	if d > 0 {
		f.scheduleLocked(w, d)
	}
	return fakeTicker{w}
}

// Advance moves the clock forward by d and fires every timer and tick that falls
// due on the way, in time order.
func (f *Fake) Advance(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	target := f.now.Add(d)
	for {
		w := f.nextDueLocked(target)
		if w == nil {
			break
		}
		f.now = w.when
		w.fire(w.when)
		if w.period > 0 {
			w.when = w.when.Add(w.period)
		} else {
			f.removeLocked(w)
		}
	}
	f.now = target
}

// Waiters returns how many timers and tickers are active. Tests use it to wait
// until a goroutine has started waiting before they advance the clock.
func (f *Fake) Waiters() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.waiters)
}

// scheduleLocked makes w due d from now. A one-shot timer with d <= 0 fires at
// once, as time.NewTimer does.
func (f *Fake) scheduleLocked(w *waiter, d time.Duration) {
	w.when = f.now.Add(d)
	if d <= 0 && w.period == 0 {
		w.fire(f.now)
		return
	}
	f.waiters = append(f.waiters, w)
}

func (f *Fake) nextDueLocked(target time.Time) *waiter {
	var next *waiter
	for _, w := range f.waiters {
		if w.when.After(target) {
			continue
		}
		if next == nil || w.when.Before(next.when) {
			next = w
		}
	}
	return next
}

// removeLocked reports whether w was active.
func (f *Fake) removeLocked(w *waiter) bool {
	for i, x := range f.waiters {
		if x == w {
			f.waiters = append(f.waiters[:i], f.waiters[i+1:]...)
			return true
		}
	}
	return false
}

type waiter struct {
	clock  *Fake
	ch     chan time.Time
	when   time.Time
	period time.Duration // zero for a one-shot timer
}

// fire never blocks: a reader that has not drained the last value misses this
// one, matching time.Ticker.
func (w *waiter) fire(t time.Time) {
	select {
	case w.ch <- t:
	default:
	}
}

// drainLocked drops a value that fired but was not received, as time.Timer
// does on Stop and Reset since Go 1.23.
func (w *waiter) drainLocked() {
	select {
	case <-w.ch:
	default:
	}
}

type fakeTimer struct{ w *waiter }

func (t fakeTimer) C() <-chan time.Time { return t.w.ch }

func (t fakeTimer) Stop() bool {
	f := t.w.clock
	f.mu.Lock()
	defer f.mu.Unlock()
	t.w.drainLocked()
	return f.removeLocked(t.w)
}

func (t fakeTimer) Reset(d time.Duration) bool {
	f := t.w.clock
	f.mu.Lock()
	defer f.mu.Unlock()
	active := f.removeLocked(t.w)
	t.w.drainLocked()
	f.scheduleLocked(t.w, d)
	return active
}

type fakeTicker struct{ w *waiter }

func (t fakeTicker) C() <-chan time.Time { return t.w.ch }

func (t fakeTicker) Stop() {
	f := t.w.clock
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removeLocked(t.w)
}

func (t fakeTicker) Reset(d time.Duration) {
	f := t.w.clock
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removeLocked(t.w)
	t.w.period = d
	if d > 0 {
		f.scheduleLocked(t.w, d)
	}
}
