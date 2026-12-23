package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"api-gateway/internal/apikey"
	"api-gateway/internal/auth"
	"api-gateway/internal/clock"
	"api-gateway/internal/quota"
	"api-gateway/internal/quota/redistest"
	"api-gateway/internal/store"
	"api-gateway/internal/store/storetest"
)

// adminCall sends an admin API request with the test config's token and
// decodes the JSON response into out, if given.
func adminCall(t *testing.T, base, method, path string, body any, out any) int {
	t.Helper()
	var r io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		r = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(t.Context(), method, base+path, r)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer 0123456789abcdef0123456789abcdef")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if out != nil {
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
	}
	return resp.StatusCode
}

// TestKeysEndToEnd runs one gateway against real Postgres. A customer and a
// key are made through the admin API; the key works, unknown and missing keys
// get 401, and once revoked the key gets 401 as soon as the cache expires.
func TestKeysEndToEnd(t *testing.T) {
	t.Parallel()
	var reached atomic.Int64
	var sawKey atomic.Bool
	backend := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			return
		}
		reached.Add(1)
		if r.Header.Get(auth.Header) != "" {
			sawKey.Store(true)
		}
	}))
	defer backend.Close()

	cfg := testConfig(t, []string{backend.URL}, map[string]string{"DATABASE_URL": storetest.URL(t), "REDIS_URL": redistest.URL(t)})
	st, err := store.Open(cfg.DatabaseURL, cfg.PostgresTimeout)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	rdb, err := quota.Open(cfg.RedisURL, cfg.RedisTimeout)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rdb.Close() }()
	clk := clock.NewFake(time.Date(2027, 1, 15, 12, 0, 0, 0, time.UTC))
	g := New(cfg, slog.New(slog.DiscardHandler), clk, st, rdb)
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
	client, adminURL := "http://"+public.Addr().String(), "http://"+admin.Addr().String()
	waitFor(t, "the backend healthy", func() bool { return g.pool.HealthyCount() == 1 })

	var cust struct{ ID string }
	if code := adminCall(t, adminURL, http.MethodPost, "/admin/customers", map[string]string{"name": "Acme", "plan": "free"}, &cust); code != http.StatusCreated {
		t.Fatalf("create customer: %d", code)
	}
	var key struct{ ID, Key string }
	if code := adminCall(t, adminURL, http.MethodPost, "/admin/customers/"+cust.ID+"/keys", nil, &key); code != http.StatusCreated {
		t.Fatalf("create key: %d", code)
	}

	send := func(k string) int {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, client+"/", nil)
		if err != nil {
			t.Fatal(err)
		}
		if k != "" {
			req.Header.Set(auth.Header, k)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}

	if code := send(key.Key); code != http.StatusOK {
		t.Fatalf("valid key: %d, want 200", code)
	}
	if sawKey.Load() {
		t.Fatal("the backend received the API key")
	}
	unknown, _ := apikey.Generate()
	if code := send(unknown); code != http.StatusUnauthorized {
		t.Fatalf("unknown key: %d, want 401", code)
	}
	if code := send(""); code != http.StatusUnauthorized {
		t.Fatalf("missing key: %d, want 401", code)
	}
	if n := reached.Load(); n != 1 {
		t.Fatalf("backend reached %d times, want 1 (only the valid key)", n)
	}

	// A plan change reaches the gateway once its cached lookup expires.
	if code := adminCall(t, adminURL, http.MethodPut, "/admin/customers/"+cust.ID+"/plan", map[string]string{"plan": "pro"}, nil); code != http.StatusOK {
		t.Fatalf("change plan: %d", code)
	}
	planOf := func() string {
		t.Helper()
		c, found, err := g.keys.Get(t.Context(), apikey.Of(key.Key))
		if err != nil || !found {
			t.Fatalf("cache lookup: found %v, %v", found, err)
		}
		return c.Plan.ID
	}
	if p := planOf(); p != "free" {
		t.Fatalf("plan before the cache expired = %s, want the cached free", p)
	}
	clk.Advance(cfg.AuthCacheTTL)
	if p := planOf(); p != "pro" {
		t.Fatalf("plan after the cache expired = %s, want pro", p)
	}

	// Revoking: the cached answer holds for at most the TTL, then 401.
	if code := adminCall(t, adminURL, http.MethodPost, "/admin/keys/"+key.ID+"/revoke", nil, nil); code != http.StatusNoContent {
		t.Fatalf("revoke: %d", code)
	}
	if code := send(key.Key); code != http.StatusOK {
		t.Fatalf("revoked key within the TTL: %d, want 200 from the cache", code)
	}
	clk.Advance(cfg.AuthCacheTTL)
	if code := send(key.Key); code != http.StatusUnauthorized {
		t.Fatalf("revoked key after the TTL: %d, want 401", code)
	}
}
