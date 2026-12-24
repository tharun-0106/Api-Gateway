package chaos

import (
	"context"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptrace"
	"sync"
	"time"

	"api-gateway/internal/auth"
	"api-gateway/internal/demobackend"
)

const (
	perGateway = 100 // requests per second
	workers    = 32  // requests at once, per gateway
)

// Request is one request that the runner sent. Times count from the start of the
// load, on the runner's monotonic clock.
type Request struct {
	ID       string
	Gateway  int
	Customer int
	Sent     time.Duration // when it had a connection to write to; 0 if it never did
	Done     time.Duration // when the answer came, or the request failed
	Status   int           // 0 if there was no answer
}

// load sends requests to every gateway until ctx ends, and remembers each one. A
// gateway that does not answer keeps its workers waiting, so there are requests
// queued for it when it wakes up.
type load struct {
	name   string // starts every request ID
	urls   []string
	keys   []string // by customer
	shares []int    // how much of the traffic each customer gets, relative to the others
	seed   uint64
	since  func() time.Duration
}

func (l *load) run(ctx context.Context) []Request {
	client := &http.Client{
		// Longer than the longest pause.
		Timeout: 40 * time.Second,
		Transport: &http.Transport{
			DialContext:         (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
			MaxIdleConnsPerHost: workers,
		},
	}
	defer client.CloseIdleConnections()

	var wg sync.WaitGroup
	var mu sync.Mutex
	var all []Request
	for g, url := range l.urls {
		tokens := make(chan struct{})
		wg.Go(func() {
			defer close(tokens)
			t := time.NewTicker(time.Second / perGateway)
			defer t.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-t.C:
				}
				select {
				case tokens <- struct{}{}:
				default: // everyone is waiting for an answer
				}
			}
		})
		for w := range workers {
			wg.Go(func() {
				r := rand.New(rand.NewPCG(l.seed, uint64(g*workers+w))) //nolint:gosec // it has to be repeatable, not secret
				var mine []Request
				for range tokens {
					req := Request{ID: fmt.Sprintf("%s-%d-%d-%d", l.name, g, w, len(mine)), Gateway: g, Customer: pick(r, l.shares)}
					l.send(client, url, &req)
					mine = append(mine, req)
				}
				mu.Lock()
				defer mu.Unlock()
				all = append(all, mine...)
			})
		}
	}
	wg.Wait()
	return all
}

// pick chooses an index with a probability in proportion to its share.
func pick(r *rand.Rand, shares []int) int {
	total := 0
	for _, s := range shares {
		total += s
	}
	n := r.IntN(total)
	for i, s := range shares {
		if n < s {
			return i
		}
		n -= s
	}
	return len(shares) - 1
}

// send sends one request and notes what became of it.
func (l *load) send(client *http.Client, url string, r *Request) {
	// Not cancelled when the load ends: every request is waited for.
	ctx := httptrace.WithClientTrace(context.Background(), &httptrace.ClientTrace{
		GotConn: func(httptrace.GotConnInfo) { r.Sent = l.since() },
	})
	defer func() { r.Done = l.since() }()
	// A POST, because Go's client sends a GET again by itself if a kept-alive
	// connection breaks, and the backends would see it twice.
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, nil)
	if err != nil {
		return
	}
	req.Header.Set(auth.Header, l.keys[r.Customer])
	req.Header.Set(demobackend.RequestIDHeader, r.ID)
	resp, err := client.Do(req)
	if err != nil {
		return
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	r.Status = resp.StatusCode
}
