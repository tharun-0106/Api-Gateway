package proxy

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"api-gateway/internal/demobackend"
)

func TestValidRequestID(t *testing.T) {
	tests := []struct {
		id   string
		want bool
	}{
		{"abc-123_X.y", true},
		{strings.Repeat("a", 128), true},
		{"", false},
		{strings.Repeat("a", 129), false},
		{"has space", false},
		{`quote"`, false},
		{"semi;colon", false},
		{"ünïcode", false},
		{"tab\t", false},
	}
	for _, tt := range tests {
		if got := validRequestID(tt.id); got != tt.want {
			t.Errorf("validRequestID(%q) = %v, want %v", tt.id, got, tt.want)
		}
	}
}

// echoID serves a gateway whose backend records request IDs.
func echoID(t *testing.T) (*httptest.Server, *demobackend.Backend) {
	t.Helper()
	b := demobackend.New("b")
	srv := httptest.NewServer(b.Handler())
	t.Cleanup(srv.Close)
	gw := httptest.NewServer(RequestID(New(newPool(t, srv.URL), testOpts, discard())))
	t.Cleanup(gw.Close)
	return gw, b
}

func TestClientRequestIDIsKept(t *testing.T) {
	gw, b := echoID(t)
	res, _ := do(t, http.MethodGet, gw.URL, "client-id-1", nil)
	if got := res.Header.Get(RequestIDHeader); got != "client-id-1" {
		t.Fatalf("returned ID = %q, want client-id-1", got)
	}
	if n := b.Snapshot().Requests["client-id-1"]; n != 1 {
		t.Fatalf("backend got client-id-1 %d times, want 1", n)
	}
}

func TestMissingOrBadRequestIDIsReplaced(t *testing.T) {
	gw, b := echoID(t)
	seen := map[string]bool{}
	for _, sent := range []string{"", "bad id", strings.Repeat("x", 200)} {
		res, _ := do(t, http.MethodGet, gw.URL, sent, nil)
		id := res.Header.Get(RequestIDHeader)
		if id == sent || !validRequestID(id) {
			t.Fatalf("sent %q, got back %q; want a new valid ID", sent, id)
		}
		if seen[id] {
			t.Fatalf("ID %q was handed out twice", id)
		}
		seen[id] = true
		if b.Snapshot().Requests[id] != 1 {
			t.Fatalf("backend did not receive the new ID %q", id)
		}
	}
	if n := b.Snapshot().WithoutID; n != 0 {
		t.Fatalf("%d requests reached the backend without an ID", n)
	}
}

func TestErrorBodyCarriesRequestID(t *testing.T) {
	pool := newPool(t, "http://127.0.0.1:1")
	pool.SetHealthy(pool.Backends()[0], false)
	gw := httptest.NewServer(RequestID(New(pool, testOpts, discard())))
	defer gw.Close()

	res, body := do(t, http.MethodGet, gw.URL, "err-id", nil)
	var e map[string]string
	if err := json.Unmarshal([]byte(body), &e); err != nil {
		t.Fatalf("decode %q: %v", body, err)
	}
	if res.StatusCode != http.StatusServiceUnavailable || e["request_id"] != "err-id" {
		t.Fatalf("got %d %v, want 503 with request_id err-id", res.StatusCode, e)
	}
}
