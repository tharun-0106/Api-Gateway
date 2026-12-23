package gateway

import (
	"context"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"api-gateway/internal/apikey"
	"api-gateway/internal/auth"
	"api-gateway/internal/clock"
	"api-gateway/internal/config"
	"api-gateway/internal/demobackend"
	"api-gateway/internal/store"
)

// testKey is the one key that gateways from newTestGateway accept.
var testKey, testKeyHash = apikey.Generate()

var testCustomer = store.Customer{
	ID: "00000000-0000-4000-8000-000000000001", Name: "test",
	Plan: store.Plan{ID: "pro", PerMinute: 100, PerMonth: 100000},
}

// newTestGateway builds a gateway that needs no Postgres or Redis: keys are
// checked against testKey only, its store points at a port where nothing
// listens, and it has no quotas.
func newTestGateway(t *testing.T, cfg config.Config, log *slog.Logger, clk clock.Clock) *Gateway {
	t.Helper()
	st, err := store.Open(cfg.DatabaseURL, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	return build(cfg, log, clk, st, nil, func(_ context.Context, h apikey.Hash) (store.Customer, error) {
		if h == testKeyHash {
			return testCustomer, nil
		}
		return store.Customer{}, store.ErrNotFound
	})
}

// testConfig returns validated settings for backends, with overrides.
func testConfig(t *testing.T, backends []string, overrides map[string]string) config.Config {
	t.Helper()
	env := map[string]string{
		"ADMIN_TOKEN":  "0123456789abcdef0123456789abcdef",
		"BACKENDS":     strings.Join(backends, ","),
		"REDIS_URL":    "redis://127.0.0.1:1",
		"DATABASE_URL": "postgres://u:p@127.0.0.1:1/db",
	}
	maps.Copy(env, overrides)
	cfg, err := config.Load(func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("config: %v", err)
	}
	return cfg
}

func listen(t *testing.T) net.Listener {
	t.Helper()
	l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	return l
}

// get sends a GET with testKey.
func get(ctx context.Context, url string) (int, http.Header, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set(auth.Header, testKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode, resp.Header, nil
}

// waitFor polls cond until it holds. It waits for goroutines (the first health
// round, a server starting), not for time to pass.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestServeProxiesThenStops(t *testing.T) {
	b := demobackend.New("b1")
	backend := httptest.NewServer(b.Handler())
	defer backend.Close()

	cfg := testConfig(t, []string{backend.URL}, nil)
	g := newTestGateway(t, cfg, slog.New(slog.DiscardHandler), clock.Real{})
	public, admin := listen(t), listen(t)
	url := "http://" + public.Addr().String()

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- g.Serve(ctx, public, admin) }()

	var header http.Header
	waitFor(t, "a proxied 200", func() bool {
		code, h, err := get(t.Context(), url+"/hello")
		header = h
		return err == nil && code == http.StatusOK
	})
	id := header.Get("X-Request-ID")
	if id == "" || b.Snapshot().Requests[id] != 1 {
		t.Fatalf("request ID %q not returned or not forwarded", id)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Serve returned %v, want nil after a clean stop", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return after cancel")
	}
	if _, _, err := get(t.Context(), url); err == nil {
		t.Fatal("server still accepts requests after stopping")
	}
}

// instance is a gateway running in the background for one test.
type instance struct {
	client, admin string
	cancel        context.CancelFunc
	done          chan error
	once          sync.Once
	stopped       atomic.Bool // set by stop, so cleanup leaves the result to the test
	err           error
}

// stop cancels the gateway and waits for Serve to return its result.
func (in *instance) stop() error {
	in.once.Do(func() {
		in.stopped.Store(true)
		in.cancel()
		in.err = <-in.done
	})
	return in.err
}

// running starts a gateway over backends. If the test does not stop it, it is
// stopped when the test ends and must stop cleanly.
func running(t *testing.T, backends []string, overrides map[string]string) *instance {
	t.Helper()
	return start(t, newTestGateway(t, testConfig(t, backends, overrides), slog.New(slog.DiscardHandler), clock.Real{}))
}

// start is running for a gateway that is already built.
func start(t *testing.T, g *Gateway) *instance {
	t.Helper()
	public, admin := listen(t), listen(t)
	ctx, cancel := context.WithCancel(t.Context())
	in := &instance{
		client: "http://" + public.Addr().String(),
		admin:  "http://" + admin.Addr().String(),
		cancel: cancel,
		done:   make(chan error, 1),
	}
	go func() { in.done <- g.Serve(ctx, public, admin) }()
	t.Cleanup(func() {
		if in.stopped.Load() {
			return // the test stopped it and checked the result itself
		}
		if err := in.stop(); err != nil {
			t.Errorf("Serve: %v", err)
		}
	})
	waitFor(t, "admin port up", func() bool {
		_, _, err := get(t.Context(), in.admin+"/healthz")
		return err == nil
	})
	return in
}

func TestAdminHealthz(t *testing.T) {
	in := running(t, []string{"http://127.0.0.1:1"}, nil)
	if code, _, err := get(t.Context(), in.admin+"/healthz"); err != nil || code != http.StatusOK {
		t.Fatalf("/healthz = %d, %v; want 200", code, err)
	}
}

