package proxy

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"api-gateway/internal/balancer"
	"api-gateway/internal/demobackend"
)

var testOpts = Options{DialTimeout: time.Second, ResponseTimeout: 5 * time.Second}

func discard() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// newPool returns a pool over servers, all marked healthy.
func newPool(t *testing.T, servers ...string) *balancer.Pool {
	t.Helper()
	var urls []*url.URL
	for _, s := range servers {
		u, err := url.Parse(s)
		if err != nil {
			t.Fatal(err)
		}
		urls = append(urls, u)
	}
	p := balancer.New(urls)
	for _, b := range p.Backends() {
		p.SetHealthy(b, true)
	}
	return p
}

// gateway serves a Proxy over pool on a real listener, so requests go through
// net/http the way a client's would.
func gateway(t *testing.T, pool *balancer.Pool, opts Options) *httptest.Server {
	t.Helper()
	gw := httptest.NewServer(New(pool, opts, discard()))
	t.Cleanup(gw.Close)
	return gw
}

// result is a finished response; do closes the body before returning it.
type result struct {
	StatusCode int
	Header     http.Header
}

func do(t *testing.T, method, target, requestID string, body io.Reader) (result, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, target, body)
	if err != nil {
		t.Fatal(err)
	}
	if requestID != "" {
		req.Header.Set(demobackend.RequestIDHeader, requestID)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, target, err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return result{StatusCode: resp.StatusCode, Header: resp.Header}, string(b)
}

func errorMessage(t *testing.T, body string) string {
	t.Helper()
	var e struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal([]byte(body), &e); err != nil {
		t.Fatalf("error body is not JSON: %q", body)
	}
	return e.Error
}

// closedAddr returns a URL where nothing listens.
func closedAddr(t *testing.T) string {
	t.Helper()
	l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	return "http://" + addr
}

func TestForwardsRequest(t *testing.T) {
	var got *http.Request
	var gotBody string
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		w.Header().Set("X-Backend", "yes")
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, "created")
	}))
	defer backend.Close()
	gw := gateway(t, newPool(t, backend.URL), testOpts)

	resp, body := do(t, http.MethodPost, gw.URL+"/v1/items?x=1", "", strings.NewReader("payload"))
	if resp.StatusCode != http.StatusCreated || body != "created" || resp.Header.Get("X-Backend") != "yes" {
		t.Fatalf("response = %d %q %v, want the backend's 201", resp.StatusCode, body, resp.Header)
	}
	if got.Method != http.MethodPost || got.URL.Path != "/v1/items" || got.URL.RawQuery != "x=1" || gotBody != "payload" {
		t.Fatalf("backend got %s %s?%s %q", got.Method, got.URL.Path, got.URL.RawQuery, gotBody)
	}
	if got.Header.Get("X-Forwarded-For") == "" {
		t.Error("X-Forwarded-For not set")
	}
}

func TestNoHealthyBackendIs503(t *testing.T) {
	pool := newPool(t, "http://127.0.0.1:1")
	pool.SetHealthy(pool.Backends()[0], false)
	gw := gateway(t, pool, testOpts)

	resp, body := do(t, http.MethodGet, gw.URL, "", nil)
	if resp.StatusCode != http.StatusServiceUnavailable || errorMessage(t, body) != "no healthy backend" {
		t.Fatalf("got %d %q, want 503 no healthy backend", resp.StatusCode, body)
	}
}

func TestUnreachableBackendIs502(t *testing.T) {
	gw := gateway(t, newPool(t, closedAddr(t)), testOpts)
	resp, body := do(t, http.MethodGet, gw.URL, "", nil)
	if resp.StatusCode != http.StatusBadGateway || errorMessage(t, body) != "backend unreachable" {
		t.Fatalf("got %d %q, want 502 backend unreachable", resp.StatusCode, body)
	}
}

func TestSlowBackendIs504(t *testing.T) {
	release := make(chan struct{})
	backend := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer backend.Close()
	defer close(release)

	opts := testOpts
	opts.ResponseTimeout = 50 * time.Millisecond // a real network timeout; kept short
	gw := gateway(t, newPool(t, backend.URL), opts)
	resp, body := do(t, http.MethodGet, gw.URL, "", nil)
	if resp.StatusCode != http.StatusGatewayTimeout || errorMessage(t, body) != "backend timed out" {
		t.Fatalf("got %d %q, want 504 backend timed out", resp.StatusCode, body)
	}
}

