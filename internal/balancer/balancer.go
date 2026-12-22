// Package balancer chooses a backend for each request: the healthy one with the
// fewest requests in flight, with ties broken by rotation.
package balancer

import (
	"errors"
	"net/url"
	"sync"
)

// ErrNoHealthy means every backend is down (or excluded).
var ErrNoHealthy = errors.New("no healthy backend")

// Backend is one upstream server. Its state is owned by the Pool.
type Backend struct {
	URL *url.URL

	// Guarded by Pool.mu.
	active  int
	healthy bool
}

// Name identifies the backend in logs and metrics.
func (b *Backend) Name() string { return b.URL.Host }

// Pool holds the backends. It is safe for concurrent use.
type Pool struct {
	mu       sync.Mutex
	backends []*Backend
	next     int // where the next scan starts, so ties rotate
}

// New returns a pool in which every backend starts unhealthy: none gets traffic
// until a health check has seen it answer.
func New(urls []*url.URL) *Pool {
	p := &Pool{}
	for _, u := range urls {
		p.backends = append(p.backends, &Backend{URL: u})
	}
	return p
}

// Backends returns the backends in their configured order.
func (p *Pool) Backends() []*Backend {
	return p.backends // never modified after New
}

// Pick returns the healthy backend with the fewest active requests, skipping
// exclude (which may be nil), and counts one more active request on it. The
// caller must call Done when the request finishes.
//
// Choosing and counting happen under one lock. Otherwise two requests arriving
// together could both see the same idle backend and both pick it.
func (p *Pool) Pick(exclude *Backend) (*Backend, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	n := len(p.backends)
	best := -1
	for i := range n {
		idx := (p.next + i) % n
		b := p.backends[idx]
		if !b.healthy || b == exclude {
			continue
		}
		// Strictly less: among equals the first in rotated order wins.
		if best == -1 || b.active < p.backends[best].active {
			best = idx
		}
	}
	if best == -1 {
		return nil, ErrNoHealthy
	}
	p.next = (best + 1) % n
	b := p.backends[best]
	b.active++
	return b, nil
}

// Done records that a request picked on b has finished.
func (p *Pool) Done(b *Backend) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if b.active > 0 {
		b.active--
	}
}

// SetHealthy marks b as able or unable to take traffic. Requests already on b
// carry on; only new picks are affected.
func (p *Pool) SetHealthy(b *Backend, healthy bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	b.healthy = healthy
}

// Healthy reports whether b can take traffic.
func (p *Pool) Healthy(b *Backend) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return b.healthy
}

// Status is a point-in-time view of one backend.
type Status struct {
	Name    string
	Healthy bool
	Active  int
}

// Snapshot returns the state of every backend.
func (p *Pool) Snapshot() []Status {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]Status, len(p.backends))
	for i, b := range p.backends {
		out[i] = Status{Name: b.Name(), Healthy: b.healthy, Active: b.active}
	}
	return out
}

// HealthyCount returns how many backends can take traffic.
func (p *Pool) HealthyCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	for _, b := range p.backends {
		if b.healthy {
			n++
		}
	}
	return n
}
