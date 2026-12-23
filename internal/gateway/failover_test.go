package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"api-gateway/internal/auth"
	"api-gateway/internal/clock"
	"api-gateway/internal/demobackend"
)

// lockedBuffer is a log sink that is safe to write from many goroutines and
// read from the test.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

// accessLines returns the access log lines, keyed by request ID.
func (b *lockedBuffer) accessLines(t *testing.T) map[string]map[string]any {
	t.Helper()
	b.mu.Lock()
	defer b.mu.Unlock()
	out := map[string]map[string]any{}
	for line := range strings.SplitSeq(strings.TrimSpace(b.buf.String()), "\n") {
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("log line is not JSON: %q", line)
		}
		if m["msg"] == "request" {
			out[m["request_id"].(string)] = m
		}
	}
	return out
}

func sendWithID(ctx context.Context, url, id string) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("X-Request-ID", id)
	req.Header.Set(auth.Header, testKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, err
	}
	_ = resp.Body.Close()
	return resp.StatusCode, nil
}

// TestBackendFailureUnderLoad kills one of three backends while clients send
// requests nonstop. Once health checks have removed it, every request must
// succeed and go only to the other two, without even a first try at the dead
// one. Health check time runs on a fake clock, so the test never sleeps for it.
func TestBackendFailureUnderLoad(t *testing.T) {
	t.Parallel()
	names := []string{"b1", "b2", "b3"}
	backends := map[string]*demobackend.Backend{}
	servers := map[string]*httptest.Server{}
	var urls []string
	for _, n := range names {
		backends[n] = demobackend.New(n)
		servers[n] = httptest.NewServer(backends[n].Handler())
		defer servers[n].Close()
		urls = append(urls, servers[n].URL)
	}
	victim := servers["b2"]
	victimHost := strings.TrimPrefix(victim.URL, "http://")

	logs := &lockedBuffer{}
	clk := clock.NewFake(time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC))
	cfg := testConfig(t, urls, nil)
	g := newTestGateway(t, cfg, slog.New(slog.NewJSONHandler(logs, nil)), clk)
	public, admin := listen(t), listen(t)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- g.Serve(ctx, public, admin) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Serve: %v", err)
		}
	}()
	client := "http://" + public.Addr().String()

	waitFor(t, "all three backends healthy", func() bool { return g.pool.HealthyCount() == 3 })
	waitFor(t, "the health ticker to start", func() bool { return clk.Waiters() > 0 })

	// Constant load from 8 clients.
	var (
		stop    atomic.Bool
		sent    atomic.Int64
		failed  atomic.Int64 // non-200 answers, all before the backend is removed
		loadWG  sync.WaitGroup
		removed atomic.Bool
		lateBad atomic.Int64 // non-200 answers after removal: must stay 0
	)
	for w := range 8 {
		loadWG.Go(func() {
			for i := 0; !stop.Load(); i++ {
				code, err := sendWithID(t.Context(), client, fmt.Sprintf("load-%d-%d", w, i))
				sent.Add(1)
				if err != nil || code != http.StatusOK {
					failed.Add(1)
					if removed.Load() {
						lateBad.Add(1)
					}
				}
			}
		})
	}
	waitFor(t, "every backend to take traffic", func() bool {
		for _, b := range backends {
			if len(b.Snapshot().Requests) < 20 {
				return false
			}
		}
		return true
	})

	// Kill b2 under load.
	victim.CloseClientConnections()
	victim.Close()
	if !g.pool.Healthy(g.pool.Backends()[1]) {
		t.Fatal("b2 was removed before any health check saw it fail")
	}

	// Three failed health rounds remove it.
	for i := range int64(cfg.HealthFailures) {
		before := g.checker.Rounds()
		clk.Advance(cfg.HealthInterval)
		waitFor(t, fmt.Sprintf("health round %d", i+1), func() bool { return g.checker.Rounds() > before })
	}
	if g.pool.Healthy(g.pool.Backends()[1]) {
		t.Fatalf("b2 still healthy after %d failed rounds", cfg.HealthFailures)
	}
	removed.Store(true)

	// Traffic after removal, with IDs the test can trace.
	const after = 300
	for i := range after {
		code, err := sendWithID(t.Context(), client, fmt.Sprintf("after-%d", i))
		if err != nil || code != http.StatusOK {
			t.Fatalf("request after removal: %d %v", code, err)
		}
	}
	stop.Store(true)
	loadWG.Wait()

	lines := logs.accessLines(t)
	served := map[string]int{}
	for i := range after {
		id := fmt.Sprintf("after-%d", i)
		l, ok := lines[id]
		if !ok {
			t.Fatalf("no access log line for %s", id)
		}
		backend := l["backend"].(string)
		if backend == victimHost || l["retried"] == true {
			t.Fatalf("%s touched the removed backend: %v", id, l)
		}
		served[backend]++
		got := 0
		for _, n := range []string{"b1", "b3"} {
			got += backends[n].Snapshot().Requests[id]
		}
		if got != 1 {
			t.Fatalf("%s reached the live backends %d times, want 1", id, got)
		}
	}
	if len(served) != 2 {
		t.Fatalf("after removal traffic went to %v, want both remaining backends", served)
	}
	if n := lateBad.Load(); n != 0 {
		t.Fatalf("%d load requests failed after b2 was removed", n)
	}
	t.Logf("load requests: %d sent, %d failed while b2 was dying; after removal: %v",
		sent.Load(), failed.Load(), served)
}

func TestAccessLogNamesTheCustomer(t *testing.T) {
	b := httptest.NewServer(demobackend.New("b").Handler())
	defer b.Close()
	logs := &lockedBuffer{}
	g := newTestGateway(t, testConfig(t, []string{b.URL}, nil), slog.New(slog.NewJSONHandler(logs, nil)), clock.Real{})
	public, admin := listen(t), listen(t)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- g.Serve(ctx, public, admin) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Serve: %v", err)
		}
	}()

	waitFor(t, "a proxied 200", func() bool {
		code, err := sendWithID(t.Context(), "http://"+public.Addr().String(), "with-key")
		return err == nil && code == http.StatusOK
	})
	l := logs.accessLines(t)["with-key"]
	if l["customer_id"] != testCustomer.ID {
		t.Fatalf("customer_id = %v, want %s", l["customer_id"], testCustomer.ID)
	}
	if strings.Contains(fmt.Sprint(l), testKey) {
		t.Fatal("the access log contains the API key")
	}
}
