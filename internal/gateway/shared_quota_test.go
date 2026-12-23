package gateway

import (
	"bufio"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"api-gateway/internal/auth"
	"api-gateway/internal/demobackend"
)

// TestLastRequestsAreSharedExactly sends 1,000 requests at once through three
// gateways for a customer with 100 left this month. Redis starts empty, so the
// gateways also race to rebuild the quota. Exactly 100 may be served, and the
// backends, the clients and the usage record must agree on that.
func TestLastRequestsAreSharedExactly(t *testing.T) {
	inEachMode(t, func(t *testing.T, env map[string]string) {
		const requests, limit, left = 1000, 5000, 100
		c := newCluster(t, 3, 1_000_000, limit, limit-left, env)

		// Connections are opened first, so that the requests themselves arrive
		// together. Opening 1,000 at once overflows Windows's short accept queue.
		conns := make([]net.Conn, requests)
		for i := range conns {
			conns[i] = c.dial(i % len(c.gateways))
		}

		var (
			mu       sync.Mutex
			statuses = map[int]int{}
			wg       sync.WaitGroup
			begin    = make(chan struct{})
		)
		for i := range requests {
			wg.Go(func() {
				<-begin
				code, h, err := c.sendOn(conns[i], fmt.Sprintf("r-%d", i))
				if err != nil {
					t.Errorf("request %d: %v", i, err)
					return
				}
				if code == http.StatusTooManyRequests && (h.Get("Retry-After") == "" || h.Get("X-Quota-Remaining") != "0") {
					t.Errorf("request %d: 429 with headers %v", i, h)
				}
				mu.Lock()
				statuses[code]++
				mu.Unlock()
			})
		}
		close(begin)
		wg.Wait()

		if len(statuses) != 2 || statuses[http.StatusOK] != left || statuses[http.StatusTooManyRequests] != requests-left {
			t.Fatalf("statuses %v, want %d times 200 and %d times 429", statuses, left, requests-left)
		}
		if n := c.received(); n != left {
			t.Fatalf("backends received %d requests, want %d", n, left)
		}
		c.stopAll()
		if n := c.recorded(); n != limit {
			t.Fatalf("%d recorded for the month, want exactly the limit of %d", n, limit)
		}
	})
}

// dial opens a connection to gateway i, closed when the test ends.
func (c *cluster) dial(i int) net.Conn {
	c.t.Helper()
	conn, err := (&net.Dialer{}).DialContext(c.t.Context(), "tcp", strings.TrimPrefix(c.gateways[i].client, "http://"))
	if err != nil {
		c.t.Fatal(err)
	}
	_ = conn.SetDeadline(time.Now().Add(30 * time.Second))
	// Reset on close instead of leaving the port in TIME_WAIT for minutes.
	// Repeated runs would otherwise use up the machine's ports.
	_ = conn.(*net.TCPConn).SetLinger(0)
	c.t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// sendOn sends one request over conn.
func (c *cluster) sendOn(conn net.Conn, id string) (int, http.Header, error) {
	req, err := http.NewRequestWithContext(c.t.Context(), http.MethodGet, "http://gateway/", nil)
	if err != nil {
		return 0, nil, err
	}
	req.Close = true // or a clean stop would wait for these idle connections
	req.Header.Set(auth.Header, c.key)
	req.Header.Set(demobackend.RequestIDHeader, id)
	if err := req.Write(conn); err != nil {
		return 0, nil, err
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), req)
	if err != nil {
		return 0, nil, err
	}
	_ = resp.Body.Close()
	return resp.StatusCode, resp.Header, nil
}