// dropper is a backend that reads each request, then closes the connection
// without answering, the way a crashing server would. It counts what it got.
type dropper struct {
	srv      *httptest.Server
	received atomic.Int64
	dropped  atomic.Int64
	dropFrom int64 // requests numbered from here on are dropped
}

func newDropper(t *testing.T, dropFrom int64) *dropper {
	d := &dropper{dropFrom: dropFrom}
	d.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if d.received.Add(1) < d.dropFrom {
			return // answer 200
		}
		d.dropped.Add(1)
		conn, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Errorf("hijack: %v", err)
			return
		}
		_ = conn.Close()
	}))
	t.Cleanup(d.srv.Close)
	return d
}

func TestBrokenConnectionIs502AndNotRetried(t *testing.T) {
	// The first request succeeds; the second is dropped after it was received.
	d := newDropper(t, 2)
	gw := gateway(t, newPool(t, d.srv.URL), testOpts)

	if resp, _ := do(t, http.MethodGet, gw.URL, "", nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("first request: %d, want 200", resp.StatusCode)
	}
	resp, body := do(t, http.MethodGet, gw.URL, "", nil)
	if resp.StatusCode != http.StatusBadGateway || errorMessage(t, body) != "backend connection failed" {
		t.Fatalf("got %d %q, want 502 backend connection failed", resp.StatusCode, body)
	}
	if n := d.received.Load(); n != 2 {
		t.Fatalf("backend received %d requests, want 2: the dropped GET must not be sent again", n)
	}
}

// TestDefaultTransportWouldRetry shows why keep-alives are off. With a default
// http.Transport, a GET on a reused connection that the backend drops after
// reading it is sent a second time, so the backend runs it twice. If this test
// ever fails, Go changed that behaviour and the reason in proxy.go needs a look.
func TestDefaultTransportWouldRetry(t *testing.T) {
	d := newDropper(t, 2)
	client := &http.Client{Transport: &http.Transport{}} // keep-alives on
	defer client.CloseIdleConnections()

	for range 2 {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, d.srv.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := client.Do(req)
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}
	}
	if d.dropped.Load() < 2 {
		t.Fatalf("backend saw the second GET %d time(s); expected the default transport to send it again", d.dropped.Load())
	}
}

func TestClientGoneIs499(t *testing.T) {
	backend := httptest.NewServer(http.NotFoundHandler())
	defer backend.Close()
	p := New(newPool(t, backend.URL), testOpts, discard())

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)
	if rec.Code != StatusClientClosedRequest {
		t.Fatalf("status = %d, want %d", rec.Code, StatusClientClosedRequest)
	}
}

func TestActiveCountReturnsToZero(t *testing.T) {
	ok := httptest.NewServer(http.NotFoundHandler())
	defer ok.Close()
	pool := newPool(t, ok.URL, closedAddr(t))
	gw := gateway(t, pool, testOpts)

	for range 6 {
		do(t, http.MethodGet, gw.URL, "", nil) // some succeed, some fail to connect
	}
	for _, s := range pool.Snapshot() {
		if s.Active != 0 {
			t.Fatalf("%s has %d active after all requests finished", s.Name, s.Active)
		}
	}
}

func TestClassify(t *testing.T) {
	live := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil)
	timeout := &net.OpError{Op: "read", Err: timeoutErr{}}
	tests := []struct {
		name string
		err  error
		want int
	}{
		{"dial refused", &DialError{Addr: "b:1", Err: io.EOF}, http.StatusBadGateway},
		{"dial timeout is still never sent", &DialError{Addr: "b:1", Err: timeout}, http.StatusBadGateway},
		{"read timeout", timeout, http.StatusGatewayTimeout},
		{"deadline", context.DeadlineExceeded, http.StatusGatewayTimeout},
		{"body too large", &http.MaxBytesError{Limit: 10}, http.StatusRequestEntityTooLarge},
		{"other", io.ErrUnexpectedEOF, http.StatusBadGateway},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got, _ := classify(live, tt.err); got != tt.want {
				t.Fatalf("classify(%v) = %d, want %d", tt.err, got, tt.want)
			}
		})
	}
}

type timeoutErr struct{}

func (timeoutErr) Error() string   { return "i/o timeout" }
func (timeoutErr) Timeout() bool   { return true }
func (timeoutErr) Temporary() bool { return true }
