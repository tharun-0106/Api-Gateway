package probe

import (
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// port returns ":<port>" for a test server, the form LISTEN_ADDR settings use.
func port(t *testing.T, srv *httptest.Server) string {
	t.Helper()
	_, p, err := net.SplitHostPort(srv.Listener.Addr().String())
	if err != nil {
		t.Fatalf("split test server address: %v", err)
	}
	return ":" + p
}

func TestLocal(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	defer srv.Close()

	if err := Local(port(t, srv), "/healthz", time.Second); err != nil {
		t.Fatalf("healthy server: %v", err)
	}
	if err := Local(port(t, srv), "/readyz", time.Second); err == nil {
		t.Fatal("503 answer: got nil error")
	}
}

func TestLocalNothingListening(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	addr := port(t, srv)
	srv.Close()
	if err := Local(addr, "/healthz", time.Second); err == nil {
		t.Fatal("closed port: got nil error")
	}
}

func TestLocalBadAddress(t *testing.T) {
	if err := Local("no-port", "/healthz", time.Second); err == nil {
		t.Fatal("address without port: got nil error")
	}
}
