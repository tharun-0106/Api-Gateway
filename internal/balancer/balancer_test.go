package balancer

import (
	"errors"
	"fmt"
	"net/url"
	"sync"
	"testing"
)

// pool returns a pool of n backends named b0..b(n-1), all healthy.
func pool(t *testing.T, n int) *Pool {
	t.Helper()
	var urls []*url.URL
	for i := range n {
		u, err := url.Parse(fmt.Sprintf("http://b%d:8081", i))
		if err != nil {
			t.Fatal(err)
		}
		urls = append(urls, u)
	}
	p := New(urls)
	for _, b := range p.Backends() {
		p.SetHealthy(b, true)
	}
	return p
}

func pick(t *testing.T, p *Pool, exclude *Backend) *Backend {
	t.Helper()
	b, err := p.Pick(exclude)
	if err != nil {
		t.Fatalf("Pick: %v", err)
	}
	return b
}

func TestNewPoolStartsUnhealthy(t *testing.T) {
	u, _ := url.Parse("http://b0:8081")
	p := New([]*url.URL{u})
	if _, err := p.Pick(nil); !errors.Is(err, ErrNoHealthy) {
		t.Fatalf("Pick on a new pool: err = %v, want ErrNoHealthy", err)
	}
	if n := p.HealthyCount(); n != 0 {
		t.Fatalf("HealthyCount = %d, want 0", n)
	}
}

func TestTiesRotate(t *testing.T) {
	p := pool(t, 3)
	var got []string
	for range 6 {
		b := pick(t, p, nil)
		got = append(got, b.Name())
		p.Done(b) // idle again, so every pick is a three-way tie
	}
	want := "[b0:8081 b1:8081 b2:8081 b0:8081 b1:8081 b2:8081]"
	if fmt.Sprint(got) != want {
		t.Fatalf("picks = %v, want %s", got, want)
	}
}

func TestFewestActiveWins(t *testing.T) {
	p := pool(t, 3)
	b0 := pick(t, p, nil)
	b1 := pick(t, p, nil)
	_ = pick(t, p, nil) // b2
	p.Done(b1)          // b1 now has 0 active, the others 1
	if got := pick(t, p, nil); got != b1 {
		t.Fatalf("picked %s, want %s (fewest active)", got.Name(), b1.Name())
	}
	p.Done(b0)
	if got := pick(t, p, nil); got != b0 {
		t.Fatalf("picked %s, want %s (fewest active)", got.Name(), b0.Name())
	}
}

func TestUnhealthyIsSkipped(t *testing.T) {
	p := pool(t, 3)
	bs := p.Backends()
	p.SetHealthy(bs[1], false)
	for range 10 {
		b := pick(t, p, nil)
		if b == bs[1] {
			t.Fatal("picked an unhealthy backend")
		}
		p.Done(b)
	}
	if n := p.HealthyCount(); n != 2 {
		t.Fatalf("HealthyCount = %d, want 2", n)
	}
}

func TestExclude(t *testing.T) {
	p := pool(t, 2)
	bs := p.Backends()
	for range 4 {
		b := pick(t, p, bs[0])
		if b != bs[1] {
			t.Fatalf("picked %s, want the only one not excluded", b.Name())
		}
		p.Done(b)
	}
	p.SetHealthy(bs[1], false)
	if _, err := p.Pick(bs[0]); !errors.Is(err, ErrNoHealthy) {
		t.Fatalf("only candidate excluded: err = %v, want ErrNoHealthy", err)
	}
}

func TestAllUnhealthy(t *testing.T) {
	p := pool(t, 2)
	for _, b := range p.Backends() {
		p.SetHealthy(b, false)
	}
	if _, err := p.Pick(nil); !errors.Is(err, ErrNoHealthy) {
		t.Fatalf("err = %v, want ErrNoHealthy", err)
	}
}

func TestDoneNeverGoesNegative(t *testing.T) {
	p := pool(t, 1)
	b := p.Backends()[0]
	p.Done(b)
	if a := p.Snapshot()[0].Active; a != 0 {
		t.Fatalf("active = %d after a stray Done, want 0", a)
	}
}

func TestConcurrentPicksSpreadEvenly(t *testing.T) {
	p := pool(t, 3)
	const holders = 300
	var wg sync.WaitGroup
	picked := make(chan *Backend, holders)
	for range holders {
		wg.Go(func() {
			b, err := p.Pick(nil)
			if err != nil {
				t.Error(err)
				return
			}
			picked <- b // held, not Done, so counts only grow
		})
	}
	wg.Wait()
	close(picked)

	// Every pick takes the least loaded backend under one lock, and nothing
	// finishes, so 300 picks must land exactly 100 on each backend.
	for _, s := range p.Snapshot() {
		if s.Active != holders/3 {
			t.Fatalf("snapshot %+v, want %d active on each", p.Snapshot(), holders/3)
		}
	}
	for b := range picked {
		p.Done(b)
	}
	for _, s := range p.Snapshot() {
		if s.Active != 0 {
			t.Fatalf("after Done: %+v, want 0 active", s)
		}
	}
}
