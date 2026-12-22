package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"api-gateway/internal/demobackend"
)

const testLimit = 1024

func limited(t *testing.T) (*httptest.Server, *demobackend.Backend) {
	t.Helper()
	b := demobackend.New("b")
	srv := httptest.NewServer(b.Handler())
	t.Cleanup(srv.Close)
	gw := httptest.NewServer(RequestID(BodyLimit(testLimit)(New(newPool(t, srv.URL), testOpts, discard()))))
	t.Cleanup(gw.Close)
	return gw, b
}

// unsized hides the length of r, so the client sends the body chunked.
type unsized struct{ r io.Reader }

func (u unsized) Read(p []byte) (int, error) { return u.r.Read(p) }

func TestBodyAtLimitIsForwarded(t *testing.T) {
	gw, _ := limited(t)
	res, _ := do(t, http.MethodPost, gw.URL, "", strings.NewReader(strings.Repeat("a", testLimit)))
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 for a body exactly at the limit", res.StatusCode)
	}
}

func TestDeclaredLengthOverLimitIsRefusedBeforeForwarding(t *testing.T) {
	gw, b := limited(t)
	res, body := do(t, http.MethodPost, gw.URL, "big-1", strings.NewReader(strings.Repeat("a", testLimit+1)))
	if res.StatusCode != http.StatusRequestEntityTooLarge || errorMessage(t, body) != "request body too large" {
		t.Fatalf("got %d %q, want 413", res.StatusCode, body)
	}
	if n := b.Snapshot().Requests["big-1"]; n != 0 {
		t.Fatalf("backend received a refused request %d time(s)", n)
	}
}

func TestUnsizedBodyOverLimitIs413(t *testing.T) {
	gw, _ := limited(t)
	res, body := do(t, http.MethodPost, gw.URL, "big-2", unsized{strings.NewReader(strings.Repeat("a", 4*testLimit))})
	if res.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("got %d %q, want 413", res.StatusCode, body)
	}
}
