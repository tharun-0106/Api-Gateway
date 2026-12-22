package auth

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"api-gateway/internal/apikey"
	"api-gateway/internal/clock"
	"api-gateway/internal/store"
)

// seen records what the next handler received.
type seen struct {
	called   bool
	header   []string
	customer store.Customer
	hasCust  bool
}

func serve(t *testing.T, c *Cache, keys ...string) (*httptest.ResponseRecorder, *seen) {
	t.Helper()
	s := &seen{}
	next := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		s.called = true
		s.header = r.Header.Values(Header)
		s.customer, s.hasCust = CustomerFrom(r.Context())
	})
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil)
	for _, k := range keys {
		req.Header.Add(Header, k)
	}
	rec := httptest.NewRecorder()
	Middleware(c)(next).ServeHTTP(rec, req)
	return rec, s
}

func TestMiddlewareValidKey(t *testing.T) {
	f := newFakeStore()
	key, h := apikey.Generate()
	want := store.Customer{ID: "c1", Name: "acme", Plan: store.Plan{ID: "pro"}}
	f.set(h, want)
	rec, s := serve(t, newTestCache(f, clock.NewFake(start), 100), key)

	if !s.called || rec.Code != http.StatusOK {
		t.Fatalf("valid key: status %d, next called %v", rec.Code, s.called)
	}
	if len(s.header) != 0 {
		t.Fatalf("next handler saw %s: %v", Header, s.header)
	}
	if !s.hasCust || s.customer != want {
		t.Fatalf("customer in context = %+v, %v; want %+v", s.customer, s.hasCust, want)
	}
}

func TestMiddlewareRejects(t *testing.T) {
	f := newFakeStore()
	known, h := apikey.Generate()
	f.set(h, store.Customer{ID: "c1"})
	unknown, _ := apikey.Generate()
	c := newTestCache(f, clock.NewFake(start), 100)

	for name, keys := range map[string][]string{
		"missing":   nil,
		"empty":     {""},
		"malformed": {"not-a-key"},
		"unknown":   {unknown},
		"two keys":  {known, known},
	} {
		rec, s := serve(t, c, keys...)
		if rec.Code != http.StatusUnauthorized || s.called {
			t.Errorf("%s: status %d, next called %v; want 401 and not called", name, rec.Code, s.called)
			continue
		}
		var body map[string]string
		if err := json.NewDecoder(rec.Body).Decode(&body); err != nil || body["error"] == "" {
			t.Errorf("%s: error body %q, %v", name, rec.Body.String(), err)
		}
	}
	// Malformed keys never reach the store.
	if n := f.calls.Load(); n != 1 {
		t.Errorf("%d lookups, want 1 (only the unknown well-formed key)", n)
	}
}

func TestMiddlewareUnavailable(t *testing.T) {
	f := newFakeStore()
	f.fail(errors.New("connection refused"))
	key, _ := apikey.Generate()
	rec, s := serve(t, newTestCache(f, clock.NewFake(start), 100), key)
	if rec.Code != http.StatusServiceUnavailable || s.called {
		t.Fatalf("status %d, next called %v; want 503 and not called", rec.Code, s.called)
	}
}

func TestMiddlewareClientGone(t *testing.T) {
	f := newFakeStore()
	f.gate = make(chan struct{})
	defer close(f.gate)
	key, _ := apikey.Generate()
	c := newTestCache(f, clock.NewFake(start), 100)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/", nil)
	req.Header.Set(Header, key)
	rec := httptest.NewRecorder()
	Middleware(c)(http.NotFoundHandler()).ServeHTTP(rec, req)
	if rec.Code != 499 {
		t.Fatalf("status %d, want 499", rec.Code)
	}
}