func TestReadyzFollowsBackendHealth(t *testing.T) {
	up := httptest.NewServer(demobackend.New("b").Handler())
	defer up.Close()

	// With no reachable backend the gateway runs but is not ready.
	down := running(t, []string{"http://127.0.0.1:1"}, nil)
	if code, _, _ := get(t.Context(), down.admin+"/readyz"); code != http.StatusServiceUnavailable {
		t.Fatalf("/readyz with no healthy backend = %d, want 503", code)
	}

	ready := running(t, []string{up.URL}, nil)
	waitFor(t, "/readyz 200 once the backend is healthy", func() bool {
		code, _, err := get(t.Context(), ready.admin+"/readyz")
		return err == nil && code == http.StatusOK
	})
}

// heldBackend accepts requests and holds each one until release is closed.
func heldBackend(t *testing.T) (srv *httptest.Server, arrived <-chan struct{}, release chan struct{}) {
	t.Helper()
	arr := make(chan struct{}, 16)
	rel := make(chan struct{})
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			return
		}
		arr <- struct{}{}
		select {
		case <-rel:
			_, _ = io.WriteString(w, "finished")
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() {
		select {
		case <-rel:
		default:
			close(rel)
		}
	})
	return srv, arr, rel
}

func TestShutdownFinishesActiveRequests(t *testing.T) {
	backend, arrived, release := heldBackend(t)
	in := running(t, []string{backend.URL}, nil)
	waitFor(t, "ready", func() bool {
		code, _, _ := get(t.Context(), in.admin+"/readyz")
		return code == http.StatusOK
	})

	result := make(chan int, 1)
	go func() {
		code, _, err := get(t.Context(), in.client+"/slow")
		if err != nil {
			t.Errorf("in-flight request failed: %v", err)
		}
		result <- code
	}()
	<-arrived // the request is now inside the backend

	stopped := make(chan error, 1)
	go func() { stopped <- in.stop() }()

	waitFor(t, "/readyz to report draining", func() bool {
		code, _, _ := get(t.Context(), in.admin+"/readyz")
		return code == http.StatusServiceUnavailable
	})
	if _, _, err := get(t.Context(), in.client+"/new"); err == nil {
		t.Fatal("a new request was accepted while draining")
	}

	close(release)
	if code := <-result; code != http.StatusOK {
		t.Fatalf("in-flight request finished with %d, want 200", code)
	}
	if err := <-stopped; err != nil {
		t.Fatalf("Serve: %v, want a clean stop", err)
	}
}

func TestShutdownTimeoutCutsOffRequests(t *testing.T) {
	backend, arrived, _ := heldBackend(t) // never released during the test
	in := running(t, []string{backend.URL}, map[string]string{"SHUTDOWN_TIMEOUT": "100ms"})
	waitFor(t, "ready", func() bool {
		code, _, _ := get(t.Context(), in.admin+"/readyz")
		return code == http.StatusOK
	})

	clientErr := make(chan error, 1)
	go func() {
		_, _, err := get(t.Context(), in.client+"/stuck")
		clientErr <- err
	}()
	<-arrived

	err := in.stop()
	if err == nil || !strings.Contains(err.Error(), "shut down client server") {
		t.Fatalf("Serve = %v, want a shutdown timeout error", err)
	}
	if err := <-clientErr; err == nil {
		t.Fatal("the stuck request got a response, want its connection cut")
	}
}

func TestRequestsNeedAValidKey(t *testing.T) {
	var reached atomic.Int64
	var forwardedKey atomic.Value
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			return
		}
		reached.Add(1)
		forwardedKey.Store(r.Header.Values(auth.Header))
	}))
	defer backend.Close()
	in := running(t, []string{backend.URL}, nil)
	waitFor(t, "ready", func() bool {
		code, _, _ := get(t.Context(), in.admin+"/readyz")
		return code == http.StatusOK
	})

	send := func(key string) int {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, in.client+"/", nil)
		if err != nil {
			t.Fatal(err)
		}
		if key != "" {
			req.Header.Set(auth.Header, key)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}

	other, _ := apikey.Generate()
	for name, key := range map[string]string{"no key": "", "malformed key": "abc", "unknown key": other} {
		if code := send(key); code != http.StatusUnauthorized {
			t.Errorf("%s: status %d, want 401", name, code)
		}
	}
	if n := reached.Load(); n != 0 {
		t.Fatalf("%d requests without a valid key reached the backend", n)
	}

	if code := send(testKey); code != http.StatusOK {
		t.Fatalf("valid key: status %d, want 200", code)
	}
	if got := forwardedKey.Load().([]string); len(got) != 0 {
		t.Fatalf("backend received %s: %v", auth.Header, got)
	}
}

func TestAdminAPINeedsTheToken(t *testing.T) {
	in := running(t, []string{"http://127.0.0.1:1"}, nil)
	code, _, err := get(t.Context(), in.admin+"/admin/customers")
	if err != nil || code != http.StatusUnauthorized {
		t.Fatalf("admin API without token = %d, %v; want 401", code, err)
	}
}
