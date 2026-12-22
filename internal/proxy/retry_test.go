package proxy

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"syscall"
	"testing"

	"api-gateway/internal/demobackend"
)

func TestUnreachableBackendIsRetriedOnAnother(t *testing.T) {
	live := demobackend.New("live")
	srv := httptest.NewServer(live.Handler())
	defer srv.Close()
	// The unreachable backend is first, so the first pick lands on it.
	pool := newPool(t, closedAddr(t), srv.URL)
	gw := gateway(t, pool, testOpts)

	res, body := do(t, http.MethodPost, gw.URL+"/orders?id=7", "r-1", strings.NewReader("full body"))
	if res.StatusCode != http.StatusOK || body != "live\n" {
		t.Fatalf("got %d %q, want 200 from the live backend", res.StatusCode, body)
	}
	if n := live.Snapshot().Requests["r-1"]; n != 1 {
		t.Fatalf("live backend got r-1 %d times, want 1", n)
	}
	for _, s := range pool.Snapshot() {
		if s.Active != 0 {
			t.Fatalf("%s has %d active after the request", s.Name, s.Active)
		}
	}
}

func TestRetryKeepsPathQueryAndBody(t *testing.T) {
	var gotPath, gotQuery, gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		gotPath, gotQuery = r.URL.Path, r.URL.RawQuery
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
	}))
	defer srv.Close()
	gw := gateway(t, newPool(t, closedAddr(t), srv.URL), testOpts)

	do(t, http.MethodPut, gw.URL+"/a/b?c=d&e=f", "", strings.NewReader("hello body"))
	if gotPath != "/a/b" || gotQuery != "c=d&e=f" || gotBody != "hello body" {
		t.Fatalf("retried request = %q ? %q body %q", gotPath, gotQuery, gotBody)
	}
}

func TestBrokenConnectionIsNotRetriedOnAnother(t *testing.T) {
	d := newDropper(t, 1) // drops every request after reading it
	live := demobackend.New("live")
	srv := httptest.NewServer(live.Handler())
	defer srv.Close()
	gw := gateway(t, newPool(t, d.srv.URL, srv.URL), testOpts)

	res, _ := do(t, http.MethodGet, gw.URL, "r-1", nil)
	if res.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", res.StatusCode)
	}
	if n := len(live.Snapshot().Requests); n != 0 {
		t.Fatalf("a request that reached a backend was sent to another one (%d)", n)
	}
}

// fakeTransport fails every round trip with err, after reading readFirst
// bytes of the body, and counts calls.
type fakeTransport struct {
	err       error
	readFirst int
	calls     int
}

func (f *fakeTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	f.calls++
	if f.readFirst > 0 && req.Body != nil {
		_, _ = io.ReadFull(req.Body, make([]byte, f.readFirst))
	}
	return nil, f.err
}

// retryRequest builds a request the way ServeHTTP and Rewrite leave it: with
// an attempt on the first backend of pool.
func retryRequest(t *testing.T, ctx context.Context, body io.Reader, rt *dialRetry) *http.Request {
	t.Helper()
	b, err := rt.pool.Pick(nil)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, b.URL.String()+"/x", body)
	a := &attempt{backend: b, inURL: req.URL}
	return req.WithContext(context.WithValue(req.Context(), attemptKey{}, a))
}

// roundTrip runs one request through rt and returns only the error.
func roundTrip(rt http.RoundTripper, req *http.Request) error {
	resp, err := rt.RoundTrip(req)
	if resp != nil {
		_ = resp.Body.Close()
	}
	return err
}

func TestRetryHappensAtMostOnce(t *testing.T) {
	dialErr := &DialError{Addr: "b", Err: syscall.ECONNREFUSED}
	ft := &fakeTransport{err: dialErr}
	rt := &dialRetry{base: ft, pool: newPool(t, "http://a:1", "http://b:1", "http://c:1")}

	err := roundTrip(rt, retryRequest(t, t.Context(), nil, rt))
	if !errors.Is(err, syscall.ECONNREFUSED) {
		t.Fatalf("err = %v, want the dial error", err)
	}
	if ft.calls != 2 {
		t.Fatalf("round trips = %d, want 2 (one retry, even with a third backend)", ft.calls)
	}
}

func TestNoRetryWhen(t *testing.T) {
	dialErr := &DialError{Addr: "b", Err: syscall.ECONNREFUSED}
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	tests := []struct {
		name      string
		err       error
		ctx       context.Context
		readFirst int
		body      io.Reader
	}{
		{"the failure was not a dial", io.ErrUnexpectedEOF, t.Context(), 0, nil},
		{"the client has gone", dialErr, cancelled, 0, nil},
		{"part of the body was read", dialErr, t.Context(), 1, strings.NewReader("abc")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ft := &fakeTransport{err: tt.err, readFirst: tt.readFirst}
			rt := &dialRetry{base: ft, pool: newPool(t, "http://a:1", "http://b:1")}
			if err := roundTrip(rt, retryRequest(t, tt.ctx, tt.body, rt)); err == nil {
				t.Fatal("want the error returned")
			}
			if ft.calls != 1 {
				t.Fatalf("round trips = %d, want 1 (no retry)", ft.calls)
			}
		})
	}
}
