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
	"testing"
	"time"

	"api-gateway/internal/clock"
	"api-gateway/internal/config"
	"api-gateway/internal/demobackend"
)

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

func get(ctx context.Context, url string) (int, http.Header, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, nil, err
	}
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
	g := New(cfg, slog.New(slog.DiscardHandler), clock.Real{})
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

// running starts a gateway over backends and returns its client and admin URLs.
// It stops when the test ends.
func running(t *testing.T, backends []string, overrides map[string]string) (*Gateway, string, string, context.CancelFunc, <-chan error) {
	t.Helper()
	g := New(testConfig(t, backends, overrides), slog.New(slog.DiscardHandler), clock.Real{})
	public, admin := listen(t), listen(t)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- g.Serve(ctx, public, admin) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Serve: %v", err)
		}
	})
	return g, "http://" + public.Addr().String(), "http://" + admin.Addr().String(), cancel, done
}

func TestAdminHealthz(t *testing.T) {
	_, _, admin, _, _ := running(t, []string{"http://127.0.0.1:1"}, nil)
	waitFor(t, "/healthz 200", func() bool {
		code, _, err := get(t.Context(), admin+"/healthz")
		return err == nil && code == http.StatusOK
	})
}

func TestReadyzFollowsBackendHealth(t *testing.T) {
	up := httptest.NewServer(demobackend.New("b").Handler())
	defer up.Close()

	// With no reachable backend the gateway runs but is not ready.
	_, _, adminDown, _, _ := running(t, []string{"http://127.0.0.1:1"}, nil)
	waitFor(t, "admin port up", func() bool {
		_, _, err := get(t.Context(), adminDown+"/healthz")
		return err == nil
	})
	if code, _, _ := get(t.Context(), adminDown+"/readyz"); code != http.StatusServiceUnavailable {
		t.Fatalf("/readyz with no healthy backend = %d, want 503", code)
	}

	_, _, adminUp, _, _ := running(t, []string{up.URL}, nil)
	waitFor(t, "/readyz 200 once the backend is healthy", func() bool {
		code, _, err := get(t.Context(), adminUp+"/readyz")
		return err == nil && code == http.StatusOK
	})
}
